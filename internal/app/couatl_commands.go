// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ziul510/GSXCommsGo/internal/commands"
	"github.com/ziul510/GSXCommsGo/internal/config"
	"github.com/ziul510/GSXCommsGo/internal/gsx"
)

var (
	errNoMenuMatch = errors.New("No matching GSX menu option found")
	errFollowup    = errors.New("Finish the current GSX prompt before requesting another service")
)

// Check the live flight and speech gates at dispatch, including each preset step
func (s *state) transmissionGate() error {
	policy := s.policy.Load()
	if !policy.simulation && !s.telemetryOnline.Load() {
		return gsx.ErrSimDisconnected
	}
	if blocked := s.speedBlock(policy.simulation, policy.ignoreSpeed); blocked != "" {
		return errors.New(blocked)
	}
	if !policy.speechReady {
		return errors.New("Speech recognition is unavailable or still loading")
	}
	return nil
}

func (s *state) submit(input string) { s.submitCommand(input, false) }

// Route keyboard and speech through the same live command path
func (s *state) submitCommand(input string, localSpeech bool) {
	input = strings.TrimSpace(input)
	if input == "" {
		return
	}
	prefs := s.cfg.Copy()
	displayed, overlay := s.live, s.overlay
	generation := s.remote.Snapshot().Generation
	s.publishTransmissionPolicy()
	answer := s.presetWaiting.Load()
	s.enqueue(generation, answer, func(ctx context.Context) {
		log := func(sender, note string) { s.async(func() { s.log(sender, note) }) }
		fail := func(err error) {
			s.traceFailure("CMD", "GSX command failed", err)
			log("GSX", err.Error())
			s.async(func() { s.cue(prefs, "error", true) })
		}
		words := s.loadVocabulary()
		raw := strings.ToLower(input)
		text := raw
		if localSpeech {
			text = commands.CorrectLocalTranscript(text)
		}
		text = words.Normalize(text)
		if !answer && readoutMatches(prefs, text, raw) {
			log("CMD", "GSX menu readout requested")
			if err := s.sayMenu(ctx, generation, prefs, nil); err != nil {
				s.reportRemote("Could not read the GSX menu", err)
			}
			return
		}
		log("CMD", input)
		if err := s.transmissionGate(); err != nil {
			fail(err)
			return
		}
		action := words.Route(text, raw, config.Get[[]config.Preset](prefs, "presets"), config.Get[bool](prefs, "enable_menu_matching"))
		live := s.remote.Snapshot()
		index, numbered := commands.Number(text)
		if !numbered {
			index, numbered = commands.ExplicitNumber(text)
		}
		switch {
		case action.Kind == "ambiguous":
			fail(errors.New("Multiple commands detected"))
		case live.Menu.IsFuelQuantity() && action.Kind != "preset" && action.Kind != "greeting":
			page := live
			fuelText := raw
			if numbered {
				fuelText = text
				if overlay {
					page = displayed
					if remotePage(page) != remotePage(live) {
						fail(gsx.ErrStaleState)
						return
					}
				}
			}
			if index := live.Menu.FuelChoice(fuelText); index >= 0 {
				if err := s.pick(ctx, page, index); err != nil {
					fail(err)
				} else {
					log("GSX", fmt.Sprintf("Fuel option %d accepted", index+1))
				}
			} else {
				fail(errNoMenuMatch)
			}
		case numbered && overlay && action.Kind != "preset":
			if err := s.pick(ctx, displayed, index); err != nil {
				fail(err)
			} else {
				log("GSX", fmt.Sprintf("Menu item %d accepted", index+1))
				if !answer {
					_ = s.waitAfterAction(ctx, displayed, "", prefs, false)
				}
			}
		case live.Prompt != nil:
			// Free text stays in the dedicated prompt field
			fail(errFollowup)
		case numbered && action.Kind == "menu":
			page := live
			if !answer {
				var err error
				page, _, err = s.menuFor(ctx, generation)
				if err != nil {
					fail(err)
					return
				}
			}
			if err := s.transmissionGate(); err != nil {
				fail(err)
				return
			}
			if err := s.pick(ctx, page, index); err != nil {
				fail(err)
			} else if !answer {
				log("GSX", fmt.Sprintf("Menu item %d accepted", index+1))
				_ = s.waitAfterAction(ctx, page, "", prefs, false)
			}
		case answer:
			// While a preset waits, allow visible matching but never start another service
			if action.Kind == "menu" && live.Menu.Visible {
				if overlay && remotePage(live) != remotePage(displayed) {
					fail(gsx.ErrStaleState)
					return
				}
				if index := matchMenuRow(live.Menu, text, true); index >= 0 {
					if err := s.pick(ctx, live, index); err != nil {
						fail(err)
					}
					return
				}
			}
			fail(errFollowup)
		case action.Kind == "preset":
			s.runPreset(ctx, generation, prefs, action)
		case action.Kind == "service":
			if err := s.runService(ctx, generation, prefs, action.Services[0], nil); err != nil {
				fail(err)
			}
		case action.Kind == "menu":
			if service, found := resolveService(live, text); found {
				if err := s.runService(ctx, generation, prefs, service.ID, nil); err != nil {
					fail(err)
				}
				return
			}
			before, err := s.pickMenuLabel(ctx, generation, text, true)
			if err != nil {
				fail(err)
			} else if err := s.waitAfterAction(ctx, before, "", prefs, false); err != nil {
				s.reportRemote("Could not process the GSX follow-up", err)
			}
		case action.Kind == "greeting":
			s.async(func() { s.cue(prefs, "greeting", false) })
			log("GSX", "Ground crew greeting")
		default:
			fail(errors.New("No command recognised"))
		}
	})
}

var serviceAliases = map[string][]string{
	"gpu":        {"GPU"},
	"jetway":     {"OperateJetways"},
	"jetways":    {"OperateJetways"},
	"stairs":     {"OperateStairs"},
	"pushback":   {"Departure", "Pushback"},
	"departure":  {"Departure", "Pushback"},
	"refuelling": {"Refueling"},
	"deicing":    {"DeIce"},
}

func serviceKey(label string) string {
	label = strings.TrimPrefix(strings.TrimSpace(strings.ToLower(label)), "request ")
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return -1
	}, label)
}

// Resolve preset aliases and exact custom names to a currently registered service
func resolveService(live gsx.RemoteSnapshot, label string) (gsx.RemoteService, bool) {
	key := serviceKey(label)
	for id, service := range live.Services {
		if serviceKey(id) == key {
			return service, true
		}
	}
	for _, alias := range serviceAliases[key] {
		for id, service := range live.Services {
			if strings.EqualFold(id, alias) {
				return service, true
			}
		}
	}
	var found gsx.RemoteService
	for _, service := range live.Services {
		if key != "" && serviceKey(service.DisplayName) == key {
			if found.ID != "" {
				return gsx.RemoteService{}, false
			}
			found = service
		}
	}
	return found, found.ID != ""
}

// Send a service request only when the matching live entry can trigger
func (s *state) runService(ctx context.Context, generation uint64, prefs config.Values, label string, seen map[string]bool) error {
	if err := s.transmissionGate(); err != nil {
		return err
	}
	live := s.remote.Snapshot()
	if !live.Ready || live.Generation != generation {
		return gsx.ErrNotReady
	}
	if live.Prompt != nil || live.Menu.IsFuelQuantity() || operatorTitle.MatchString(live.Menu.Title) && live.Menu.Visible {
		if seen == nil {
			return errFollowup
		}
		// Pause before any trigger that could replace the current question
		if err := s.waitAfterAction(ctx, live, "", prefs, true); err != nil {
			return err
		}
		live = s.remote.Snapshot()
		if err := s.transmissionGate(); err != nil {
			return err
		}
	}
	name, custom := strings.CutPrefix(label, config.CustomServicePrefix)
	service, found := resolveService(live, strings.TrimSpace(name))
	if !found {
		if !custom || isNamedService(name) {
			return fmt.Errorf("GSX service %q is unavailable", label)
		}
		before, err := s.pickMenuLabel(ctx, generation, strings.TrimSpace(name), false)
		if err != nil {
			return err
		}
		return s.waitAfterAction(ctx, before, "", prefs, seen != nil)
	}
	if seen[service.ID] {
		return errPresetDuplicate
	}
	if !service.CanTrigger {
		return fmt.Errorf("GSX service %q cannot be requested now", service.ID)
	}
	commandCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	err := s.remote.Trigger(commandCtx, generation, service.ID)
	cancel()
	if err != nil {
		return err
	}
	if seen != nil {
		seen[service.ID] = true
	}
	s.async(func() { s.log("GSX", fmt.Sprintf("Service %q request accepted", service.ID)) })
	return s.waitAfterAction(ctx, live, service.ID, prefs, seen != nil)
}

var errPresetDuplicate = errors.New("GSX preset service already requested")

// A configured service name remains a service request when it is unavailable
func isNamedService(name string) bool {
	key := serviceKey(name)
	if _, alias := serviceAliases[key]; alias {
		return true
	}
	for _, service := range config.Services {
		if serviceKey(service) == key {
			return true
		}
	}
	for _, ids := range serviceAliases {
		for _, id := range ids {
			if serviceKey(id) == key {
				return true
			}
		}
	}
	return false
}

// Preserve preset order and let definitive rejections skip only the affected step
func (s *state) runPreset(ctx context.Context, generation uint64, prefs config.Values, action commands.Action) {
	s.async(func() { s.log("PRESET", fmt.Sprintf("Preset %q triggered", action.Preset)) })
	seen := map[string]bool{}
	done, queuedReadouts, services, readouts := 0, 0, 0, 0
	for _, step := range action.Services {
		if ctx.Err() != nil {
			return
		}
		if live := s.remote.Snapshot(); !live.Ready || live.Generation != generation {
			s.reportRemote(fmt.Sprintf("Preset %q stopped", action.Preset), gsx.ErrNotReady)
			return
		}
		if step == config.ReadMenuAction {
			readouts++
			if config.Get[bool](prefs, config.MenuReadoutSetting) {
				if err := s.sayMenu(ctx, generation, prefs, func() { queuedReadouts++ }); err != nil {
					if errors.Is(err, gsx.ErrOutcomeUnknown) || errors.Is(err, gsx.ErrNotReady) {
						s.reportRemote(fmt.Sprintf("Preset %q stopped", action.Preset), err)
						return
					}
					s.reportRemote("Could not read the GSX menu", err)
				}
			}
			continue
		}
		services++
		err := s.runService(ctx, generation, prefs, step, seen)
		switch {
		case err == nil:
			done++
		case errors.Is(err, errPresetDuplicate):
			services--
		case errors.Is(err, gsx.ErrOutcomeUnknown), errors.Is(err, gsx.ErrNotReady):
			s.reportRemote(fmt.Sprintf("Preset %q stopped", action.Preset), err)
			return
		default:
			s.reportRemote(fmt.Sprintf("Preset service %q skipped", step), err)
		}
	}
	s.async(func() {
		result := fmt.Sprintf("%d/%d services ok", done, services)
		if readouts > 0 {
			result += fmt.Sprintf(", %d/%d menu readouts queued", queuedReadouts, readouts)
		}
		s.log("PRESET", fmt.Sprintf("Preset %q complete: %s", action.Preset, result))
	})
}

// Match exact row text first, then unambiguous partial text or local correction
func matchMenuRow(menu gsx.RemoteMenu, text string, fuzzy bool) int {
	words := strings.Join(commands.Tokens(text), " ")
	if words == "" {
		return -1
	}
	exact, partial := -1, -1
	exactCount, partialCount := 0, 0
	var options []string
	for _, entry := range menu.Entries {
		label := strings.Join(commands.Tokens(entry.Text), " ")
		if label == words {
			exact, exactCount = entry.Index, exactCount+1
		}
		if strings.Contains(label, words) {
			partial, partialCount = entry.Index, partialCount+1
		}
		if !entry.Disabled {
			options = append(options, entry.Text)
		}
	}
	switch {
	case exactCount == 1:
		return exact
	case exactCount > 1:
		return -1
	case partialCount == 1:
		return partial
	case partialCount > 1:
		return -1
	case fuzzy:
		if corrected, _ := commands.CorrectMenu(text, options); corrected != "" {
			return matchMenuRow(menu, corrected, false)
		}
	}
	return -1
}

// Match a visible label, with one guarded navigation into Additional Services
func (s *state) pickMenuLabel(ctx context.Context, generation uint64, text string, fuzzy bool) (gsx.RemoteSnapshot, error) {
	page, opened, err := s.menuFor(ctx, generation)
	if err != nil {
		return page, err
	}
	if page.Prompt != nil {
		return page, errFollowup
	}
	index := matchMenuRow(page.Menu, text, fuzzy)
	if index < 0 && !manualMenu(page.Menu) {
		next := matchMenuRow(page.Menu, "additional services", false)
		if next >= 0 {
			if err := s.transmissionGate(); err != nil {
				return page, err
			}
			if err := s.pick(ctx, page, next); err != nil {
				return page, err
			}
			previous := page.Menu
			wait, cancel := context.WithTimeout(ctx, 5*time.Second)
			page, err = s.waitState(wait, generation, func(current gsx.RemoteSnapshot) bool {
				return current.Prompt != nil || current.Menu.Visible && !sameMenuContent(previous, current.Menu) && len(current.Menu.Entries) > 0
			})
			cancel()
			if err != nil {
				return page, errors.Join(gsx.ErrOutcomeUnknown, err)
			}
			if page.Prompt != nil {
				return page, errFollowup
			}
			index = matchMenuRow(page.Menu, text, fuzzy)
			opened = false
		}
	}
	if index < 0 {
		if opened && !manualMenu(page.Menu) {
			if err := s.closeOwned(ctx, remotePage(page)); err != nil {
				return page, err
			}
		}
		return page, errNoMenuMatch
	}
	if err := s.transmissionGate(); err != nil {
		return page, err
	}
	if err := s.pick(ctx, page, index); err != nil {
		return page, err
	}
	s.async(func() { s.log("GSX", fmt.Sprintf("Menu item %d accepted", index+1)) })
	return page, nil
}

func manualMenu(menu gsx.RemoteMenu) bool {
	return menu.Visible && (menu.IsFuelQuantity() || operatorTitle.MatchString(menu.Title))
}

// Ignore redundant revisions when waiting for a menu action to advance the page
func sameMenuContent(previous, current gsx.RemoteMenu) bool {
	return previous.Visible == current.Visible && (!current.Visible ||
		strings.EqualFold(previous.Title, current.Title) && slices.Equal(previous.Entries, current.Entries))
}

// Treat a changed visible page as a follow-up unless it returned to a known home page
func newQuestion(before, current gsx.RemoteSnapshot) bool {
	if current.Prompt != nil || manualMenu(current.Menu) {
		return true
	}
	if !current.Menu.Visible || len(current.Menu.Entries) == 0 || sameMenuContent(before.Menu, current.Menu) {
		return false
	}
	title := strings.ToLower(strings.TrimSpace(current.Menu.Title))
	if slices.Contains([]string{"gsx", "gsx menu", "gsx main menu", "ramp", "ground services"}, title) {
		for _, entry := range current.Menu.Entries {
			if _, service := resolveService(current, entry.Text); service || strings.EqualFold(entry.Text, "Additional Services") {
				return false
			}
		}
	}
	return true
}

// The transport clones progress pointers to protect its internal cache
func sameService(a, b gsx.RemoteService) bool {
	ap, bp := a.Progress, b.Progress
	a.Progress, b.Progress = nil, nil
	return a == b && (ap == nil && bp == nil || ap != nil && bp != nil && *ap == *bp)
}

// Observe the response and pause a preset while GSX needs a manual answer
func (s *state) waitAfterAction(ctx context.Context, before gsx.RemoteSnapshot, serviceID string, prefs config.Values, preset bool) error {
	auto := config.Get[bool](prefs, "auto_select_operator")
	if !preset && !auto {
		return nil
	}
	var quietUntil time.Time
	pickedOperator := false
	promptShown := false
	uncertainty := s.actions.uncertainty
	limit := time.NewTimer(5 * time.Second)
	defer limit.Stop()
	defer s.presetWaiting.Store(false)
	for {
		if preset && s.actions.uncertainty != uncertainty {
			return gsx.ErrOutcomeUnknown
		}
		changed := s.remote.Changes()
		current := s.remote.Snapshot()
		if !current.Ready || current.Generation != before.Generation {
			return gsx.ErrNotReady
		}
		question := newQuestion(before, current)
		service := current.Services[serviceID]
		sameOperator := s.sameOperatorAttempt(current)
		if pickedOperator && sameOperator {
			// Wait for the automatic selection to advance this page
			question = false
		} else if auto && !sameOperator && current.Prompt == nil && question {
			if i := autoOperatorIndex(current.Menu); i >= 0 {
				s.actions.operator = &operatorAttempt{current.Generation, current.Menu}
				if err := s.pick(ctx, current, i); err != nil {
					return err
				}
				pickedOperator = true
				limit.Reset(5 * time.Second)
				continue
			}
		}
		waiting := question || service.Waiting && (service.StateRaw >= 4 && service.StateRaw <= 7)
		if waiting && !preset {
			return nil
		}
		if waiting {
			s.presetWaiting.Store(true)
			quietUntil = time.Time{}
			if !promptShown {
				promptShown = true
				s.async(func() {
					if s.live.Ready && s.live.Generation == before.Generation {
						s.overlay = true
						s.log("PRESET", "Waiting for GSX follow-up")
					}
				})
			}
			select {
			case answer := <-s.answers:
				s.runJob(ctx, answer)
				continue
			default:
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-changed:
			case answer := <-s.answers:
				s.runJob(ctx, answer)
			case <-s.jobs:
				s.async(func() { s.log("GSX", errFollowup.Error()) })
			}
			continue
		}
		confirmed := !sameMenuContent(before.Menu, current.Menu) || before.Prompt != nil ||
			(serviceID != "" && current.ServicesRevision != before.ServicesRevision && !sameService(service, before.Services[serviceID]))
		if pickedOperator && sameOperator || current.Menu.Visible && len(current.Menu.Entries) == 0 {
			confirmed = false
			quietUntil = time.Time{}
		}
		if preset && promptShown {
			s.presetWaiting.Store(false)
			promptShown = false
			limit.Reset(5 * time.Second)
		}
		if confirmed && quietUntil.IsZero() {
			// Give a corresponding menu patch time to arrive after a service update
			quietUntil = time.Now().Add(850 * time.Millisecond)
		}
		var settle <-chan time.Time
		var timer *time.Timer
		if !quietUntil.IsZero() {
			if !time.Now().Before(quietUntil) {
				return nil
			}
			timer = time.NewTimer(time.Until(quietUntil))
			settle = timer.C
		}
		var expired bool
		select {
		case <-ctx.Done():
		case <-changed:
		case <-settle:
		case <-limit.C:
			expired = true
		}
		if timer != nil {
			timer.Stop()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if expired {
			if preset {
				return fmt.Errorf("%w: no follow-up state from GSX", gsx.ErrOutcomeUnknown)
			}
			return nil
		}
	}
}
