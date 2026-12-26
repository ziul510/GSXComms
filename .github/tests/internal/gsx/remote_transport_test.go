// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package gsx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const fakeRemoteHello = `{"v":1,"type":"hello","protocol":1,"gsxRunning":true,"authRequired":false,"capabilities":["state","services","menu","prompts"]}`

// fakeCouatl provides real loopback sockets with test-controlled frame ordering
func fakeCouatl(t *testing.T) (int, func() *websocket.Conn) {
	t.Helper()
	connections := make(chan *websocket.Conn, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		conn, err := websocket.Accept(w, request, nil)
		if err == nil {
			connections <- conn
		}
	}))
	t.Cleanup(server.Close)
	_, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	return port, func() *websocket.Conn {
		t.Helper()
		select {
		case conn := <-connections:
			t.Cleanup(func() { conn.CloseNow() })
			return conn
		case <-time.After(5 * time.Second):
			t.Fatal("Couatl client did not connect")
			return nil
		}
	}
}

// runRemoteTest joins the connection and subscriber goroutines on cleanup
func runRemoteTest(t *testing.T, remote *Remote) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		remote.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Couatl client did not stop")
		}
	})
}

// remoteTestWrite sends one frame per string, as Couatl does
func remoteTestWrite(t *testing.T, conn *websocket.Conn, frames ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, frame := range frames {
		if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
			t.Fatal(err)
		}
	}
}

// fakeRemoteRequest decodes the subset of requests observed by the fake server
type fakeRemoteRequest struct {
	Type     string          `json:"type"`
	Channels []string        `json:"channels"`
	ID       string          `json:"id"`
	Verb     string          `json:"verb"`
	Args     json.RawMessage `json:"args"`
}

// remoteTestRead checks the exact client command or subscription
func remoteTestRead(t *testing.T, conn *websocket.Conn, verb string) fakeRemoteRequest {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	kind, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var frame fakeRemoteRequest
	if kind != websocket.MessageText || json.Unmarshal(data, &frame) != nil {
		t.Fatalf("invalid client frame %q", data)
	}
	if verb == "" {
		if frame.Type != "subscribe" || !slices.Equal(frame.Channels, []string{"state"}) || frame.ID != "" {
			t.Fatalf("unexpected subscription: %s", data)
		}
	} else if frame.Type != "command" || frame.Verb != verb || frame.ID == "" {
		t.Fatalf("wanted %s command, got %s", verb, data)
	}
	return frame
}

// remoteTestResult echoes the ID of one command so other callers stay pending
func remoteTestResult(t *testing.T, conn *websocket.Conn, id string) {
	t.Helper()
	remoteTestWrite(t, conn, fmt.Sprintf(`{"v":1,"type":"result","id":%q,"ok":true}`, id))
}

// remoteTestState waits on the public notification without polling or draining Updates
func remoteTestState(t *testing.T, remote *Remote, check func(RemoteSnapshot) bool) RemoteSnapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		changed := remote.Changes()
		state := remote.Snapshot()
		if check(state) {
			return state
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("state never arrived: %+v", state)
		}
	}
}

// remoteTestCommand invokes a request concurrently with the test server
func remoteTestCommand(command func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- command() }()
	return done
}

// remoteTestCommandResult fails within the test deadline for a lost correlation
func remoteTestCommandResult(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("command result did not arrive")
		return nil
	}
}

func TestRemoteOrderedStateAndCorrelatedCommands(t *testing.T) {
	port, accept := fakeCouatl(t)
	remote := newRemote(func() int { return port }, time.Second)
	updates := remote.Updates()
	runRemoteTest(t, remote)
	conn := accept()
	remoteTestWrite(t, conn, fakeRemoteHello)
	remoteTestRead(t, conn, "")
	connected := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Connected })
	if connected.Ready {
		t.Fatal("client was ready before the subscription baseline")
	}
	remoteTestWrite(t, conn, `{"v":1,"type":"result","ok":true}`, `{"v":1,"type":"snapshot"}`)
	baseline := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Ready })
	if baseline.Services != nil {
		t.Fatal("envelope-only snapshot should have absent services")
	}
	remoteTestWrite(t, conn,
		`{"v":1,"type":"patch","path":"/handlerData","value":"`+strings.Repeat("x", 1_500_000)+`"}`,
		`{"v":1,"type":"patch","path":"/services","value":[{"id":"Departure","canTrigger":true,"state":"available","progress":{"current":1,"total":5,"unit":"pax"}}]}`,
		`{"v":1,"type":"patch","path":"/menuShown","value":true}`,
		`{"v":1,"type":"patch","path":"/menu","value":{"title":"Service","entries":["Allowed","Disabled"],"disabled":[false,true]}}`,
	)
	state := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return len(s.Menu.Entries) == 2 })
	state.Services["Departure"].Progress.Current = 99
	delete(state.Services, "Departure")
	state.Menu.Entries[0].Disabled = true
	if got := remote.Snapshot(); got.Menu.Entries[0].Disabled || got.Services["Departure"].Progress.Current != 1 {
		t.Fatalf("external snapshot mutation reached remote state: %+v", got)
	}
	if err := remote.Pick(t.Context(), state.Generation, state.Menu.Revision, 1); !errors.Is(err, ErrMenuDisabled) {
		t.Fatalf("disabled pick = %v", err)
	}
	if err := remote.Trigger(t.Context(), state.Generation, "departure"); !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("incorrectly cased service = %v", err)
	}
	trigger := remoteTestCommand(func() error { return remote.Trigger(t.Context(), state.Generation, "Departure") })
	triggerFrame := remoteTestRead(t, conn, "service.trigger")
	if string(triggerFrame.Args) != `{"service":"Departure"}` {
		t.Fatalf("service arguments = %s", triggerFrame.Args)
	}
	if err := remote.Trigger(t.Context(), state.Generation, "Departure"); !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("duplicate service request = %v", err)
	}
	pick := remoteTestCommand(func() error { return remote.Pick(t.Context(), state.Generation, state.Menu.Revision, 0) })
	pickFrame := remoteTestRead(t, conn, "menu.pick")
	if string(pickFrame.Args) != `{"index":0}` {
		t.Fatalf("pick arguments = %s", pickFrame.Args)
	}
	remoteTestWrite(t, conn, fmt.Sprintf(`{"v":1,"type":"result","id":%q,"ok":false,"error":{"code":"disabled","message":"Changed"}}`, pickFrame.ID))
	var rejected *CommandError
	if err := remoteTestCommandResult(t, pick); !errors.As(err, &rejected) || rejected.Code != "disabled" || rejected.Message != "Changed" {
		t.Fatalf("pick result = %v", err)
	}
	remoteTestResult(t, conn, triggerFrame.ID)
	if err := remoteTestCommandResult(t, trigger); err != nil {
		t.Fatal(err)
	}
	if err := remote.Trigger(t.Context(), state.Generation, "Departure"); !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("duplicate after unchanged observation = %v", err)
	}
	remoteTestWrite(t, conn,
		`{"v":1,"type":"patch","path":"/services","value":[{"id":"Departure","state":"requested"}]}`,
		`{"v":1,"type":"patch","path":"/services","value":[{"id":"Departure","state":"performing"}]}`,
		`{"v":1,"type":"patch","path":"/services","value":null}`,
		`{"v":1,"type":"patch","path":"/services","value":[]}`,
	)
	last := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.ServicesRevision >= state.ServicesRevision+4 })
	if last.Services == nil || len(last.Services) != 0 {
		t.Fatalf("empty services list must remain present: %+v", last.Services)
	}
	var states []string
	var baselines []bool
	deadline := time.After(5 * time.Second)
	for len(states) < 5 {
		select {
		case update := <-updates:
			if update.ServicesChanged && update.Snapshot.ServicesRevision >= state.ServicesRevision {
				phase := update.Snapshot.Services["Departure"].State
				states, baselines = append(states, phase), append(baselines, update.Baseline)
			}
		case <-deadline:
			t.Fatalf("missing ordered service updates: %v", states)
		}
	}
	if !slices.Equal(states, []string{"available", "requested", "performing", "", ""}) || !slices.Equal(baselines, []bool{true, false, false, false, true}) {
		t.Fatalf("service phases = %v, baselines = %v", states, baselines)
	}
	remoteTestWrite(t, conn, `{"v":1,"type":"snapshot","services":[{"id":"Departure","canTrigger":true}] ,"handlerData":"`+strings.Repeat("x", 1_500_000)+`"}`)
	fresh := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Services["Departure"].CanTrigger })
	if fresh.Menu.Visible || len(fresh.Menu.Entries) != 0 {
		t.Fatalf("full replacement retained unrelated state: %+v", fresh)
	}
	requestContext, cancelRequest := context.WithCancel(t.Context())
	defer cancelRequest()
	freshRequest := remoteTestCommand(func() error { return remote.Trigger(requestContext, fresh.Generation, "Departure") })
	frame := remoteTestRead(t, conn, "service.trigger")
	// Wait for the local write to finish so cancellation only interrupts the result wait
	remote.mu.Lock()
	cancelRequest()
	remote.mu.Unlock()
	if err := remoteTestCommandResult(t, freshRequest); !errors.Is(err, ErrOutcomeUnknown) || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel after a fresh service request reached Couatl = %v", err)
	}
	remoteTestResult(t, conn, frame.ID)
	if err := remote.Trigger(t.Context(), fresh.Generation, "Departure"); !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("unresolved request accepted again without fresh state: %v", err)
	}
}

func TestRemoteRepeatGuardWaitsForTheRequestedService(t *testing.T) {
	port, accept := fakeCouatl(t)
	remote := newRemote(func() int { return port }, time.Second)
	runRemoteTest(t, remote)
	conn := accept()
	remoteTestWrite(t, conn, fakeRemoteHello)
	remoteTestRead(t, conn, "")
	remoteTestWrite(t, conn, `{"v":1,"type":"result","ok":true}`,
		`{"v":1,"type":"snapshot","services":[{"id":"GPU","state":"available","canTrigger":true},{"id":"Catering","state":"requested"}]}`)
	state := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Ready })
	trigger := func() error { return remote.Trigger(t.Context(), state.Generation, "GPU") }
	first := remoteTestCommand(trigger)
	remoteTestResult(t, conn, remoteTestRead(t, conn, "service.trigger").ID)
	if err := remoteTestCommandResult(t, first); err != nil {
		t.Fatal(err)
	}
	remoteTestWrite(t, conn, `{"v":1,"type":"patch","path":"/services","value":[{"id":"GPU","state":"available","canTrigger":true},{"id":"Catering","state":"performing"}]}`)
	remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Services["Catering"].State == "performing" })
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := remote.Trigger(ctx, state.Generation, "GPU"); !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("unrelated progress lifted the repeat guard: %v", err)
	}
	remoteTestWrite(t, conn, `{"v":1,"type":"patch","path":"/services","value":[{"id":"GPU","state":"performing","canTrigger":true,"detail":{"connected":true}}]}`)
	remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Services["GPU"].State == "performing" })
	next := remoteTestCommand(trigger)
	remoteTestResult(t, conn, remoteTestRead(t, conn, "service.trigger").ID)
	if err := remoteTestCommandResult(t, next); err != nil {
		t.Fatal(err)
	}
}

// Billing patches replace timer state independently of service availability
func TestRemoteEquipmentTimers(t *testing.T) {
	port, accept := fakeCouatl(t)
	remote := newRemote(func() int { return port }, time.Second)
	runRemoteTest(t, remote)
	conn := accept()
	remoteTestWrite(t, conn, fakeRemoteHello)
	remoteTestRead(t, conn, "")
	remoteTestWrite(t, conn,
		`{"v":1,"type":"result","ok":true}`,
		`{"v":1,"type":"snapshot","services":[{"id":"OperateJetways"},{"id":"OperateStairs"},{"id":"GPU"}]}`,
		`{"v":1,"type":"patch","path":"/billing","value":{"timers":[{"subService":"PassengerBus","running":true},{"subService":"Jetway","running":true},{"subService":"PassengerStairs","running":false},{"subService":"GPU","running":"false"}]}}`)
	state := remoteTestState(t, remote, func(s RemoteSnapshot) bool {
		return s.Services["OperateJetways"].Timer == GPUConnected
	})
	// False means stopped, while unexpected types leave attachment unknown
	if state.Services["OperateStairs"].Timer != GPUDisconnected || state.Services["GPU"].Timer != GPUConnectionUnknown {
		t.Fatalf("unexpected equipment timers: %v", state.timers)
	}
	remoteTestWrite(t, conn, `{"v":1,"type":"patch","path":"/billing","value":null}`)
	remoteTestState(t, remote, func(s RemoteSnapshot) bool {
		return s.Ready && s.Services["OperateJetways"].Timer == GPUConnectionUnknown
	})
}

// A changed running flag can resolve an equipment request with no usable result
func TestRemoteBillingLiftsOnlyItsServiceRepeatGuard(t *testing.T) {
	port, accept := fakeCouatl(t)
	remote := newRemote(func() int { return port }, time.Second)
	runRemoteTest(t, remote)
	conn := accept()
	remoteTestWrite(t, conn, fakeRemoteHello)
	remoteTestRead(t, conn, "")
	remoteTestWrite(t, conn, `{"v":1,"type":"result","ok":true}`,
		`{"v":1,"type":"snapshot","services":[{"id":"OperateStairs","canTrigger":true}],"billing":{"timers":[{"subService":"PassengerStairs","running":false}]}}`)
	state := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Ready })
	trigger := func() error { return remote.Trigger(t.Context(), state.Generation, "OperateStairs") }
	first := remoteTestCommand(trigger)
	frame := remoteTestRead(t, conn, "service.trigger")
	remoteTestWrite(t, conn, fmt.Sprintf(`{"v":1,"type":"result","id":%q}`, frame.ID))
	if err := remoteTestCommandResult(t, first); !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("missing result status = %v", err)
	}
	// A trailing menu patch confirms receipt even when billing is unchanged
	bill := func(value string) {
		t.Helper()
		revision := remote.Snapshot().Menu.Revision
		remoteTestWrite(t, conn, `{"v":1,"type":"patch","path":"/billing","value":`+value+`}`,
			`{"v":1,"type":"patch","path":"/menuShown","value":false}`)
		remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Menu.Revision > revision })
	}
	// Bound a duplicate call if it unexpectedly reaches the wire
	guarded := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		if err := remote.Trigger(ctx, state.Generation, "OperateStairs"); !errors.Is(err, ErrServiceUnavailable) {
			t.Fatalf("duplicate stairs request = %v", err)
		}
	}
	// Missing or invalid flags and unchanged or unrelated timers cannot confirm it
	for _, value := range []string{
		`{"timers":[{"subService":"Jetway","running":true}]}`,
		`{"timers":[{"subService":"PassengerStairs","running":"true"}]}`,
		`null`,
		`{"timers":[{"subService":"PassengerStairs","running":false,"elapsed":10}]}`,
	} {
		bill(value)
		guarded()
	}
	bill(`{"timers":[{"subService":"PassengerStairs","running":true}]}`)
	next := remoteTestCommand(trigger)
	frame = remoteTestRead(t, conn, "service.trigger")
	// Even an authoritative update cannot release an in-flight request
	bill(`{"timers":[{"subService":"PassengerStairs","running":false}]}`)
	guarded()
	remoteTestResult(t, conn, frame.ID)
	if err := remoteTestCommandResult(t, next); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteGPUConnectionDetail(t *testing.T) {
	port, accept := fakeCouatl(t)
	remote := newRemote(func() int { return port }, time.Second)
	runRemoteTest(t, remote)
	conn := accept()
	remoteTestWrite(t, conn, fakeRemoteHello)
	remoteTestRead(t, conn, "")
	remoteTestWrite(t, conn,
		`{"v":1,"type":"result","ok":true}`,
		`{"v":1,"type":"snapshot","services":[{"id":"GPU","state":"performing","detail":{"connected":true}}]}`,
	)
	state := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Ready })
	generation := state.Generation
	if got := state.Services["GPU"].Detail.Connected; got != GPUConnected {
		t.Fatalf("initial GPU connection = %q", got)
	}
	for _, test := range []struct {
		detail string
		want   RemoteGPUConnection
	}{
		{`,"detail":{"connected":false}`, GPUDisconnected},
		{`,"detail":{"connected":"false"}`, GPUConnectionUnknown},
		{`,"detail":{"connected":null}`, GPUConnectionUnknown},
		{`,"detail":{"connected":0,"phase":"stale"}`, GPUConnectionUnknown},
		{`,"detail":null`, GPUConnectionUnknown},
		{`,"detail":[]`, GPUConnectionUnknown},
		{`,"detail":"unavailable"`, GPUConnectionUnknown},
		{"", GPUConnectionUnknown},
		{`,"detail":{"connected":true,"phase":"ready"}`, GPUConnected},
	} {
		revision := state.ServicesRevision
		remoteTestWrite(t, conn, `{"v":1,"type":"patch","path":"/services","value":[{"id":"GPU","state":"performing"`+test.detail+`}]}`)
		state = remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.ServicesRevision > revision })
		if got := state.Services["GPU"].Detail.Connected; !state.Ready || state.Generation != generation || got != test.want {
			t.Fatalf("GPU detail %q: ready = %t, generation = %d, connection = %q, want generation %d and connection %q",
				test.detail, state.Ready, state.Generation, got, generation, test.want)
		}
	}
}

func TestRemoteMenuAndPromptTargets(t *testing.T) {
	port, accept := fakeCouatl(t)
	remote := newRemote(func() int { return port }, time.Second)
	runRemoteTest(t, remote)
	conn := accept()
	remoteTestWrite(t, conn, fakeRemoteHello)
	remoteTestRead(t, conn, "")
	remoteTestWrite(t, conn,
		`{"v":1,"type":"result","ok":true}`,
		`{"v":1,"type":"snapshot","menuShown":true,"menu":{"title":"Old","entries":["Old row"]},"prompt":{"kind":"text","gen":902,"title":"Gate","maxLength":4}}`,
	)
	first := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Ready })
	if first.Prompt == nil || first.Prompt.Title != "Gate" {
		t.Fatalf("text prompt not available: %+v", first.Prompt)
	}
	if err := remote.OpenMenu(t.Context(), first.Generation); !errors.Is(err, ErrStaleState) {
		t.Fatalf("open would replace the live menu or prompt: %v", err)
	}
	if err := remote.SubmitInput(t.Context(), first.Generation, first.Prompt.Token, "Gate 12"); err == nil {
		t.Fatal("oversize text prompt answer succeeded")
	}
	answer := remoteTestCommand(func() error { return remote.SubmitInput(t.Context(), first.Generation, first.Prompt.Token, "A12") })
	answerFrame := remoteTestRead(t, conn, "input.submit")
	if string(answerFrame.Args) != `{"gen":902,"text":"A12"}` {
		t.Fatalf("input arguments = %s", answerFrame.Args)
	}
	if err := remote.CancelInput(t.Context(), first.Generation, first.Prompt.Token); !errors.Is(err, ErrStaleState) {
		t.Fatalf("concurrent prompt answer = %v", err)
	}
	remoteTestResult(t, conn, answerFrame.ID)
	if err := remoteTestCommandResult(t, answer); err != nil {
		t.Fatal(err)
	}
	if err := remote.CancelInput(t.Context(), first.Generation, first.Prompt.Token); !errors.Is(err, ErrStaleState) {
		t.Fatalf("repeat prompted answer after success = %v", err)
	}
	remoteTestWrite(t, conn,
		`{"v":1,"type":"patch","path":"/prompt","value":null}`,
		`{"v":1,"type":"patch","path":"/menuShown","value":false}`,
		`{"v":1,"type":"patch","path":"/menuShown","value":true}`,
	)
	second := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Menu.Revision >= first.Menu.Revision+2 })
	if !second.Menu.Visible || len(second.Menu.Entries) != 0 || second.Prompt != nil {
		t.Fatalf("old menu or prompt returned after reopening: %+v", second)
	}
	if err := remote.CloseMenuAt(t.Context(), first.Generation, first.Menu.Revision); !errors.Is(err, ErrStaleState) {
		t.Fatalf("guarded close of old menu = %v", err)
	}
	if err := remote.Pick(t.Context(), second.Generation, second.Menu.Revision, 0); !errors.Is(err, ErrStaleState) {
		t.Fatalf("pick with stale rows = %v", err)
	}
	remoteTestWrite(t, conn,
		`{"v":1,"type":"patch","path":"/menuShown","value":false}`,
		`{"v":1,"type":"patch","path":"/menu","value":{"title":"New","entries":["New row"]}}`,
		`{"v":1,"type":"patch","path":"/menuShown","value":true}`,
		`{"v":1,"type":"patch","path":"/prompt","value":{"kind":"text","gen":902}}`,
	)
	third := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Prompt != nil })
	if !third.Menu.Visible || len(third.Menu.Entries) != 1 || third.Menu.Entries[0].Text != "New row" || third.Prompt.Token == first.Prompt.Token {
		t.Fatalf("fresh staged menu or reused wire generation lost: %+v", third)
	}
	if err := remote.SubmitInput(t.Context(), first.Generation, first.Prompt.Token, "A14"); !errors.Is(err, ErrStaleState) {
		t.Fatalf("answer to cleared local token = %v", err)
	}
	cancel := remoteTestCommand(func() error { return remote.CancelInput(t.Context(), third.Generation, third.Prompt.Token) })
	cancelFrame := remoteTestRead(t, conn, "input.cancel")
	if string(cancelFrame.Args) != `{"gen":902}` {
		t.Fatalf("cancel arguments = %s", cancelFrame.Args)
	}
	remoteTestResult(t, conn, cancelFrame.ID)
	if err := remoteTestCommandResult(t, cancel); err != nil {
		t.Fatal(err)
	}

	// Toggle sends one verb so Couatl can use its current visibility.
	toggle := remoteTestCommand(func() error { return remote.ToggleMenu(t.Context(), third.Generation) })
	toggleFrame := remoteTestRead(t, conn, "menu.toggle")
	remoteTestResult(t, conn, toggleFrame.ID)
	if err := remoteTestCommandResult(t, toggle); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteEngineRefreshAndReconnectDiscovery(t *testing.T) {
	firstPort, firstAccept := fakeCouatl(t)
	secondPort, secondAccept := fakeCouatl(t)
	appData := t.TempDir()
	t.Setenv("APPDATA", appData)
	if err := os.Mkdir(filepath.Join(appData, "Virtuali"), 0700); err != nil {
		t.Fatal(err)
	}
	configure := func(port int) {
		t.Helper()
		ini := fmt.Sprintf("[gsx]\nremote_server_port = %d\n", port)
		if err := os.WriteFile(filepath.Join(appData, "Virtuali", "CouatlAddons.ini"), []byte(ini), 0600); err != nil {
			t.Fatal(err)
		}
	}
	configure(firstPort)
	remote := newRemote(discoverRemotePort, 20*time.Millisecond)
	runRemoteTest(t, remote)
	conn := firstAccept()
	remoteTestWrite(t, conn, strings.Replace(fakeRemoteHello, `"gsxRunning":true`, `"gsxRunning":false`, 1))
	remoteTestRead(t, conn, "")
	remoteTestWrite(t, conn,
		`{"v":1,"type":"result","ok":true}`,
		`{"v":1,"type":"snapshot","menuShown":true,"prompt":{"kind":"text","gen":2}}`,
	)
	cold := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.ServicesRevision != 0 })
	if !cold.Connected || cold.Ready || cold.Menu.Visible || cold.Prompt != nil {
		t.Fatalf("offline session exposed state: %+v", cold)
	}
	if err := remote.OpenMenu(t.Context(), cold.Generation); !errors.Is(err, ErrNotReady) {
		t.Fatalf("offline command = %v", err)
	}
	remoteTestWrite(t, conn, `{"v":1,"type":"event","topic":"engine","gsxRunning":true}`)
	refresh := remoteTestRead(t, conn, "state.get")
	remoteTestResult(t, conn, refresh.ID)
	remoteTestWrite(t, conn, `{"v":1,"type":"snapshot","services":[{"id":"GPU","canTrigger":true}]}`)
	ready := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Ready })
	lost := remoteTestCommand(func() error { return remote.Trigger(t.Context(), ready.Generation, "GPU") })
	remoteTestRead(t, conn, "service.trigger")
	remoteTestWrite(t, conn, `{"v":1,"type":"event","topic":"engine","gsxRunning":false,"restarting":true}`)
	retired := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Restarting })
	if retired.Generation == ready.Generation || retired.Ready || retired.Services != nil {
		t.Fatalf("restart did not retire remote targets: %+v", retired)
	}
	if err := remoteTestCommandResult(t, lost); !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("interrupted command = %v", err)
	}
	configure(secondPort)
	conn.CloseNow()
	conn = secondAccept()
	remoteTestWrite(t, conn, fakeRemoteHello)
	remoteTestRead(t, conn, "")
	remoteTestWrite(t, conn, `{"v":1,"type":"result","ok":true}`, `{"v":1,"type":"snapshot"}`)
	reconnected := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Ready && s.Generation != ready.Generation })
	if reconnected.Restarting || reconnected.Services != nil {
		t.Fatalf("reconnect retained stale state: %+v", reconnected)
	}
	if err := remote.Trigger(t.Context(), ready.Generation, "GPU"); !errors.Is(err, ErrStaleState) {
		t.Fatalf("retired command target = %v", err)
	}
	// A changes-only consumer must leave no backlog after repeated state messages
	remote.mu.Lock()
	queued := len(remote.queue)
	remote.mu.Unlock()
	if queued != 0 {
		t.Fatalf("unsubscribed client retained %d updates", queued)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, data, err := conn.Read(ctx); err == nil {
		t.Fatalf("command replayed after reconnect: %s", data)
	}
}

func TestRemoteRejectsBadHello(t *testing.T) {
	for _, test := range []struct{ name, hello string }{
		{"wire version", strings.Replace(fakeRemoteHello, `"v":1`, `"v":2`, 1)},
		{"advertised protocol", strings.Replace(fakeRemoteHello, `"protocol":1`, `"protocol":2`, 1)},
		{"authentication", strings.Replace(fakeRemoteHello, `"authRequired":false`, `"authRequired":true`, 1)},
		{"state capability", strings.Replace(fakeRemoteHello, `"state",`, ``, 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			port, accept := fakeCouatl(t)
			remote := newRemote(func() int { return port }, time.Second)
			runRemoteTest(t, remote)
			conn := accept()
			remoteTestWrite(t, conn, test.hello)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if _, data, err := conn.Read(ctx); err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("invalid greeting left the socket active: body=%q error=%v", data, err)
			}
			if state := remote.Snapshot(); state.Connected || state.Ready {
				t.Fatalf("invalid greeting exposed a session: %+v", state)
			}
		})
	}
}

func TestRemotePartialCapabilities(t *testing.T) {
	port, accept := fakeCouatl(t)
	remote := newRemote(func() int { return port }, time.Second)
	runRemoteTest(t, remote)
	conn := accept()
	remoteTestWrite(t, conn, strings.Replace(fakeRemoteHello, `"services","menu","prompts"`, `"future-feature","menu"`, 1))
	remoteTestRead(t, conn, "")
	remoteTestWrite(t, conn, `{"v":1,"type":"result","ok":true}`, `{"v":1,"type":"snapshot"}`)
	state := remoteTestState(t, remote, func(s RemoteSnapshot) bool { return s.Ready })
	if !state.Capabilities.Menu || state.Capabilities.Services || state.Capabilities.Prompts {
		t.Fatalf("unexpected capabilities: %+v", state.Capabilities)
	}
	if err := remote.Trigger(t.Context(), state.Generation, "GPU"); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("unsupported service request = %v", err)
	}
	if err := remote.CancelInput(t.Context(), state.Generation, 1); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("unsupported prompt request = %v", err)
	}
	open := remoteTestCommand(func() error { return remote.OpenMenu(t.Context(), state.Generation) })
	frame := remoteTestRead(t, conn, "menu.open")
	remoteTestResult(t, conn, frame.ID)
	if err := remoteTestCommandResult(t, open); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverRemotePort(t *testing.T) {
	appData := t.TempDir()
	t.Setenv("APPDATA", appData)
	path := filepath.Join(appData, "Virtuali", "CouatlAddons.ini")
	if got := discoverRemotePort(); got != defaultRemotePort {
		t.Fatalf("missing INI port = %d", got)
	}
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		ini  string
		want int
	}{
		{"\ufeff[GSX]\r\n remote_server_port = 9051 ; current port\r\n", 9051},
		{"[other]\nremote_server_port=9051\n[gsx]\n", defaultRemotePort},
		{"[gsx\nremote_server_port=9051", defaultRemotePort},
		{"[gsx]\nremote_server_port=65536", defaultRemotePort},
		{"[gsx]\nremote_server_port=0", defaultRemotePort},
	} {
		if err := os.WriteFile(path, []byte(test.ini), 0600); err != nil {
			t.Fatal(err)
		}
		if got := discoverRemotePort(); got != test.want {
			t.Errorf("port for %q = %d, want %d", test.ini, got, test.want)
		}
	}
}
