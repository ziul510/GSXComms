// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-gui-org/go-gui/gui"
	"github.com/ziul510/GSXCommsGo/internal/config"
	"github.com/ziul510/GSXCommsGo/internal/gsx"
)

// Keep command execution isolated so test sessions need no simulator
type couatlCommands interface {
	Snapshot() gsx.RemoteSnapshot
	Changes() <-chan struct{}
	Trigger(context.Context, uint64, string) error
	OpenMenu(context.Context, uint64) error
	CloseMenuAt(context.Context, uint64, uint64) error
	Pick(context.Context, uint64, uint64, int) error
	SubmitInput(context.Context, uint64, uint64, string) error
	CancelInput(context.Context, uint64, uint64) error
}

type remoteJob struct {
	generation uint64
	expires    time.Time
	run        func(context.Context)
}

type menuRef struct{ generation, revision uint64 }

func remotePage(current gsx.RemoteSnapshot) menuRef {
	return menuRef{current.Generation, current.Menu.Revision}
}

// Keep page ownership and issued commands confined to the command worker
type menuActions struct {
	owned, picked *menuRef
	operator      *operatorAttempt
	uncertainty   uint64
}

type operatorAttempt struct {
	generation uint64
	menu       gsx.RemoteMenu
}

// Run the socket, audio-state consumer, and mutation queue independently
func (s *state) simulator(remote *gsx.Remote) {
	defer close(s.done)
	ctx, stop := context.WithCancel(context.WithoutCancel(s.ctx))
	defer stop()
	updates := remote.Updates()
	go remote.Run(ctx)
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				s.async(s.retryConnection)
			case update, ok := <-updates:
				if !ok {
					return
				}
				if !update.Snapshot.Ready {
					s.setAudioGeneration(update.Snapshot.Generation, false)
				}
				s.async(func() { s.applyRemoteUpdate(update) })
			}
		}
	}()
	defer func() {
		// Use the live session for guarded cleanup until the worker exits
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if owned := s.actions.owned; owned != nil {
			if err := s.closeOwned(ctx, *owned); err != nil {
				s.traceFailure("GSX", "Could not close the GSX menu on exit", err)
			}
		}
	}()
	for {
		select {
		case <-s.ctx.Done():
			return
		case job := <-s.answers:
			s.runJob(s.ctx, job)
			continue
		default:
		}
		select {
		case <-s.ctx.Done():
			return
		case job := <-s.answers:
			s.runJob(s.ctx, job)
		case job := <-s.jobs:
			s.runJob(s.ctx, job)
		}
	}
}

// Apply ordered socket updates before generating cues from them
func (s *state) applyRemoteUpdate(update gsx.RemoteUpdate) {
	next := update.Snapshot
	previous := s.live
	s.live, s.ready = next, next.Ready
	switch {
	case next.Ready && (!previous.Ready || next.Generation != previous.Generation):
		s.log("GSX", "Couatl Remote API ready")
	case !next.Ready && previous.Ready:
		s.log("GSX", "Couatl Remote API unavailable")
	}
	if !next.Ready || next.Prompt == nil {
		s.promptText, s.promptSent = "", 0
	} else if previous.Generation != next.Generation || previous.Prompt == nil || previous.Prompt.Token != next.Prompt.Token {
		s.promptText, s.promptSent = next.Prompt.Default, 0
		if s.main != nil {
			s.main.QueueCommand(func(w *gui.Window) { w.ScrollVerticalToPct("gsx-overlay", 0) })
		}
	}
	s.observeServices(update)
}

// Reject queued work from an old connection or an expired pilot request
func (s *state) runJob(ctx context.Context, job remoteJob) {
	if ctx.Err() != nil {
		return
	}
	live := s.remote.Snapshot()
	if live.Generation != job.generation {
		s.async(func() { s.log("GSX", "Couatl session changed before the command was sent") })
		return
	}
	s.sameOperatorAttempt(live)
	if !job.expires.IsZero() && time.Now().After(job.expires) {
		s.async(func() { s.log("GSX", "GSX command expired while waiting") })
		return
	}
	job.run(ctx)
}

func (s *state) enqueue(generation uint64, answer bool, run func(context.Context)) bool {
	queue := s.jobs
	var expires time.Time
	if answer {
		queue = s.answers
	} else {
		expires = time.Now().Add(15 * time.Second)
	}
	select {
	case queue <- remoteJob{generation: generation, expires: expires, run: run}:
		return true
	default:
		const message = "The GSX command queue is busy"
		s.log("SYS", message)
		if s.main != nil {
			s.main.Toast(gui.ToastCfg{Title: message})
		}
		return false
	}
}

// Reuse a visible page, opening a menu only when GSX has no live prompt
func (s *state) menuFor(ctx context.Context, generation uint64) (gsx.RemoteSnapshot, bool, error) {
	before := s.remote.Snapshot()
	if before.Generation != generation || !before.Ready {
		return before, false, gsx.ErrNotReady
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	opened := !before.Menu.Visible && before.Prompt == nil
	if opened {
		if err := s.remote.OpenMenu(ctx, generation); err != nil {
			return before, false, err
		}
	}
	current, err := s.waitState(ctx, generation, func(current gsx.RemoteSnapshot) bool {
		return current.Prompt != nil || current.Menu.Visible && len(current.Menu.Entries) > 0
	})
	if opened && errors.Is(err, context.DeadlineExceeded) {
		err = errors.Join(gsx.ErrOutcomeUnknown, err)
	}
	// Keep ownership of a confirmed open even if its rows timed out
	return current, opened && current.Ready && current.Generation == generation && current.Menu.Visible && current.Prompt == nil, err
}

// Capture notification before snapshot to avoid missing an update in between
func (s *state) waitState(ctx context.Context, generation uint64, match func(gsx.RemoteSnapshot) bool) (gsx.RemoteSnapshot, error) {
	for {
		changed := s.remote.Changes()
		current := s.remote.Snapshot()
		if current.Generation != generation || !current.Ready {
			return current, gsx.ErrNotReady
		}
		if match(current) {
			return current, nil
		}
		select {
		case <-ctx.Done():
			return current, ctx.Err()
		case <-changed:
		}
	}
}

// A close sent by the overlay or readout must still refer to the same page
func (s *state) closeOwned(ctx context.Context, page menuRef) error {
	current := s.remote.Snapshot()
	if s.actions.owned != nil && *s.actions.owned == page {
		s.actions.owned = nil
	}
	if !current.Ready || current.Prompt != nil || !current.Menu.Visible || manualMenu(current.Menu) || remotePage(current) != page {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.remote.CloseMenuAt(ctx, page.generation, page.revision); err != nil {
		if errors.Is(err, gsx.ErrStaleState) {
			return nil
		}
		return err
	}
	_, err := s.waitState(ctx, page.generation, func(next gsx.RemoteSnapshot) bool {
		return next.Prompt != nil || !sameMenuContent(current.Menu, next.Menu)
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(gsx.ErrOutcomeUnknown, err)
	}
	return err
}

// Toggle the app overlay without taking ownership of an already visible page
func (s *state) toggleMenu() {
	current := s.live
	if s.overlay {
		page := remotePage(current)
		// Visibility can arrive before the rows of the menu we just opened
		opening := !current.Menu.Visible || len(current.Menu.Entries) == 0
		if s.enqueue(current.Generation, true, func(ctx context.Context) {
			if owned := s.actions.owned; owned != nil && (*owned == page || opening && owned.generation == current.Generation) {
				if err := s.closeOwned(ctx, *owned); err != nil {
					s.reportRemote("Could not close the GSX menu", err)
				}
			}
		}) {
			s.overlay = false
		}
		return
	}
	if !current.Ready || !current.Capabilities.Menu {
		return
	}
	if s.enqueue(current.Generation, true, func(ctx context.Context) {
		live, opened, err := s.menuFor(ctx, current.Generation)
		if opened {
			page := remotePage(live)
			s.actions.owned = &page
		}
		if err != nil {
			s.reportRemote("Could not open the GSX menu", err)
		}
	}) {
		s.overlay = true
	}
}

// Acknowledgment prevents a second click while the displayed page catches up
func (s *state) pick(ctx context.Context, page gsx.RemoteSnapshot, index int, prefs config.Values, gate func() error) error {
	ref := remotePage(page)
	if s.actions.picked != nil && *s.actions.picked == ref {
		return gsx.ErrStaleState
	}
	for _, entry := range page.Menu.Entries {
		if entry.Index != index {
			continue
		}
		if entry.Disabled {
			return fmt.Errorf("GSX menu item %d is disabled", index+1)
		}
		if !currentMenuTarget(s.remote.Snapshot(), ref) {
			return gsx.ErrStaleState
		}
		release := s.muteBeforeSelection(ctx, prefs)
		defer release()
		if err := ctx.Err(); err != nil {
			return err
		}
		// The displayed page can change while the watchdog starts
		live := s.remote.Snapshot()
		if !currentMenuTarget(live, ref) {
			return gsx.ErrStaleState
		}
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		// Flight and speech readiness can change during mute startup
		if gate != nil {
			if err := gate(); err != nil {
				return err
			}
		}
		err := s.remote.Pick(ctx, ref.generation, ref.revision, index)
		if err == nil || errors.Is(err, gsx.ErrOutcomeUnknown) {
			s.actions.picked, s.actions.owned = &ref, nil
		}
		if errors.Is(err, gsx.ErrOutcomeUnknown) {
			s.actions.uncertainty++
		}
		// Operator, fuel and prompt answers do not request a new service
		if err == nil && prefs != nil && live.Prompt == nil && !manualMenu(live.Menu) {
			if id, target := menuServiceID(live, entry.Text); id != "" {
				s.async(func() { s.acknowledgeService(prefs, live, id, target) })
			}
		}
		return err
	}
	return fmt.Errorf("GSX menu has no item %d", index+1)
}

// Verify the wire revision before waiting for mute and again before dispatch
func currentMenuTarget(live gsx.RemoteSnapshot, ref menuRef) bool {
	return live.Ready && live.Menu.Visible && remotePage(live) == ref
}

// Recognize built-in services that Couatl exposes only as menu rows
func menuServiceID(live gsx.RemoteSnapshot, label string) (string, gsx.RemoteGPUConnection) {
	name := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(label)), " service")
	verb, object, _ := strings.Cut(name, " ")
	var target gsx.RemoteGPUConnection
	// Explicit menu actions tell us the direction even on the first request
	switch verb {
	case "connect", "dock", "deploy", "extend":
		target = gsx.GPUConnected
	case "disconnect", "undock", "retract", "remove", "dismiss", "release":
		target = gsx.GPUDisconnected
	}
	// Restrict directional matches to equipment rows
	if target != "" && equipmentService(object) {
		name = object
	}
	// Preserve exact custom names before trying built-in aliases
	if service, found := resolveService(live, label); found {
		return service.ID, target
	}
	// Directional rows can refer to a service registered under another ID
	if service, found := resolveService(live, name); found {
		return service.ID, target
	}
	name = serviceRecording(name)
	for _, id := range config.Services {
		if strings.EqualFold(id, name) {
			return id, target
		}
	}
	return "", ""
}

// Select the row the pilot clicked, even if the window has since redrawn
func (s *state) selectMenuRow(page gsx.RemoteSnapshot, index int) {
	prefs := s.cfg.Copy()
	s.publishTransmissionPolicy()
	s.enqueue(page.Generation, true, func(ctx context.Context) {
		if err := s.pick(ctx, page, index, prefs, nil); err != nil {
			s.reportRemote("Could not select the GSX menu item", err)
			return
		}
		s.async(func() { s.log("GSX", fmt.Sprintf("Menu item %d accepted", index+1)) })
		// A preset waiting for this answer already owns follow-up handling
		if !s.presetWaiting.Load() {
			_ = s.waitAfterAction(ctx, page, "", prefs, false)
		}
	})
}

// Send an explicit answer tied to the exact displayed prompt
func (s *state) answerPrompt(page gsx.RemoteSnapshot, cancelInput bool) {
	p := page.Prompt
	if p == nil || s.promptSent == p.Token || !cancelInput && p.MaxLength > 0 && utf8.RuneCountInString(s.promptText) > p.MaxLength {
		return
	}
	text := s.promptText
	if s.enqueue(page.Generation, true, func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		var err error
		if cancelInput {
			err = s.remote.CancelInput(ctx, page.Generation, p.Token)
		} else {
			err = s.remote.SubmitInput(ctx, page.Generation, p.Token, text)
		}
		if err != nil {
			s.reportRemote("Could not answer the GSX prompt", err)
			if errors.Is(err, gsx.ErrOutcomeUnknown) {
				s.actions.uncertainty++
			} else {
				s.async(func() {
					if s.live.Generation == page.Generation && s.live.Prompt != nil && s.live.Prompt.Token == p.Token {
						s.promptSent = 0
					}
				})
			}
		}
	}) {
		s.promptSent = p.Token
	}
}

func (s *state) reportRemote(operation string, err error) {
	s.traceFailure("GSX", operation, err)
	s.async(func() { s.log("GSX", operation+": "+err.Error()) })
}

var (
	operatorTitle = regexp.MustCompile(`(?i)\boperators?\b`)
	operatorRow   = regexp.MustCompile(`(?i)\bgsx\s+choice\b`)
)

// Identify operator options only on operator pages, leaving fuel to the pilot
func autoOperatorIndex(menu gsx.RemoteMenu) int {
	if !menu.Visible || menu.IsFuelQuantity() || !operatorTitle.MatchString(menu.Title) {
		return -1
	}
	for _, entry := range menu.Entries {
		if !entry.Disabled && operatorRow.MatchString(entry.Text) {
			return entry.Index
		}
	}
	return -1
}

// Repeated patches for the same still-visible operator prompt cannot replay the pick
func (s *state) sameOperatorAttempt(live gsx.RemoteSnapshot) bool {
	attempt := s.actions.operator
	if attempt == nil {
		return false
	}
	if live.Generation == attempt.generation && live.Menu.Visible && live.Menu.Title == attempt.menu.Title &&
		len(live.Menu.Entries) == len(attempt.menu.Entries) {
		same := true
		for i, entry := range live.Menu.Entries {
			previous := attempt.menu.Entries[i]
			if entry.Index != previous.Index || entry.Text != previous.Text {
				same = false
				break
			}
		}
		if same {
			return true
		}
	}
	s.actions.operator = nil
	return false
}
