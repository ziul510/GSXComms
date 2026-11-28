// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"github.com/ziul510/GSXCommsGo/internal/gsx"
)

func TestConsoleInputKeepsPrintableExtendedCodeUnit(t *testing.T) {
	if size := unsafe.Sizeof(consoleInputRecord{}); size != 20 {
		t.Fatalf("Win32 INPUT_RECORD size = %d, want 20", size)
	}
	for _, event := range []consoleInputRecord{
		{eventType: 1, keyDown: 1, character: 'à'},
		{eventType: 1, keyDown: 1, character: '\r'},
	} {
		if got := event.typedCharacter(); got != rune(event.character) {
			t.Fatalf("key down returned %q, want %q", got, rune(event.character))
		}
	}
	if got := (consoleInputRecord{eventType: 1, keyDown: 1, virtualKey: 0x26}).typedCharacter(); got != 0 {
		t.Fatalf("arrow key returned %q", got)
	}
}

// Keep IPC tests focused on replies and the commands handed to the remote client.
type ipcRemote struct {
	state            gsx.RemoteSnapshot
	changes          chan struct{}
	open, close      int
	picks            []int
	pickErr          error
	afterPick        func()
	submits, cancels []uint64
}

func (r *ipcRemote) Snapshot() gsx.RemoteSnapshot { return r.state }
func (r *ipcRemote) Changes() <-chan struct{}     { return r.changes }

func (r *ipcRemote) OpenMenu(context.Context, uint64) error {
	r.open++
	r.state.Menu.Visible = true
	r.state.Menu.Revision++
	return nil
}

func (r *ipcRemote) CloseMenu(context.Context, uint64) error {
	r.close++
	r.state.Menu.Visible = false
	r.state.Menu.Revision++
	return nil
}

func (r *ipcRemote) CloseMenuAt(ctx context.Context, generation, revision uint64) error {
	if r.state.Generation != generation || r.state.Menu.Revision != revision {
		return gsx.ErrStaleState
	}
	return r.CloseMenu(ctx, generation)
}

func (r *ipcRemote) ToggleMenu(ctx context.Context, generation uint64) error {
	if r.state.Menu.Visible {
		return r.CloseMenu(ctx, generation)
	}
	return r.OpenMenu(ctx, generation)
}

func (r *ipcRemote) Pick(_ context.Context, generation, revision uint64, index int) error {
	if r.state.Generation != generation || r.state.Menu.Revision != revision {
		return gsx.ErrStaleState
	}
	r.picks = append(r.picks, index)
	if r.afterPick != nil {
		r.afterPick()
	}
	return r.pickErr
}

func (r *ipcRemote) SubmitInput(_ context.Context, _, token uint64, _ string) error {
	r.submits = append(r.submits, token)
	return nil
}

func (r *ipcRemote) CancelInput(_ context.Context, _, token uint64) error {
	r.cancels = append(r.cancels, token)
	return nil
}

// Decode every line to detect dropped replies or output outside the IPC format.
func ipcReplies(t *testing.T, remote *ipcRemote, commands ...string) []map[string]any {
	t.Helper()
	var output bytes.Buffer
	ipc(t.Context(), &menuControl{remote: remote}, strings.NewReader(strings.Join(commands, "\n")), &output)
	decoder := json.NewDecoder(&output)
	var replies []map[string]any
	for {
		var reply map[string]any
		err := decoder.Decode(&reply)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		replies = append(replies, reply)
	}
	if len(replies) != len(commands)+1 {
		t.Fatalf("got %d replies for %d commands, plus ready: %v", len(replies), len(commands), replies)
	}
	return replies
}

func TestIPCRespondsBeforeCouatlConnects(t *testing.T) {
	replies := ipcReplies(t, &ipcRemote{}, "PING", "GET_MENU", "SHUTDOWN")
	if replies[0]["ready"] != true || replies[0]["connected"] != false || replies[1]["connected"] != false ||
		replies[2]["active"] != false || replies[3]["shutdown"] != true {
		t.Fatalf("unexpected offline replies: %v", replies)
	}
}

func TestIPCReportsChoicesAndAnswersCurrentPrompt(t *testing.T) {
	remote := &ipcRemote{state: gsx.RemoteSnapshot{Connected: true, Ready: true, Generation: 3,
		Menu: gsx.RemoteMenu{Title: "Ramp", Entries: []gsx.RemoteMenuEntry{
			{Index: 0, Text: "Select parking"}, {Index: 1, Text: "Disabled", Disabled: true},
		}},
	}}
	remote.afterPick = func() {
		remote.state.Prompt = &gsx.RemotePrompt{Token: 7, Title: "Parking", Description: "Enter gate", Default: "A1", MaxLength: 8}
		remote.state.Menu.Revision++
	}
	replies := ipcReplies(t, remote, "PING", "OPEN_MENU", "GET_MENU", "SELECT:1", "SELECT:0",
		"SELECT:0", "GET_MENU", "SUBMIT_INPUT:{\"gen\":6,\"text\":\"A12\"}",
		"SUBMIT_INPUT:{\"gen\":7,\"text\":\"too long!\"}", "SUBMIT_INPUT:{\"gen\":7,\"text\":\"A12\"}",
		"CANCEL_INPUT:7", "SHUTDOWN")
	if replies[1]["connected"] != true || replies[2]["menu_opened"] != true ||
		replies[3]["title"] != "Ramp" || replies[3]["remote_active"] != true ||
		!reflect.DeepEqual(replies[3]["options"], []any{"Select parking", "Disabled"}) ||
		!reflect.DeepEqual(replies[3]["disabled"], []any{false, true}) {
		t.Fatalf("unexpected menu replies: %v", replies[:4])
	}
	if replies[4]["success"] != false || replies[5]["success"] != true || replies[6]["success"] != false ||
		!reflect.DeepEqual(remote.picks, []int{0}) {
		t.Fatalf("unexpected select replies or picks: %v, %v", replies[4:7], remote.picks)
	}
	prompt, ok := replies[7]["prompt"].(map[string]any)
	if !ok || prompt["gen"] != float64(7) || prompt["default"] != "A1" || prompt["maxLength"] != float64(8) {
		t.Fatalf("unexpected prompt reply: %v", replies[7])
	}
	if replies[8]["success"] != false || replies[9]["success"] != false || replies[10]["success"] != true ||
		replies[11]["success"] != false || !reflect.DeepEqual(remote.submits, []uint64{7}) || len(remote.cancels) != 0 {
		t.Fatalf("unexpected input replies: %v, submits %v, cancels %v", replies[8:12], remote.submits, remote.cancels)
	}
}

func TestCLILeavesMenuChangedByAnotherClientOpen(t *testing.T) {
	remote := &ipcRemote{state: gsx.RemoteSnapshot{Ready: true, Generation: 1,
		Menu: gsx.RemoteMenu{Revision: 1, Entries: []gsx.RemoteMenuEntry{{Index: 0, Text: "Old option"}}},
	}}
	controller := &menuControl{remote: remote}
	if !controller.open(t.Context(), false) || !controller.active(remote.state) {
		t.Fatal("CLI did not acquire its opened menu")
	}
	remote.state.Menu.Revision++
	remote.state.Menu.Entries = []gsx.RemoteMenuEntry{{Index: 0, Text: "Different option"}}
	if controller.selectRow(t.Context(), remote.state, 0) {
		t.Fatal("CLI selected a different option than the client received")
	}
	controller.releaseIdle()
	if remote.close != 0 || !remote.state.Menu.Visible {
		t.Fatal("CLI closed a page changed by another client")
	}
	if !controller.close(t.Context()) || remote.close != 1 {
		t.Fatal("explicit close did not close the live menu")
	}
}

func TestCLIRejectsRepeatOfUncertainMenuPick(t *testing.T) {
	remote := &ipcRemote{pickErr: gsx.ErrOutcomeUnknown, state: gsx.RemoteSnapshot{Ready: true, Generation: 1,
		Menu: gsx.RemoteMenu{Visible: true, Revision: 1, Entries: []gsx.RemoteMenuEntry{{Index: 0, Text: "Operate"}}},
	}}
	controller := &menuControl{remote: remote}
	if controller.selectRow(t.Context(), remote.state, 0) || controller.selectRow(t.Context(), remote.state, 0) {
		t.Fatal("CLI reported an uncertain pick as successful")
	}
	if !reflect.DeepEqual(remote.picks, []int{0}) {
		t.Fatalf("CLI replayed an uncertain pick: %v", remote.picks)
	}
}
