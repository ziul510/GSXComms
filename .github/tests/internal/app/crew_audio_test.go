// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"encoding/binary"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-gui-org/go-gui/gui"
	"github.com/ziul510/GSXCommsGo/internal/config"
	"github.com/ziul510/GSXCommsGo/internal/gsx"
)

// A slow watchdog must never stall menu work or delay playback beyond its budget
func TestCrewMuteDoesNotBlockMenuOrPlayback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var m crewMute
		started := make(chan struct{})
		finished := make(chan struct{})
		start := time.Now()
		ready, releaseMenu := m.hold(t.Context(), 20*time.Second, func(ctx context.Context, _ func()) {
			close(started)
			<-ctx.Done()
			close(finished)
		})
		<-started
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("menu blocked for %s", elapsed)
		}
		releaseMenu()
		reuseWatchdog := func(context.Context, func()) {
			t.Error("overlapping audio started a second watchdog")
		}
		playbackReady, releaseAudio := m.hold(t.Context(), 3950*time.Millisecond, reuseWatchdog)
		if playbackReady != ready {
			t.Fatal("menu and playback should share the pending watchdog")
		}
		waitForMute(t.Context(), playbackReady, 100*time.Millisecond)
		if elapsed := time.Since(start); elapsed != 100*time.Millisecond {
			t.Fatalf("playback blocked for %s", elapsed)
		}
		time.Sleep(4 * time.Second)
		releaseAudio()
		// Another choice must restart the 20-second window on the same watchdog.
		_, releaseNext := m.hold(t.Context(), 20*time.Second, reuseWatchdog)
		releaseNext()
		// A shorter clip must leave the later deadline in place.
		_, releaseClip := m.hold(t.Context(), 3950*time.Millisecond, reuseWatchdog)
		releaseClip()
		<-finished
		if elapsed := time.Since(start); elapsed != 24100*time.Millisecond {
			t.Fatalf("watchdog stopped at %s", elapsed)
		}
	})
}

// Only predefined diagnostics may reach logs that users can share
func TestSafeWatchdogDiagnostic(t *testing.T) {
	for input, want := range map[string]string{
		"Core Audio method 3 failed (0x80004002)":                 "Core Audio method 3 failed (0x80004002)",
		"another GSX mute request is still active":                "another GSX mute request is still active",
		`write mute journal: open C:\Users\private\gsx-mute.json`: "write mute journal",
		"mute journal has invalid JSON: secret":                   "mute journal has invalid JSON",
		"unexpected private child output":                         "",
	} {
		if got := safeWatchdogDiagnostic(input); got != want {
			t.Errorf("safeWatchdogDiagnostic(%q) = %q, want %q", input, got, want)
		}
	}
}

// Build a complete service update like the transport publishes
func crewServiceUpdate(generation uint64, baseline bool, services ...gsx.RemoteService) gsx.RemoteUpdate {
	snapshot := gsx.RemoteSnapshot{Generation: generation, Connected: true, Ready: true}
	if services != nil {
		snapshot.Services = make(map[string]gsx.RemoteService, len(services))
		for _, service := range services {
			snapshot.Services[service.ID] = service
		}
	}
	return gsx.RemoteUpdate{Snapshot: snapshot, ServicesChanged: true, Baseline: baseline}
}

func TestCrewReportsObservedServicePhases(t *testing.T) {
	s := &state{ctx: t.Context(), cfg: config.Defaults()}
	service := gsx.RemoteService{ID: "Boarding", State: "available"}
	s.observeServices(crewServiceUpdate(1, true, service))
	if len(s.lines) != 0 || len(s.audioQueue) != 0 {
		t.Fatal("connection baseline produced service feedback")
	}

	// A reply or menu update alone cannot establish a service transition
	service.State = "requested"
	unrelated := crewServiceUpdate(1, false, service)
	unrelated.ServicesChanged = false
	s.observeServices(unrelated)
	if len(s.lines) != 0 || len(s.audioQueue) != 0 {
		t.Fatal("an update without changed services produced service feedback")
	}

	// A native action is observed with no accepted command in the app
	s.observeServices(crewServiceUpdate(1, false, service))
	service.Waiting, service.StatusText = true, "Waiting for\njetway"
	s.observeServices(crewServiceUpdate(1, false, service))
	service.State, service.Waiting, service.StatusText = "performing", false, ""
	service.Progress = &gsx.RemoteServiceProgress{Current: 5, Total: 100, Unit: "pax"}
	s.observeServices(crewServiceUpdate(1, false, service))

	// Progress and repeated delivery keep the current phase without replaying it
	service.ProgressText = "10 of 100 passengers"
	s.observeServices(crewServiceUpdate(1, false, service))
	s.observeServices(crewServiceUpdate(1, false, service))
	if got := serviceStatus(service); got != "Boarding performing · 10 of 100 passengers" {
		t.Fatalf("progress status = %q", got)
	}
	service.State, service.Progress, service.ProgressText = "completing", nil, ""
	s.observeServices(crewServiceUpdate(1, false, service))
	service.State = "completed"
	s.observeServices(crewServiceUpdate(1, false, service))
	want := []string{
		"[GSX]: Boarding requested", "[GSX]: Boarding waiting · Waiting for jetway",
		"[GSX]: Boarding performing · 5 / 100 pax", "[GSX]: Boarding completing", "[GSX]: Boarding completed",
	}
	if !slices.Equal(s.lines, want) || len(s.audioQueue) != 0 {
		t.Fatalf("lines = %q, queued cues = %d", s.lines, len(s.audioQueue))
	}
}

// A missing regional recording must take the silent playback path
func TestMissingServiceRecordingStaysSilent(t *testing.T) {
	s, _ := testCouatlState(t)
	s.cfg.Put("installed_packs", []string{})
	s.queueCue(s.cfg, "refueling", false, &s.live.Generation)
	ctx, cancel := context.WithCancel(s.ctx)
	s.ctx = ctx
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.playbackLoop()
	}()
	defer func() {
		cancel()
		<-done
	}()
	waitDesktopCouatl(t, s, "missing recording diagnostic", func() bool {
		return slices.Contains(s.lines, "[AUDIO]: No installed crew recording for refueling")
	})
}

func TestCrewReconnectRetiresGSXAudio(t *testing.T) {
	s := &state{ctx: t.Context(), cfg: config.Defaults(), speaking: make(chan struct{}, 1)}
	service := gsx.RemoteService{ID: "GPU", State: "available", Detail: gsx.RemoteServiceDetail{Connected: gsx.GPUDisconnected}}
	first := crewServiceUpdate(1, true, service)
	s.observeServices(first)
	service.State = "performing"
	service.Detail.Connected = gsx.GPUConnected
	s.observeServices(crewServiceUpdate(1, false, service))
	s.cue(s.cfg, "greeting", false)
	s.speaking <- struct{}{}
	readout := playback{readout: "old readout", readoutStandalone: true, gsxGeneration: &first.Snapshot.Generation}
	if !s.queueAudio(readout, false) {
		t.Fatal("current generation readout was rejected")
	}
	playing, stop := context.WithCancel(t.Context())
	defer stop()
	s.audioServiceCancel = stop

	retired := gsx.RemoteUpdate{Snapshot: gsx.RemoteSnapshot{Generation: 2, Restarting: true}, Baseline: true, ServicesChanged: true}
	s.observeServices(retired)
	if playing.Err() != context.Canceled || len(s.speaking) != 0 {
		t.Fatal("retirement left GSX playback or the standalone reader active")
	}
	if len(s.audioQueue) != 1 || s.audioQueue[0].cue != "greeting" {
		t.Fatal("retirement did not preserve only local playback")
	}
	if s.queueAudio(readout, false) {
		t.Fatal("retirement accepted a delayed readout")
	}

	// A connection can send its first actual service list after the initial snapshot
	s.observeServices(crewServiceUpdate(3, true))
	s.observeServices(crewServiceUpdate(3, true, service))
	s.observeServices(crewServiceUpdate(3, false, service))
	if len(s.lines) != 1 || len(s.audioQueue) != 1 || s.queueAudio(readout, false) {
		t.Fatal("new baseline replayed an observed phase or accepted a stale readout")
	}
	service.State = "completed"
	s.observeServices(crewServiceUpdate(3, false, service))
	if len(s.lines) != 2 || !strings.Contains(s.lines[1], "GPU completed") || len(s.audioQueue) != 1 {
		t.Fatal("subsequent completion in the new connection was suppressed")
	}
}

type crewRemote struct {
	couatlCommands
	snapshot gsx.RemoteSnapshot
}

// Let tests advance the live connection before the queued window update arrives
func (remote *crewRemote) Snapshot() gsx.RemoteSnapshot { return remote.snapshot }

func TestCrewRejectsRetiredSnapshotBeforeWindowCatchesUp(t *testing.T) {
	service := gsx.RemoteService{ID: "Boarding", State: "available"}
	first := crewServiceUpdate(1, true, service)
	remote := &crewRemote{snapshot: first.Snapshot}
	s := &state{ctx: t.Context(), remote: remote, cfg: config.Defaults()}
	s.observeServices(first)

	remote.snapshot = gsx.RemoteSnapshot{Generation: 2, Restarting: true}
	service.State = "requested"
	s.observeServices(crewServiceUpdate(1, false, service))
	if len(s.lines) != 0 || len(s.audioQueue) != 0 {
		t.Fatal("a window update from a retired generation produced feedback")
	}
	if s.queueAudio(playback{readout: "old readout", gsxGeneration: &first.Snapshot.Generation}, false) {
		t.Fatal("the retired readout was queued before the window saw retirement")
	}
}

// At EDDF the stairs reported arrival while the previous charge stayed paused
func TestStairsInPositionOverridesPausedTimer(t *testing.T) {
	stairs := gsx.RemoteService{ID: "OperateStairs", StatusText: "0:11:37 paused $26"}
	// The completed withdrawal can leave only the paused timer line
	if equipmentReport(stairs) != gsx.GPUDisconnected {
		t.Fatal("paused stairs timer counted as running")
	}
	stairs.Timer = gsx.GPUDisconnected
	stairs.Detail.Phase = "in position"
	// The current physical position outranks historical charges
	if equipmentReport(stairs) != gsx.GPUConnected {
		t.Fatal("stairs at the door were reported disconnected")
	}
}

func TestCrewEquipmentStateRemainsUnknown(t *testing.T) {
	s := &state{ctx: t.Context(), cfg: config.Defaults()}
	for _, id := range []string{"GPU", "OperateJetways", "OperateStairs"} {
		service := gsx.RemoteService{ID: id, State: "performing"}
		s.observeServices(crewServiceUpdate(1, true, service))
		service.State = "completed"
		s.observeServices(crewServiceUpdate(1, false, service))
		if got := serviceStatus(service); !strings.HasSuffix(got, "completed · equipment state unknown") {
			t.Fatalf("%s equipment status = %q", id, got)
		}
	}
	if len(s.audioQueue) != 0 {
		t.Fatalf("queued %d equipment cues", len(s.audioQueue))
	}
}

func TestCrewReportsGPUConnectionWithinOneServicePhase(t *testing.T) {
	s := &state{ctx: t.Context(), cfg: config.Defaults()}
	gpu := gsx.RemoteService{ID: "GPU", State: "available"}
	s.observeServices(crewServiceUpdate(1, true, gpu))
	gpu.State, gpu.Detail.Connected = "performing", gsx.GPUConnected
	s.observeServices(crewServiceUpdate(1, false, gpu))
	s.observeServices(crewServiceUpdate(1, false, gpu))

	// A pilot can dismiss the GPU without changing the reported service phase
	gpu.Detail.Connected = gsx.GPUDisconnected
	s.observeServices(crewServiceUpdate(1, false, gpu))
	gpu.Detail.Connected = gsx.GPUConnectionUnknown
	s.observeServices(crewServiceUpdate(1, false, gpu))
	gpu.Detail.Connected = gsx.GPUDisconnected
	s.observeServices(crewServiceUpdate(1, false, gpu))
	if len(s.audioQueue) != 2 || s.audioQueue[0].cue != gpuConnectCue || s.audioQueue[1].cue != gpuDisconnectCue {
		t.Fatalf("expected one cue per reported transition, got %+v", s.audioQueue)
	}
	if got := s.lines; !slices.Equal(got, []string{"[GSX]: GPU performing · connected", "[GSX]: GPU performing · disconnected"}) {
		t.Fatalf("GPU status log = %q", got)
	}

	// A reconnect can establish an already attached GPU without replaying its cue
	gpu.Detail.Connected = gsx.GPUConnected
	s.observeServices(crewServiceUpdate(2, true, gpu))
	s.observeServices(crewServiceUpdate(2, false, gpu))
	if len(s.audioQueue) != 0 || len(s.lines) != 2 {
		t.Fatal("reconnect replayed GPU feedback")
	}
	gpu.Detail.Connected = gsx.GPUDisconnected
	s.observeServices(crewServiceUpdate(2, false, gpu))
	if len(s.audioQueue) != 1 || s.audioQueue[0].cue != gpuDisconnectCue {
		t.Fatal("did not announce a real GPU transition after reconnecting")
	}
}

func TestCrewDoesNotAnnounceFirstReportForActiveGPU(t *testing.T) {
	s := &state{ctx: t.Context(), cfg: config.Defaults()}
	gpu := gsx.RemoteService{ID: "GPU", State: "performing"}
	s.observeServices(crewServiceUpdate(1, true, gpu))
	gpu.Detail.Connected = gsx.GPUConnected
	s.observeServices(crewServiceUpdate(1, false, gpu))
	if len(s.audioQueue) != 0 {
		t.Fatal("first report alone does not establish a transition for an already active GPU")
	}
	gpu.Detail.Connected = gsx.GPUDisconnected
	s.observeServices(crewServiceUpdate(1, false, gpu))
	if len(s.audioQueue) != 1 || s.audioQueue[0].cue != gpuDisconnectCue {
		t.Fatal("the first report should establish the next transition's starting state")
	}
}

func TestCrewLoudnessGain(t *testing.T) {
	for _, test := range []struct {
		amplitude uint16
		gain      float64
	}{{0, 1}, {600, 2.5}, {3000, 1}, {12000, 0.5}} {
		// Use one sample per case so the input RMS equals the fixture amplitude.
		pcm := binary.LittleEndian.AppendUint16(nil, test.amplitude)
		if gain := normalizationGain(pcm); gain != test.gain {
			t.Errorf("gain for %d = %f, want %f", test.amplitude, gain, test.gain)
		}
	}
}

func TestProtectedAudioSurvivesOverflowAndInterruption(t *testing.T) {
	s := &state{ctx: t.Context()}
	s.main = gui.NewTestWindow(t, gui.WindowCfg{})
	if !s.queueAudio(playback{readout: "readout fixture", ordered: true}, false) {
		t.Fatal("readout was rejected with space in the queue")
	}
	// Fill the remaining slots with ordinary cues that an interruption can drop.
	for range 15 {
		s.queueAudio(playback{cue: "normal"}, false)
	}
	// Readouts still respect capacity even though queued readouts survive interruptions.
	if s.queueAudio(playback{readout: "overflow", ordered: true}, false) {
		t.Fatal("readout exceeded queue capacity")
	}
	if !s.queueAudio(playback{cue: "gpu", ordered: true}, false) ||
		!s.queueAudio(playback{cue: "error 1"}, true) ||
		!s.queueAudio(playback{cue: "error 2"}, true) {
		t.Fatal("protected cue was rejected")
	}
	var cues []string
	for _, request := range s.audioQueue {
		cues = append(cues, request.cue)
	}
	if !slices.Equal(cues, []string{"error 1", "error 2", "", "gpu"}) || s.audioQueue[2].readout != "readout fixture" {
		t.Fatalf("wrong protected playback order: %v", cues)
	}
}
