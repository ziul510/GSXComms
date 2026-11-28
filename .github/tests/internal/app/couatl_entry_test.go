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
		if err := send("snapshot", map[string]any{"services": []map[string]any{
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
	defer server.Close()

	appData := t.TempDir()
	virtuali := filepath.Join(appData, "Virtuali")
	if err := os.Mkdir(virtuali, 0o700); err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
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
	go s.simulator(remote)
	defer func() {
		cancel()
		<-s.done
	}()

	// Pump the headless window so the production callbacks can update its state.
	wait := func(label string, ready func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			s.main.FrameFn()
			if ready() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("desktop did not reach %s. Logs: %s", label, strings.Join(s.lines, "\n"))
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
	wait("ready", func() bool { return s.live.Ready && len(s.live.Services) == 2 })
	s.submit("request GPU")
	wait("service unavailable", func() bool {
		return strings.Contains(strings.Join(s.lines, "\n"), "cannot be requested now")
	})
	s.submit("request boarding")
	check("service.trigger", "service", "Boarding")
	wait("request accepted", func() bool {
		return strings.Contains(strings.Join(s.lines, "\n"), "request accepted")
	})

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
