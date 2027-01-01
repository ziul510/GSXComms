// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
	open    func()
	answer  func(string)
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
	if f.open != nil {
		f.open()
		return nil
	}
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
	if f.answer != nil {
		f.answer(text)
	}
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
	if got := f.recorded(); !reflect.DeepEqual(got, []any{"Refueling", 1}) ||
		len(s.audioQueue) != 1 || s.audioQueue[0].cue != "refueling" || !f.Snapshot().Menu.IsFuelQuantity() {
		t.Fatalf("calls=%v, audio=%v, page=%+v", got, s.audioQueue, f.Snapshot().Menu)
	}
}

func TestAlreadyOpenOperatorIsSelectedBeforeService(t *testing.T) {
	s, f := testCouatlState(t)
	s.cfg.Put("auto_select_operator", true)
	f.update(func(live *gsx.RemoteSnapshot) {
		live.Menu = testPage(1, "Choose your operator", "Company", "GSX Choice")
	})
	s.submit("request refueling")
	runQueued(t, s, s.jobs)
	if got := f.recorded(); !slices.Equal(got, []any{1}) {
		t.Fatalf("operator calls = %v, want one pick and no service", got)
	}
}

func TestAutomaticOperatorPickRechecksGateAndKeepsRejectedPageEligible(t *testing.T) {
	for _, tc := range []struct {
		name  string
		speed float64
		want  []any
	}{
		{"too fast", 80, []any{"Refueling"}},
		{"definitive rejection", 10, []any{"Refueling", 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := testCouatlState(t)
			s.cfg.Put("auto_select_operator", true)
			s.cfg.Put("simulation_mode", false)
			s.telemetryOnline.Store(true)
			s.groundSpeed.Store(&speedReading{10, time.Now()})
			f.trigger = func(id string) error {
				f.advanceService(id)
				s.groundSpeed.Store(&speedReading{tc.speed, time.Now()})
				f.update(func(live *gsx.RemoteSnapshot) {
					live.Menu = testPage(1, "Choose your operator", "Company", "GSX Choice")
				})
				return nil
			}
			f.pick = func(int) error { return gsx.ErrStaleState }
			s.submit("request refueling")
			runQueued(t, s, s.jobs)
			if got := f.recorded(); !slices.Equal(got, tc.want) || s.sameOperatorAttempt(f.Snapshot()) {
				t.Fatalf("operator calls = %v, want %v without recording an attempt", got, tc.want)
			}
		})
	}
}

func TestPresetCanTriggerServiceThatReleasesWaitingStep(t *testing.T) {
	s, f := testCouatlState(t)
	s.cfg.Put("presets", []config.Preset{{Name: "Ramp", Codeword: "prepare ramp", Enabled: true, Services: []string{"BOARDING", "JETWAY"}}})
	f.trigger = func(id string) error {
		f.advanceService(id)
		if id == "Boarding" {
			f.update(func(live *gsx.RemoteSnapshot) {
				live.Services = maps.Clone(live.Services)
				service := live.Services[id]
				service.Waiting, service.StatusText = true, "Waiting for jetway"
				live.Services[id] = service
				live.ServicesRevision++
			})
		}
		return nil
	}
	s.submit("prepare ramp")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	s.runJob(ctx, <-s.jobs)
	if got := f.recorded(); !slices.Equal(got, []any{"Boarding", "OperateJetways"}) {
		t.Fatalf("preset calls = %v", got)
	}
}

func TestPresetAnswersTextWhileOperatorRowsStillVisible(t *testing.T) {
	s, f := testCouatlState(t)
	s.cfg.Put("auto_select_operator", true)
	s.cfg.Put("presets", []config.Preset{{Name: "Ramp", Codeword: "prepare ramp", Enabled: true, Services: []string{"REFUELING", "CATERING"}}})
	f.trigger = func(id string) error {
		f.advanceService(id)
		if id == "Refueling" {
			f.update(func(live *gsx.RemoteSnapshot) {
				live.Menu = testPage(1, "Choose your operator", "Company", "GSX Choice")
			})
		}
		return nil
	}
	shown := make(chan gsx.RemoteSnapshot, 1)
	f.pick = func(int) error {
		shown <- f.update(func(live *gsx.RemoteSnapshot) {
			live.Prompt = &gsx.RemotePrompt{Token: 1, Title: "Stand", Default: "A12"}
		})
		return nil
	}
	f.answer = func(string) {
		f.update(func(live *gsx.RemoteSnapshot) {
			live.Prompt, live.Menu = nil, gsx.RemoteMenu{Revision: 2}
		})
	}
	s.submit("prepare ramp")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runJob(ctx, <-s.jobs)
	}()
	select {
	case page := <-shown:
		s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: page})
		s.answerPrompt(page, false)
	case <-ctx.Done():
		t.Fatal("automatic operator pick did not reach the text prompt")
	}
	<-done
	if got := f.recorded(); !slices.Equal(got, []any{"Refueling", 1, "A12", "Catering"}) {
		t.Fatalf("preset calls = %v", got)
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

// A hidden overlay still binds queued slot numbers to visible Couatl rows
func TestHiddenOverlayNumberKeepsSubmittedPage(t *testing.T) {
	for _, tc := range []struct{ name, title, vocabulary string }{
		{name: "ramp", title: "Ramp"},
		{name: "fuel", title: "Select refueling level"},
		{name: "raw fuel number", title: "Select refueling level", vocabulary: `{"BOARDING":{"keywords":"boarding","bias_variants":"option 2"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := testCouatlState(t)
			// Fuel matching falls back to raw input after a vocabulary rewrite
			if tc.vocabulary != "" {
				if err := os.WriteFile(filepath.Join(s.dir, "words.json"), []byte(tc.vocabulary), 0600); err != nil {
					t.Fatal(err)
				}
			}
			f.update(func(live *gsx.RemoteSnapshot) {
				live.Menu = testPage(1, tc.title, "50%", "100%")
			})
			s.submit("option 2")
			f.update(func(live *gsx.RemoteSnapshot) {
				live.Menu = testPage(2, tc.title, "100%", "50%")
			})
			runQueued(t, s, s.jobs)
			if got := f.recorded(); len(got) != 0 || !strings.Contains(strings.Join(s.lines, "\n"), gsx.ErrStaleState.Error()) {
				t.Fatalf("replacement page was not rejected: calls=%v, log=%v", got, s.lines)
			}
		})
	}
	t.Run("no visible page", func(t *testing.T) {
		s, f := testCouatlState(t)
		s.submit("option 2")
		runQueued(t, s, s.jobs)
		if got := f.recorded(); !slices.Equal(got, []any{"open", 1}) {
			t.Fatalf("number did not open and select a menu: %v", got)
		}
	})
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

func TestMenuRoutingKeepsExistingCommandPrecedence(t *testing.T) {
	t.Run("whole words", func(t *testing.T) {
		s, f := testCouatlState(t)
		f.update(func(live *gsx.RemoteSnapshot) {
			live.Menu = testPage(1, "Ramp", "Prepare for pushback", "Confirm good engine start")
		})
		s.submit("back")
		runQueued(t, s, s.jobs)
		if got := f.recorded(); len(got) != 0 {
			t.Fatalf("subword produced a selection: %v", got)
		}
	})
	t.Run("bare slot before preset", func(t *testing.T) {
		s, f := testCouatlState(t)
		s.cfg.Put("presets", []config.Preset{{Name: "Gate", Codeword: "one", Enabled: true, Services: []string{"JETWAY"}}})
		page := f.update(func(live *gsx.RemoteSnapshot) {
			live.Menu = testPage(1, "Ramp", "Boarding", "Catering")
		})
		s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: page})
		s.overlay = true
		s.submit("one")
		runQueued(t, s, s.jobs)
		if got := f.recorded(); !slices.Equal(got, []any{0}) {
			t.Fatalf("bare slot calls = %v, want [0]", got)
		}
	})
	t.Run("custom vocabulary", func(t *testing.T) {
		s, f := testCouatlState(t)
		path := filepath.Join(s.dir, "words.json")
		if err := os.WriteFile(path, []byte("{\"CHOCKS\":{\"keywords\":[\"wheel blocks\"]}}"), 0600); err != nil {
			t.Fatal(err)
		}
		f.update(func(live *gsx.RemoteSnapshot) {
			live.Menu = testPage(1, "Ramp", "Remove wheel blocks", "Boarding")
		})
		s.submit("wheel blocks")
		runQueued(t, s, s.jobs)
		if got := f.recorded(); !slices.Equal(got, []any{0}) {
			t.Fatalf("custom vocabulary calls = %v, want [0]", got)
		}
	})
}

func TestUnmatchedSubmenuNavigationRestoresOriginalPage(t *testing.T) {
	s, f := testCouatlState(t)
	f.update(func(live *gsx.RemoteSnapshot) {
		live.Menu = testPage(1, "Ramp", "Boarding", "Additional Services")
	})
	f.pick = func(index int) error {
		f.update(func(live *gsx.RemoteSnapshot) {
			if live.Menu.Title == "Ramp" {
				live.Menu = testPage(2, "Additional Services", "Potable Water", "Back")
			} else {
				live.Menu = testPage(3, "Ramp", "Boarding", "Additional Services")
			}
		})
		return nil
	}
	s.submit("nonexistent service")
	runQueued(t, s, s.jobs)
	if got := f.recorded(); !slices.Equal(got, []any{1, 1}) || f.Snapshot().Menu.Title != "Ramp" {
		t.Fatalf("submenu calls = %v, final menu = %q, log = %v", got, f.Snapshot().Menu.Title, s.lines)
	}
}

func TestHideWhileMenuRowsArePending(t *testing.T) {
	s, f := testCouatlState(t)
	visible := make(chan gsx.RemoteSnapshot, 1)
	f.open = func() {
		visible <- f.update(func(live *gsx.RemoteSnapshot) {
			live.Menu = gsx.RemoteMenu{Visible: true, Revision: 1}
		})
	}
	s.toggleMenu()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 2 {
			select {
			case job := <-s.answers:
				s.runJob(ctx, job)
			case <-ctx.Done():
				return
			}
		}
	}()
	select {
	case page := <-visible:
		s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: page})
		s.toggleMenu()
		f.update(func(live *gsx.RemoteSnapshot) {
			live.Menu = testPage(2, "Ramp", "Boarding")
		})
	case <-ctx.Done():
		t.Fatal("menu visibility never arrived")
	}
	<-done
	if got := f.recorded(); !slices.Equal(got, []any{"open", "close"}) || f.Snapshot().Menu.Visible {
		t.Fatalf("overlay calls = %v, wanted the opened page closed", got)
	}
}

// Exercise watchdog readiness and stale targets on both dispatch paths
func TestCouatlSelectionsWaitForMute(t *testing.T) {
	for _, tc := range []struct {
		name  string
		menu  bool
		stale bool
	}{
		{name: "service"},
		{name: "menu", menu: true},
		{name: "stale service", stale: true},
		{name: "stale menu", menu: true, stale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, f := testCouatlState(t)
				s.cfg.Put("mute_gsx_audio_during_crew_voice", true)
				s.publishTransmissionPolicy()
				ready := make(chan struct{})
				s.crewMute.window = &muteWindow{ready: ready, cancel: func() {}}
				done := make(chan error, 1)
				page := f.update(func(live *gsx.RemoteSnapshot) {
					live.Menu = testPage(1, "Ramp", "Refueling")
				})
				go func() {
					if tc.menu {
						done <- s.pick(t.Context(), page, 0, s.cfg, s.transmissionGate)
					} else {
						done <- s.runService(t.Context(), page.Generation, s.cfg, "refueling", nil)
					}
				}()
				// A cold scan can outlast the playback wait budget
				time.Sleep(200 * time.Millisecond)
				synctest.Wait()
				if len(f.recorded()) != 0 || s.crewMute.active != 1 {
					t.Error("command did not wait for the held mute watchdog")
				}
				if tc.stale {
					f.update(func(live *gsx.RemoteSnapshot) {
						live.Menu.Revision++
						live.Services["Refueling"] = gsx.RemoteService{ID: "Refueling"}
					})
				}
				close(ready)
				err := <-done
				if tc.stale {
					want := gsx.ErrServiceUnavailable
					if tc.menu {
						want = gsx.ErrStaleState
					}
					if !errors.Is(err, want) || len(f.recorded()) != 0 {
						t.Fatalf("stale selection dispatched: calls=%v, err=%v", f.recorded(), err)
					}
				} else if err != nil || len(f.recorded()) != 1 || s.crewMute.until.IsZero() {
					t.Fatalf("selection did not dispatch with mute grace: calls=%v, err=%v", f.recorded(), err)
				}
				s.crewMute.Lock()
				s.crewMute.stop()
				s.crewMute.Unlock()
			})
		})
	}
}

// Gate failures only close a current, non-manual page opened by the command
func TestTemporaryMenuClosesOnTransmissionGate(t *testing.T) {
	for _, tc := range []struct {
		name, input, title string
		duringMute         bool
		external, unknown  bool
		change             func(*gsx.RemoteSnapshot)
		want               []any
	}{
		{name: "number before mute", input: "option 1", want: []any{"open", "close"}},
		{name: "label before mute", input: "inspect cabin", want: []any{"open", "close"}},
		{name: "number during mute", input: "option 1", duringMute: true, want: []any{"open", "close"}},
		{name: "label during mute", input: "inspect cabin", duringMute: true, want: []any{"open", "close"}},
		{name: "external page", input: "option 1", duringMute: true, external: true},
		{name: "manual page", input: "option 1", title: "Select refueling level", want: []any{"open"}},
		{name: "replaced page", input: "option 1", duringMute: true, want: []any{"open"}, change: func(live *gsx.RemoteSnapshot) {
			live.Menu = testPage(2, "Follow-up", "Continue")
		}},
		{name: "new prompt", input: "inspect cabin", duringMute: true, want: []any{"open"}, change: func(live *gsx.RemoteSnapshot) {
			live.Prompt = &gsx.RemotePrompt{Token: 1, Title: "Stand"}
		}},
		{name: "unknown result", input: "inspect cabin", unknown: true, want: []any{"open", 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, f := testCouatlState(t)
				s.cfg.Put("simulation_mode", false)
				s.telemetryOnline.Store(true)
				s.groundSpeed.Store(&speedReading{10, time.Now()})
				page := testPage(1, "Ramp", "Inspect cabin")
				// Fuel quantities belong to the pilot even on a newly opened page
				if tc.title != "" {
					page = testPage(1, tc.title, "50%")
				}
				f.open = func() {
					f.update(func(live *gsx.RemoteSnapshot) { live.Menu = page })
					// Set the gate after opening so the command can acquire the page
					if !tc.duringMute && !tc.unknown {
						s.groundSpeed.Store(&speedReading{80, time.Now()})
					}
				}
				// Model an already visible page without giving the app ownership
				if tc.external {
					f.update(func(live *gsx.RemoteSnapshot) { live.Menu = page })
				}
				// A fast aircraft after an uncertain dispatch cannot justify a close
				if tc.unknown {
					f.pick = func(int) error {
						s.groundSpeed.Store(&speedReading{80, time.Now()})
						return gsx.ErrOutcomeUnknown
					}
				}
				// Hold a fake watchdog open to change flight state during the wait
				if tc.duringMute {
					ready := make(chan struct{})
					s.cfg.Put("mute_gsx_audio_during_crew_voice", true)
					s.crewMute.window = &muteWindow{ready: ready, cancel: func() {}}
					s.submit(tc.input)
					done := make(chan struct{})
					go func() {
						defer close(done)
						s.runJob(t.Context(), <-s.jobs)
					}()
					synctest.Wait()
					if s.crewMute.active != 1 {
						t.Error("selection never waited for mute")
					}
					s.groundSpeed.Store(&speedReading{80, time.Now()})
					// Replace the page or show a prompt while the pick is waiting
					if tc.change != nil {
						f.update(tc.change)
					}
					close(ready)
					<-done
					s.crewMute.Lock()
					s.crewMute.stop()
					s.crewMute.Unlock()
					s.main.FrameFn()
				} else {
					s.submit(tc.input)
					runQueued(t, s, s.jobs)
				}
				if got := f.recorded(); !slices.Equal(got, tc.want) {
					t.Fatalf("calls=%v, want %v, log=%v", got, tc.want, s.lines)
				}
			})
		})
	}
}

// An accepted service row can have a recording even without a live service ID
func TestMenuOnlyServiceSpeaksOnAcceptance(t *testing.T) {
	s, f := testCouatlState(t)
	page := f.update(func(live *gsx.RemoteSnapshot) {
		live.Menu = testPage(1, "Additional Services", "Request Lavatory Service")
	})
	// Clicking a menu row still works when speech recognition is unavailable
	s.speechReady = false
	s.selectMenuRow(page, 0)
	runQueued(t, s, s.answers)
	if len(s.audioQueue) != 1 || s.audioQueue[0].cue != "lavatory" {
		t.Fatalf("expected one spoken lavatory reply, got %+v", s.audioQueue)
	}
}

// Accepted actions advance estimates across reconnect until crew refresh
func TestEquipmentToggleEstimateAcrossCrewRefreshAndReconnect(t *testing.T) {
	for _, tc := range []struct{ id, cue string }{
		{"GPU", "gpu"}, {"OperateJetways", "jetway"}, {"OperateStairs", "stairs"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			s, f := testCouatlState(t)
			s.publishTransmissionPolicy()
			f.update(func(live *gsx.RemoteSnapshot) {
				live.Services[tc.id] = gsx.RemoteService{ID: tc.id, CanTrigger: true, State: "available"}
			})
			request := func(want string) {
				t.Helper()
				if err := s.runService(t.Context(), f.Snapshot().Generation, s.cfg, tc.id, nil); err != nil {
					t.Fatal(err)
				}
				s.main.FrameFn()
				if len(s.audioQueue) != 1 || s.audioQueue[0].cue != tc.cue+want {
					t.Fatalf("wanted one %s%s cue, got %+v", tc.cue, want, s.audioQueue)
				}
				s.audioQueue = nil
			}
			f.trigger = func(string) error { return gsx.ErrOutcomeUnknown }
			if err := s.runService(t.Context(), 1, s.cfg, tc.id, nil); !errors.Is(err, gsx.ErrOutcomeUnknown) {
				t.Fatal(err)
			}
			s.main.FrameFn()
			if len(s.audioQueue) != 0 {
				t.Fatal("unknown result queued a cue")
			}
			f.trigger = func(string) error { return nil }
			request("-connect")
			next := f.update(func(live *gsx.RemoteSnapshot) { live.Generation++ })
			s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: next, Baseline: true, ServicesChanged: true})
			if len(s.audioQueue) != 0 {
				t.Fatal("reconnect replayed a cue")
			}
			request("-disconnect")
			request("-connect")
			s.randomizeVoice()
			request("-connect")
		})
	}
}

// A connected baseline must override the initial crew estimate in either wire order
func TestEquipmentRepliesFollowReports(t *testing.T) {
	// Exercise every physical flag and the optional multiline status fallback
	for _, tc := range []struct {
		id, cue string
		detail  string
		status  string
	}{
		{"GPU", "gpu", `{"connected":true,"phase":{}}`, "Disconnected"},
		{"OperateJetways", "jetway", `{"docked":true}`, ""},
		{"OperateStairs", "stairs", `{"deployed":true}`, ""},
		{"OperateStairs", "stairs", `{}`, "0:02:38 running $21"},
		{"OperateJetways", "jetway", `{}`, "0:00:03 running $100"},
		{"OperateStairs", "stairs", `{"phase":"deployed","connected":"false"}`, ""},
		{"OperateJetways", "jetway", `{}`, "Jetway docked\n0:04:31 running $214"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			s, f := testCouatlState(t)
			s.publishTransmissionPolicy()
			// Model a full services replacement without changing the service phase
			report := func(detail gsx.RemoteServiceDetail, status string, baseline bool) {
				next := f.update(func(live *gsx.RemoteSnapshot) {
					live.ServicesRevision++
					live.Services = map[string]gsx.RemoteService{tc.id: {
						ID: tc.id, State: "performing", CanTrigger: true, Detail: detail, StatusText: status,
					}}
				})
				s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: next, ServicesChanged: true, Baseline: baseline})
			}
			// Check each accepted command before any later confirmation
			request := func(direction string) {
				t.Helper()
				// Only accepted requests should speak
				if err := s.runService(t.Context(), 1, s.cfg, tc.id, nil); err != nil {
					t.Fatal(err)
				}
				s.main.FrameFn()
				// Catch duplicate replies even when the patch beats the command result
				if len(s.audioQueue) != 1 || s.audioQueue[0].cue != tc.cue+direction {
					t.Fatalf("wanted one %s%s reply, got %+v", tc.cue, direction, s.audioQueue)
				}
				s.audioQueue = nil
			}
			var detail gsx.RemoteServiceDetail
			// Exercise optional wire fields through Couatl's tolerant decoder
			if err := json.Unmarshal([]byte(tc.detail), &detail); err != nil {
				t.Fatal(err)
			}
			report(detail, tc.status, true)
			f.trigger = func(string) error { return nil }
			request("-disconnect")
			report(gsx.RemoteServiceDetail{Connected: gsx.GPUDisconnected}, "", false)
			// Simulate a native reconnect before a second request
			report(gsx.RemoteServiceDetail{Connected: gsx.GPUConnected}, "", false)
			// The confirmation is silent, only the external action speaks
			if len(s.audioQueue) != 1 || s.audioQueue[0].cue != tc.cue+"-connect" {
				t.Fatalf("unexpected confirmation or missing native action: %+v", s.audioQueue)
			}
			s.audioQueue = nil
			// Couatl can deliver the transition before the result
			f.trigger = func(string) error {
				report(gsx.RemoteServiceDetail{Connected: gsx.GPUDisconnected}, "", false)
				return nil
			}
			request("-disconnect")
		})
	}
}

// Menu-only directions must override the default connect estimate
func TestDirectionalEquipmentRows(t *testing.T) {
	s, f := testCouatlState(t)
	// Requests can be made before the service list contains these units
	page := f.update(func(live *gsx.RemoteSnapshot) {
		live.Menu = testPage(1, "Additional Services", "Retract Stairs")
	})
	// Use the actual pick path so only a successful selection can speak
	if err := s.pick(t.Context(), page, 0, s.cfg, nil); err != nil {
		t.Fatal(err)
	}
	s.main.FrameFn()
	// A blind toggle would announce deployment
	if len(s.audioQueue) != 1 || s.audioQueue[0].cue != "stairs-disconnect" {
		t.Fatalf("wrong menu direction: %+v", s.audioQueue)
	}
}

// A newly reported GPU state supersedes the estimate without repeating its cue
func TestGPUReportSupersedesEstimate(t *testing.T) {
	s, f := testCouatlState(t)
	s.publishTransmissionPolicy()
	gpu := gsx.RemoteService{ID: "GPU", State: "available", CanTrigger: true}
	report := func() {
		t.Helper()
		next := f.update(func(live *gsx.RemoteSnapshot) {
			live.Services = maps.Clone(live.Services)
			live.Services[gpu.ID] = gpu
		})
		s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: next, ServicesChanged: true})
	}
	request := func() {
		t.Helper()
		if err := s.runService(t.Context(), 1, s.cfg, gpu.ID, nil); err != nil {
			t.Fatal(err)
		}
		s.main.FrameFn()
	}
	f.trigger = func(string) error { return nil }
	report()
	request()
	gpu.State, gpu.Detail.Connected = "performing", gsx.GPUConnected
	report()
	gpu.Detail.Connected = gsx.GPUConnectionUnknown
	report()
	s.randomizeVoice()
	request()
	// The last physical observation survives a voice change
	if len(s.audioQueue) != 2 || s.audioQueue[1].cue != gpuDisconnectCue {
		t.Fatalf("missing immediate GPU disconnect reply: %+v", s.audioQueue)
	}
	gpu.Detail.Connected = gsx.GPUDisconnected
	report()
	if len(s.audioQueue) != 2 || s.audioQueue[1].cue != gpuDisconnectCue {
		t.Fatalf("verified disconnect was lost after crew refresh: %+v", s.audioQueue)
	}
}

func TestPTTRecognizesOnlyTheCurrentPromptFocus(t *testing.T) {
	s, f := testCouatlState(t)
	page := f.update(func(live *gsx.RemoteSnapshot) {
		live.Prompt = &gsx.RemotePrompt{Token: 2, Title: "Stand"}
	})
	s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: page})
	s.main.SetFocus("gsx-overlay:" + promptInputID(2))
	if !s.promptInputFocused() {
		t.Fatal("focused prompt was not recognized")
	}
	s.main.SetFocus("gsx-overlay:" + promptInputID(1))
	if s.promptInputFocused() {
		t.Fatal("stale prompt focus suppressed PTT")
	}
}

// Use verified-size model files to test readout scheduling without starting Kokoro
func installTestReadoutModel(t *testing.T, s *state) {
	t.Helper()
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
}

func TestPresetKeepsReadoutBetweenServiceUpdates(t *testing.T) {
	s, f := testCouatlState(t)
	s.cfg.Put(config.MenuReadoutSetting, true)
	s.cfg.Put("presets", []config.Preset{{Name: "Ramp", Codeword: "prepare ramp", Enabled: true,
		Services: []string{"REFUELING", config.ReadMenuAction, "CATERING"}}})
	installTestReadoutModel(t, s)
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

func TestReadoutWaitsForRowsAfterAcknowledgedPick(t *testing.T) {
	s, f := testCouatlState(t)
	s.cfg.Put(config.MenuReadoutSetting, true)
	s.cfg.Put("gsx_menu_reader_keyword", "read menu")
	installTestReadoutModel(t, s)
	page := f.update(func(live *gsx.RemoteSnapshot) {
		live.Menu = testPage(1, "Ramp", "Refuel", "Boarding")
	})
	f.pick = func(int) error { return nil }
	s.selectMenuRow(page, 0)
	runQueued(t, s, s.answers)
	s.submit("read menu")
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runJob(s.ctx, <-s.jobs)
	}()
	select {
	case <-done:
		t.Fatal("readout finished before the selected page changed")
	case <-time.After(60 * time.Millisecond):
	}
	f.update(func(live *gsx.RemoteSnapshot) {
		live.Menu = testPage(2, "Fuel", "50 percent", "100 percent")
	})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("readout did not resume after new rows arrived")
	}
	s.main.FrameFn()
	if queue := s.audioQueue; len(queue) != 1 || queue[0].readout != "One: 50 percent. Two: 100 percent." {
		t.Fatalf("readout did not queue exactly the updated fuel choices")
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
