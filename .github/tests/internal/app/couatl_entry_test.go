// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/go-gui-org/go-gui/gui"
	"github.com/ziul510/GSXCommsGo/internal/config"
	"github.com/ziul510/GSXCommsGo/internal/gsx"
)

type desktopWireCommand struct {
	Type, Verb, ID string
	Args           map[string]any
}

// Start the production desktop worker with a loopback Couatl and no audio device
func startDesktopCouatl(t *testing.T, address string) *state {
	t.Helper()
	appData := t.TempDir()
	virtuali := filepath.Join(appData, "Virtuali")
	if err := os.Mkdir(virtuali, 0o700); err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(virtuali, "CouatlAddons.ini"), []byte("[gsx]\nremote_server_port="+port+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("APPDATA", appData)

	remote := gsx.NewRemote()
	ctx, cancel := context.WithCancel(t.Context())
	s := &state{
		ctx: ctx, dir: t.TempDir(), cfg: config.Defaults(), remote: remote, speechReady: true,
		jobs: make(chan remoteJob, 4), answers: make(chan remoteJob, 4), done: make(chan struct{}),
		audioWake: make(chan struct{}, 1),
	}
	s.cfg.Put("simulation_mode", true)
	s.cfg.Put("auto_connect_sim", false)
	s.cfg.Put("auto_select_operator", false)
	s.cfg.Put("mute_gsx_audio_during_crew_voice", false)
	s.main = gui.NewTestWindow(t, gui.WindowCfg{State: s})
	t.Cleanup(func() {
		cancel()
		<-s.done
	})
	go s.simulator(remote)
	return s
}

// Pump production window callbacks until the expected update has been applied
func waitDesktopCouatl(t *testing.T, s *state, label string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.main.FrameFn()
		if ready() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("desktop did not reach %s. Logs: %s", label, strings.Join(s.lines, "\n"))
}

// Run the desktop command worker over the same socket discovery used by the app.
func TestDesktopCommandsUseCouatlRemote(t *testing.T) {
	wire := make(chan desktopWireCommand, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()

		// Add the wire envelope to each state or result frame.
		send := func(kind string, fields map[string]any) error {
			fields["v"], fields["type"], fields["ts"] = 1, kind, 1
			return wsjson.Write(ctx, conn, fields)
		}
		if err := send("hello", map[string]any{
			"protocol": 1, "engine": "couatl", "sim": "MSFS", "gsxRunning": true, "authRequired": false,
			"capabilities": []string{"state", "services", "menu", "prompts"},
		}); err != nil {
			t.Error(err)
			return
		}
		var subscription struct {
			Type     string
			Channels []string
		}
		if err := wsjson.Read(ctx, conn, &subscription); err != nil || subscription.Type != "subscribe" ||
			len(subscription.Channels) != 1 || subscription.Channels[0] != "state" {
			t.Errorf("unexpected subscription: %+v, %v", subscription, err)
			return
		}
		if err := send("result", map[string]any{"ok": true}); err != nil {
			t.Error(err)
			return
		}
		// A loaded gate can offer deboarding with equipment already in use
		if err := send("snapshot", map[string]any{"billing": map[string]any{"timers": []map[string]any{
			{"subService": "PassengerStairs", "running": true},
		}}, "services": []map[string]any{
			{"id": "Deboarding", "state": "available", "canTrigger": true},
			{"id": "OperateStairs", "displayName": "Stairs", "state": "available", "canTrigger": true},
			{"id": "Boarding", "state": "available", "canTrigger": true},
			{"id": "GPU", "state": "unavailable", "canTrigger": false},
		}}); err != nil {
			t.Error(err)
			return
		}
		for {
			var command desktopWireCommand
			if err := wsjson.Read(ctx, conn, &command); err != nil {
				return
			}
			wire <- command
			if err := send("result", map[string]any{"id": command.ID, "ok": true}); err != nil {
				t.Error(err)
				return
			}
			switch command.Verb {
			case "menu.open":
				if err := send("patch", map[string]any{"path": "/menu", "value": map[string]any{
					"title": "Ramp", "entries": []string{"Follow up", "Disabled"}, "disabled": []bool{false, true},
				}}); err != nil {
					t.Error(err)
					return
				}
				if err := send("patch", map[string]any{"path": "/menuShown", "value": true}); err != nil {
					t.Error(err)
					return
				}
			case "menu.pick":
				if err := send("patch", map[string]any{"path": "/menuShown", "value": false}); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}))
	t.Cleanup(server.Close)
	s := startDesktopCouatl(t, server.Listener.Addr().String())
	wait := func(label string, ready func() bool) {
		t.Helper()
		waitDesktopCouatl(t, s, label, ready)
	}
	// Check the command actually arrived at Couatl, including its correlation ID.
	check := func(verb, arg string, want any) {
		t.Helper()
		select {
		case command := <-wire:
			if command.Type != "command" || command.ID == "" || command.Verb != verb || command.Args[arg] != want {
				t.Fatalf("expected %s %s=%v, got %+v", verb, arg, want, command)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("no Couatl command for %s", verb)
		}
	}
	wait("ready", func() bool { return s.live.Ready && len(s.live.Services) == 4 })
	// No command or crew reply belongs to the initial subscription
	if len(wire) != 0 || len(s.audioQueue) != 0 {
		t.Fatal("connection initiated an action")
	}
	// Billing and service availability describe different states
	if status := serviceStatus(s.live.Services["OperateStairs"]); status != "Stairs available · connected" {
		t.Fatalf("stairs baseline = %q", status)
	}
	s.submit("request GPU")
	wait("service unavailable", func() bool {
		return strings.Contains(strings.Join(s.lines, "\n"), "cannot be requested now")
	})
	s.submit("request boarding")
	check("service.trigger", "service", "Boarding")
	wait("request accepted", func() bool {
		return strings.Contains(strings.Join(s.lines, "\n"), "request accepted")
	})
	s.audioMu.Lock()
	var cues []string
	for _, request := range s.audioQueue {
		cues = append(cues, request.cue)
	}
	s.audioMu.Unlock()
	if !slices.Equal(cues, []string{"error", "boarding"}) || s.live.Services["Boarding"].State != "available" {
		t.Fatalf("expected one spoken boarding reply on acceptance, got %q", cues)
	}

	s.toggleMenu()
	check("menu.open", "", nil)
	wait("visible menu", func() bool { return s.live.Menu.Visible && len(s.live.Menu.Entries) == 2 })
	s.selectMenuRow(s.live, 1)
	wait("disabled choice rejected", func() bool {
		return strings.Contains(strings.Join(s.lines, "\n"), "disabled")
	})
	s.selectMenuRow(s.live, 0)
	check("menu.pick", "index", float64(0))
	wait("menu closed", func() bool { return !s.live.Menu.Visible })
}

func TestDesktopGPUAudioAcrossCouatlReconnect(t *testing.T) {
	connections := make(chan *websocket.Conn, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		select {
		case connections <- conn:
		case <-t.Context().Done():
			conn.CloseNow()
		}
	}))
	t.Cleanup(server.Close)
	s := startDesktopCouatl(t, server.Listener.Addr().String())
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	// Keep the fuel service alongside the GPU so unrelated updates share its wire path
	services := func(gpuPhase string, detail any, fuelPhase, progress string) []map[string]any {
		gpu := map[string]any{"id": "GPU", "state": gpuPhase, "canTrigger": gpuPhase == "available"}
		if detail != nil {
			gpu["detail"] = detail
		}
		return []map[string]any{gpu, {"id": "Refueling", "state": fuelPhase, "progressText": progress}}
	}
	attached := map[string]any{"connected": true}
	detached := map[string]any{"connected": false}
	send := func(conn *websocket.Conn, kind string, fields map[string]any) {
		t.Helper()
		fields["v"], fields["type"], fields["ts"] = 1, kind, 1
		if err := wsjson.Write(ctx, conn, fields); err != nil {
			t.Fatalf("send %s: %v", kind, err)
		}
	}
	// Give each new socket its own subscription and snapshot
	startSession := func(baseline []map[string]any) *websocket.Conn {
		t.Helper()
		var conn *websocket.Conn
		select {
		case conn = <-connections:
			t.Cleanup(func() { conn.CloseNow() })
		case <-time.After(5 * time.Second):
			t.Fatal("desktop did not connect to Couatl")
		}
		send(conn, "hello", map[string]any{
			"protocol": 1, "gsxRunning": true, "authRequired": false,
			"capabilities": []string{"state", "services"},
		})
		var subscription struct {
			Type     string
			Channels []string
		}
		if err := wsjson.Read(ctx, conn, &subscription); err != nil || subscription.Type != "subscribe" ||
			!slices.Equal(subscription.Channels, []string{"state"}) {
			t.Fatalf("unexpected subscription: %+v, %v", subscription, err)
		}
		send(conn, "result", map[string]any{"ok": true})
		send(conn, "snapshot", map[string]any{"services": baseline})
		waitDesktopCouatl(t, s, "service snapshot", func() bool { return s.live.Ready && len(s.live.Services) == 2 })
		return conn
	}
	// Check each patch after the UI consumes it, including updates that should stay silent
	patch := func(conn *websocket.Conn, serviceList []map[string]any) {
		t.Helper()
		revision := s.live.ServicesRevision
		send(conn, "patch", map[string]any{"path": "/services", "value": serviceList})
		waitDesktopCouatl(t, s, "service patch", func() bool { return s.live.Ready && s.live.ServicesRevision > revision })
	}
	checkCues := func(want ...string) {
		t.Helper()
		s.audioMu.Lock()
		defer s.audioMu.Unlock()
		var got []string
		for _, cue := range s.audioQueue {
			got = append(got, cue.cue)
			if cue.gsxGeneration != nil && *cue.gsxGeneration != s.live.Generation {
				t.Fatalf("audio survived retirement of generation %d", *cue.gsxGeneration)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("audio cues = %q, want %q. Logs: %s", got, want, strings.Join(s.lines, "\n"))
		}
	}

	first := startSession(services("available", detached, "performing", "10%"))
	checkCues()
	s.submit("request GPU")
	var trigger desktopWireCommand
	if err := wsjson.Read(ctx, first, &trigger); err != nil || trigger.Type != "command" ||
		trigger.Verb != "service.trigger" || trigger.ID == "" || trigger.Args["service"] != "GPU" {
		t.Fatalf("unexpected GPU request: %+v, %v", trigger, err)
	}
	send(first, "result", map[string]any{"id": trigger.ID, "ok": true})
	waitDesktopCouatl(t, s, "GPU request acknowledgement", func() bool {
		return strings.Contains(strings.Join(s.lines, "\n"), "request accepted")
	})
	// The acknowledgement must not depend on another service patch
	checkCues(gpuConnectCue)

	patch(first, services("performing", attached, "performing", "10%"))
	checkCues(gpuConnectCue)
	for _, detail := range []any{attached, nil, []any{}, map[string]any{"connected": "false"}, attached} {
		patch(first, services("performing", detail, "performing", "40%"))
		checkCues(gpuConnectCue)
	}
	patch(first, services("performing", detached, "completed", "100%"))
	checkCues(gpuConnectCue, gpuDisconnectCue)
	if !strings.Contains(serviceStatus(s.live.Services["Refueling"]), "100%") {
		t.Fatal("refueling progress was lost in the GPU update")
	}

	s.cue(s.cfg, "greeting", false)
	generation := s.live.Generation
	first.CloseNow()
	waitDesktopCouatl(t, s, "retired socket", func() bool {
		return !s.live.Ready && s.live.Generation > generation
	})
	checkCues("greeting")

	second := startSession(services("performing", attached, "completed", "100%"))
	checkCues("greeting")
	patch(second, services("performing", detached, "completed", "100%"))
	checkCues("greeting", gpuDisconnectCue)
	patch(second, services("performing", detached, "completed", "100%"))
	checkCues("greeting", gpuDisconnectCue)
}
