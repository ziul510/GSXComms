// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-gui-org/go-gui/gui"
	"github.com/ziul510/GSXCommsGo/internal/config"
	"github.com/ziul510/GSXCommsGo/internal/gsx"
	"github.com/ziul510/GSXCommsGo/internal/models"
)

type fakeCouatl struct {
	mu      sync.Mutex
	current gsx.RemoteSnapshot
	changed chan struct{}
	calls   []any
	trigger func(string) error
	pick    func(int) error
}

func (f *fakeCouatl) Snapshot() gsx.RemoteSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current
}

func (f *fakeCouatl) Changes() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.changed
}

func (f *fakeCouatl) update(change func(*gsx.RemoteSnapshot)) gsx.RemoteSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(&f.current)
	close(f.changed)
	f.changed = make(chan struct{})
	return f.current
}

func (f *fakeCouatl) record(call any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeCouatl) recorded() []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeCouatl) Trigger(_ context.Context, gen uint64, id string) error {
	if live := f.Snapshot(); live.Generation != gen || !live.Services[id].CanTrigger {
		return gsx.ErrStaleState
	}
	f.record(id)
	if f.trigger != nil {
		return f.trigger(id)
	}
	f.advanceService(id)
	return nil
}

func (f *fakeCouatl) advanceService(id string) {
	f.update(func(live *gsx.RemoteSnapshot) {
		live.Services = maps.Clone(live.Services)
		service := live.Services[id]
		service.StateRaw, service.State, service.CanTrigger = 4, "requested", false
		live.Services[id] = service
		live.ServicesRevision++
	})
}

func (f *fakeCouatl) OpenMenu(_ context.Context, gen uint64) error {
	f.record("open")
	f.update(func(live *gsx.RemoteSnapshot) {
		live.Menu = testPage(live.Menu.Revision+1, "Ramp", "Boarding", "Catering")
	})
	return nil
}

func (f *fakeCouatl) CloseMenuAt(_ context.Context, gen, rev uint64) error {
	live := f.Snapshot()
	if live.Generation != gen || live.Menu.Revision != rev || live.Prompt != nil {
		return gsx.ErrStaleState
	}
	f.record("close")
	f.update(func(live *gsx.RemoteSnapshot) { live.Menu = gsx.RemoteMenu{Revision: rev + 1} })
	return nil
}

func (f *fakeCouatl) Pick(_ context.Context, gen, rev uint64, index int) error {
	live := f.Snapshot()
	if live.Generation != gen || live.Menu.Revision != rev || !live.Menu.Visible {
		return gsx.ErrStaleState
	}
	f.record(index)
	if f.pick != nil {
		return f.pick(index)
	}
	f.update(func(live *gsx.RemoteSnapshot) { live.Menu = gsx.RemoteMenu{Revision: rev + 1} })
	return nil
}

func (f *fakeCouatl) SubmitInput(_ context.Context, gen, token uint64, text string) error {
	live := f.Snapshot()
	if live.Generation != gen || live.Prompt == nil || live.Prompt.Token != token {
		return gsx.ErrStaleState
	}
	f.record(text)
	return nil
}

func (f *fakeCouatl) CancelInput(_ context.Context, gen, token uint64) error {
	return f.SubmitInput(context.Background(), gen, token, "cancel")
}

func testPage(revision uint64, title string, labels ...string) gsx.RemoteMenu {
	menu := gsx.RemoteMenu{Visible: true, Revision: revision, Title: title}
	for i, label := range labels {
		menu.Entries = append(menu.Entries, gsx.RemoteMenuEntry{Index: i, Text: label})
	}
	return menu
}

func testCouatlState(t *testing.T) (*state, *fakeCouatl) {
	t.Helper()
	fake := &fakeCouatl{changed: make(chan struct{}), current: gsx.RemoteSnapshot{
		Ready: true, Connected: true, Generation: 1,
		Capabilities: gsx.RemoteCapabilities{Services: true, Menu: true, Prompts: true},
		Services: map[string]gsx.RemoteService{
			"OperateJetways": {ID: "OperateJetways", DisplayName: "Operate Jetways", CanTrigger: true},
			"Pushback":       {ID: "Pushback", DisplayName: "Pushback", CanTrigger: true},
			"Boarding":       {ID: "Boarding", DisplayName: "Boarding", CanTrigger: true},
			"Refueling":      {ID: "Refueling", DisplayName: "Refueling", CanTrigger: true},
			"Catering":       {ID: "Catering", DisplayName: "Catering", CanTrigger: true},
		},
	}}
	s := &state{
		ctx: t.Context(), cfg: config.Defaults(), dir: t.TempDir(), remote: fake, speechReady: true,
		jobs: make(chan remoteJob, 8), answers: make(chan remoteJob, 8),
		speaking: make(chan struct{}, 1), audioWake: make(chan struct{}, 1),
	}
	s.cfg.Put("simulation_mode", true)
	s.cfg.Put("auto_select_operator", false)
	s.cfg.Put("mute_gsx_audio_during_crew_voice", false)
	s.main = gui.NewTestWindow(t, gui.WindowCfg{State: s, Width: 380, Height: 560})
	s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: fake.Snapshot(), Baseline: true, ServicesChanged: true})
	return s, fake
}

func runQueued(t *testing.T, s *state, queue <-chan remoteJob) {
	t.Helper()
	select {
	case job := <-queue:
		s.runJob(t.Context(), job)
	case <-time.After(time.Second):
		t.Fatal("command was not queued")
	}
	s.main.FrameFn()
}

func TestMenuUsesDisplayedRevisionAndDisabledFlags(t *testing.T) {
	s, f := testCouatlState(t)
	start := f.update(func(live *gsx.RemoteSnapshot) {
		live.Menu = testPage(1, "Ramp", "Refueling", "Boarding")
		live.Menu.Entries[1].Disabled = true
	})
	s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: start})
	s.toggleMenu()
	runQueued(t, s, s.answers)
	s.selectMenuRow(start, 1)
	runQueued(t, s, s.answers)
	next := f.update(func(live *gsx.RemoteSnapshot) {
		live.Menu = testPage(2, "Ramp", "Boarding", "Refueling")
	})
	s.selectMenuRow(start, 0)
	runQueued(t, s, s.answers)
	if got := f.recorded(); len(got) != 0 {
		t.Fatalf("stale, disabled, or unnecessary open commands: %v", got)
	}
	s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: next})
	s.toggleMenu()
	runQueued(t, s, s.answers)
	if got := f.recorded(); len(got) != 0 {
		t.Fatalf("closing the overlay changed an externally opened menu: %v", got)
	}
}

func TestPromptRendersDefaultAndRejectsStaleOrRepeatedAnswer(t *testing.T) {
	s, f := testCouatlState(t)
	page := f.update(func(live *gsx.RemoteSnapshot) {
		live.Menu = testPage(1, "Ramp", "Boarding")
		live.Prompt = &gsx.RemotePrompt{Token: 11, Title: "Gate", Description: "Enter a gate identifier", Default: "A12", MaxLength: 3}
	})
	s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: page})
	layout := s.main.TestRender(mainView)
	for _, id := range []string{"gsx-prompt-11", "gsx-prompt-cancel", "gsx-option-0"} {
		if _, ok := layout.FindByID("gsx-overlay:" + id); !ok {
			t.Errorf("the menu and prompt must coexist, missing %s", id)
		}
	}
	if s.promptText != "A12" {
		t.Errorf("default = %q", s.promptText)
	}
	s.promptText = "ABCD"
	s.answerPrompt(page, false)
	if len(s.answers) != 0 {
		t.Fatal("over-limit answer was queued")
	}
	s.promptText = "B34"
	s.answerPrompt(page, false)
	runQueued(t, s, s.answers)
	s.answerPrompt(page, true)
	if got := f.recorded(); !reflect.DeepEqual(got, []any{"B34"}) || len(s.answers) != 0 {
		t.Fatalf("prompt answer calls: %v, queued: %d", got, len(s.answers))
	}
	next := f.update(func(live *gsx.RemoteSnapshot) { live.Prompt = nil })
	s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: next})
	if s.promptText != "" || s.promptSent != 0 {
		t.Fatalf("remote answer left prompt state: %q / %d", s.promptText, s.promptSent)
	}
}

func TestPresetWaitsForAnswerAndDeduplicatesLiveServiceID(t *testing.T) {
	s, f := testCouatlState(t)
	s.cfg.Put("presets", []config.Preset{{Name: "Ramp", Codeword: "prepare ramp", Enabled: true,
		Services: []string{"JETWAY", "Custom: Operate Jetways", "PUSHBACK"}}})
	initial := f.update(func(live *gsx.RemoteSnapshot) { live.Menu = testPage(1, "Ramp", "Boarding") })
	s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: initial})
	prompt := make(chan gsx.RemoteSnapshot, 1)
	f.trigger = func(id string) error {
		f.advanceService(id)
		if id == "OperateJetways" {
			prompt <- f.update(func(live *gsx.RemoteSnapshot) {
				live.Menu = testPage(2, "Ramp", "Company One", "Company Two")
			})
		}
		return nil
	}
	s.submit("prepare ramp")
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runJob(s.ctx, <-s.jobs)
	}()
	select {
	case page := <-prompt:
		s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: page})
		deadline := time.Now().Add(2 * time.Second)
		for !s.presetWaiting.Load() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if !s.presetWaiting.Load() || !reflect.DeepEqual(f.recorded(), []any{"OperateJetways"}) {
			t.Fatalf("preset advanced before the manual follow-up: %v", f.recorded())
		}
		s.selectMenuRow(page, 1)
	case <-time.After(2 * time.Second):
		t.Fatal("preset never reached the first service")
	}
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("preset did not resume after the manual answer")
	}
	if got := f.recorded(); !reflect.DeepEqual(got, []any{"OperateJetways", 1, "Pushback"}) {
		t.Fatalf("preset commands: %v", got)
	}
}

func TestPresetStopsOnUnknownResult(t *testing.T) {
	s, f := testCouatlState(t)
	s.cfg.Put("presets", []config.Preset{{Name: "Ramp", Codeword: "prepare ramp", Enabled: true, Services: []string{"JETWAY", "PUSHBACK"}}})
	f.trigger = func(string) error { return gsx.ErrOutcomeUnknown }
	s.submit("prepare ramp")
	runQueued(t, s, s.jobs)
	if got := f.recorded(); !reflect.DeepEqual(got, []any{"OperateJetways"}) {
		t.Fatalf("preset continued after an unresolved result: %v", got)
	}
}

func TestOperatorSelectionIsSilentAndLeavesFuelQuestion(t *testing.T) {
	s, f := testCouatlState(t)
	s.cfg.Put("auto_select_operator", true)
	f.trigger = func(id string) error {
		f.advanceService(id)
		f.update(func(live *gsx.RemoteSnapshot) {
			live.Menu = testPage(1, "Choose your operator", "Company", "GSX Choice – Supplier")
		})
		return nil
	}
	f.pick = func(int) error {
		f.update(func(live *gsx.RemoteSnapshot) {
			live.Menu = testPage(2, "Select refueling level", "GSX Choice", "50%", "100%")
		})
		return nil
	}
	s.submit("request refueling")
	runQueued(t, s, s.jobs)
	if got := f.recorded(); !reflect.DeepEqual(got, []any{"Refueling", 1}) || len(s.audioQueue) != 0 || !f.Snapshot().Menu.IsFuelQuantity() {
		t.Fatalf("calls=%v, audio=%v, page=%+v", got, s.audioQueue, f.Snapshot().Menu)
	}
}

func TestOperatorChoiceIsNotRepeatedForAnIdenticalMenuPatch(t *testing.T) {
	s, f := testCouatlState(t)
	s.cfg.Put("auto_select_operator", true)
	operator := testPage(1, "Choose your operator", "Company", "GSX Choice")
	f.trigger = func(id string) error {
		f.advanceService(id)
		f.update(func(live *gsx.RemoteSnapshot) { live.Menu = operator })
		return nil
	}
	firstPick := make(chan struct{}, 1)
	f.pick = func(int) error {
		f.update(func(live *gsx.RemoteSnapshot) { live.Menu.Revision++ })
		select {
		case firstPick <- struct{}{}:
		default:
		}
		return nil
	}
	s.submit("request catering")
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runJob(s.ctx, <-s.jobs)
	}()
	select {
	case <-firstPick:
	case <-time.After(time.Second):
		t.Fatal("automatic operator selection did not run")
	}
	select {
	case <-firstPick:
		t.Error("the identical page caused a second automatic pick")
	case <-time.After(100 * time.Millisecond):
	}
	f.update(func(live *gsx.RemoteSnapshot) { live.Menu = gsx.RemoteMenu{Revision: 3} })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("command did not finish after the operator prompt closed")
	}
}

func TestLocalSpeechKeepsOriginalPresetCodeword(t *testing.T) {
	s, f := testCouatlState(t)
	s.cfg.Put("presets", []config.Preset{
		{Name: "Fuel", Codeword: "ground power", Enabled: true, Services: []string{"REFUELING"}},
		{Name: "Ramp", Codeword: "ground powder", Enabled: true, Services: []string{"JETWAY"}},
	})
	s.submitCommand("ground powder", true)
	runQueued(t, s, s.jobs)
	if got := f.recorded(); !reflect.DeepEqual(got, []any{"OperateJetways"}) {
		t.Fatalf("local speech matched the wrong preset: %v", got)
	}
}

func TestCustomPresetUsesAdditionalServicesWithoutReopening(t *testing.T) {
	s, f := testCouatlState(t)
	s.cfg.Put("presets", []config.Preset{{Name: "Cabin", Codeword: "cabin check", Enabled: true, Services: []string{"Custom: Inspect cabin"}}})
	page := f.update(func(live *gsx.RemoteSnapshot) { live.Menu = testPage(1, "Ramp", "Additional Services") })
	s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: page})
	f.pick = func(int) error {
		f.update(func(live *gsx.RemoteSnapshot) {
			if live.Menu.Revision == 1 {
				live.Menu = testPage(2, "Additional Services", "Inspect cabin")
			} else {
				live.Menu = gsx.RemoteMenu{Revision: 3}
			}
		})
		return nil
	}
	s.submit("cabin check")
	runQueued(t, s, s.jobs)
	if got := f.recorded(); !reflect.DeepEqual(got, []any{0, 0}) {
		t.Fatalf("custom preset navigated the wrong menu: %v", got)
	}
}

func TestTypedNumberUsesOriginalSlots(t *testing.T) {
	for _, tc := range []struct {
		input   string
		overlay bool
		broader bool
		want    int
	}{
		{"won", true, false, 0},
		{"option one", true, false, 0},
		{"option 2", false, true, 1},
	} {
		t.Run(tc.input, func(t *testing.T) {
			s, f := testCouatlState(t)
			if err := os.WriteFile(filepath.Join(s.dir, "words.json"), []byte(`{"CUSTOM":{"keywords":["one"],"bias_variants":["won"]}}`), 0600); err != nil {
				t.Fatal(err)
			}
			page := f.update(func(live *gsx.RemoteSnapshot) {
				live.Menu = testPage(1, "Ramp", "Gate 2", "Additional Services")
			})
			s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: page})
			s.overlay = tc.overlay
			s.cfg.Put("enable_menu_matching", tc.broader)
			s.submit(tc.input)
			runQueued(t, s, s.jobs)
			if got := f.recorded(); !reflect.DeepEqual(got, []any{tc.want}) {
				t.Fatalf("number picked %v, want %d", got, tc.want)
			}
		})
	}
}

func TestTypedReadoutPrecedesTransmissionGates(t *testing.T) {
	s, _ := testCouatlState(t)
	s.speechReady = false
	s.groundSpeed.Store(&speedReading{80, time.Now()})
	s.cfg.Put("simulation_mode", false)
	s.cfg.Put(config.MenuReadoutSetting, true)
	s.cfg.Put("gsx_menu_reader_keyword", "read menu")
	s.submit("read menu")
	runQueued(t, s, s.jobs)
	log := strings.Join(s.lines, "\n")
	if !strings.Contains(log, "Kokoro menu-reader model is unavailable") || strings.Contains(log, "Taxi speed") {
		t.Fatalf("readout did not reach Kokoro: %s", log)
	}
}

func TestPresetKeepsReadoutBetweenServiceUpdates(t *testing.T) {
	s, f := testCouatlState(t)
	s.cfg.Put(config.MenuReadoutSetting, true)
	s.cfg.Put("presets", []config.Preset{{Name: "Ramp", Codeword: "prepare ramp", Enabled: true,
		Services: []string{"REFUELING", config.ReadMenuAction, "CATERING"}}})
	model, _ := models.Lookup("kokoro")
	base := model.Directory(s.dir)
	for _, entry := range model.Files {
		path := filepath.Join(base, entry.Path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, entry.Bytes); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, ".verified"), []byte(model.Revision), 0600); err != nil {
		t.Fatal(err)
	}
	page := f.update(func(live *gsx.RemoteSnapshot) { live.Menu = testPage(1, "Ramp", "Refuel", "Catering") })
	s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: page})
	f.trigger = func(id string) error {
		f.advanceService(id)
		update := gsx.RemoteUpdate{Snapshot: f.Snapshot(), ServicesChanged: true}
		s.async(func() { s.applyRemoteUpdate(update) })
		return nil
	}
	s.submit("prepare ramp")
	runQueued(t, s, s.jobs)
	if got := f.recorded(); !reflect.DeepEqual(got, []any{"Refueling", "Catering"}) {
		t.Fatalf("preset service calls: %v", got)
	}
	queue := s.audioQueue
	if len(queue) != 3 || queue[1].readout != "One: Refuel. Two: Catering." || queue[1].gsxGeneration == nil || *queue[1].gsxGeneration != 1 {
		t.Fatalf("preset audio order: %+v", queue)
	}
}

type telemetrySim struct{ offline atomic.Bool }

func (f *telemetrySim) GroundSpeed(ctx context.Context) (float64, error) {
	if f.offline.Load() {
		return 0, gsx.ErrSimDisconnected
	}
	return 1, ctx.Err()
}
func (f *telemetrySim) Altitude(ctx context.Context) (float64, error) { return 17, ctx.Err() }
func (f *telemetrySim) Location(ctx context.Context) (float64, float64, error) {
	return 0, 0, ctx.Err()
}
func (f *telemetrySim) Close() error { return nil }

func TestTelemetryRunsAndDisconnectsIndependentlyOfCommands(t *testing.T) {
	s, f := testCouatlState(t)
	s.connected = true
	s.telemetryOnline.Store(true)
	ctx, cancel := context.WithCancel(s.ctx)
	t.Cleanup(cancel)
	tr := &telemetrySim{}
	pollDone, jobDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(pollDone)
		s.pollSimulator(ctx, tr)
	}()
	go func() {
		defer close(jobDone)
		s.runJob(ctx, remoteJob{generation: f.Snapshot().Generation, run: func(ctx context.Context) { <-ctx.Done() }})
	}()
	defer func() {
		cancel()
		<-pollDone
		<-jobDone
	}()
	deadline := time.Now().Add(3 * time.Second)
	var first *speedReading
	for time.Now().Before(deadline) {
		if reading := s.groundSpeed.Load(); reading != nil {
			if first != nil && first != reading {
				tr.offline.Store(true)
				break
			}
			first = reading
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !tr.offline.Load() {
		t.Fatal("command lane blocked fresh telemetry")
	}
	for time.Now().Before(deadline) {
		s.main.FrameFn()
		if !s.connected {
			if !s.live.Ready || s.groundSpeed.Load() != nil {
				t.Fatal("SimConnect disconnect affected Couatl or left stale telemetry")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("command lane blocked telemetry disconnect")
}
