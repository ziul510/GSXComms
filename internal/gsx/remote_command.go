// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package gsx

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"
)

var (
	ErrNotReady              = errors.New("GSX is not ready")
	ErrStaleState            = errors.New("GSX state changed before the action")
	ErrOutcomeUnknown        = errors.New("GSX command outcome is unknown")
	ErrUnsupportedCapability = errors.New("GSX capability is unavailable")
	ErrServiceUnavailable    = errors.New("GSX service is unavailable")
	ErrMenuDisabled          = errors.New("GSX menu option is disabled")
)

// CommandError is a correlated rejection reported by Couatl
type CommandError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error keeps the machine-readable code alongside any Couatl message
func (e *CommandError) Error() string {
	if e.Message == "" {
		return "GSX rejected command: " + e.Code
	}
	return fmt.Sprintf("GSX rejected command (%s): %s", e.Code, e.Message)
}

// commandResult separates a conclusive result from a malformed acknowledgment
func (frame remoteFrame) commandResult() error {
	if frame.OK == nil {
		return errors.Join(ErrOutcomeUnknown, errors.New("Couatl result omitted ok"))
	}
	if *frame.OK {
		return nil
	}
	if frame.Error == nil {
		return &CommandError{Code: "unknown"}
	}
	return frame.Error
}

// remoteCommand omits args for verbs that accept none
type remoteCommand struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Verb string `json:"verb"`
	Args any    `json:"args,omitempty"`
}

// remoteServiceAttempt protects one service until the next authoritative update
type remoteServiceAttempt struct {
	observed    bool
	inFlight    bool
	retryAfter  time.Time
	timerBefore RemoteGPUConnection
}

// Give an accepted request time to publish state before a repeated explicit request
const remoteServiceRepeatDelay = time.Second

// Trigger requests the exact ID from the latest live service list
func (r *Remote) Trigger(ctx context.Context, generation uint64, serviceID string) error {
	attempt := &remoteServiceAttempt{}
	err := r.command(ctx, generation, "service.trigger", func(state RemoteSnapshot) (any, error) {
		if !state.Capabilities.Services {
			return nil, fmt.Errorf("%w: services", ErrUnsupportedCapability)
		}
		if !state.Services[serviceID].CanTrigger {
			return nil, fmt.Errorf("%w: %s", ErrServiceUnavailable, serviceID)
		}
		if prior := r.serviceAttempts[serviceID]; prior != nil {
			awaitingUpdate := !prior.observed && (prior.retryAfter.IsZero() || time.Now().Before(prior.retryAfter))
			if prior.inFlight || awaitingUpdate {
				return nil, fmt.Errorf("%w: %s is awaiting an update", ErrServiceUnavailable, serviceID)
			}
		}
		if r.serviceAttempts == nil {
			r.serviceAttempts = make(map[string]*remoteServiceAttempt)
		}
		attempt.inFlight = true
		// Keep the comparison even if an intervening patch omits the timer
		attempt.timerBefore = state.timers[serviceID]
		r.serviceAttempts[serviceID] = attempt
		return map[string]string{"service": serviceID}, nil
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.serviceAttempts[serviceID] == attempt {
		var rejected *CommandError
		if errors.As(err, &rejected) {
			delete(r.serviceAttempts, serviceID)
		} else {
			attempt.inFlight = false
			if err == nil {
				// Quick toggles can finish without a new service observation
				attempt.retryAfter = time.Now().Add(remoteServiceRepeatDelay)
			}
		}
	}
	return err
}

// OpenMenu opens the top-level menu only if the pilot has no live menu or prompt
func (r *Remote) OpenMenu(ctx context.Context, generation uint64) error {
	return r.command(ctx, generation, "menu.open", func(state RemoteSnapshot) (any, error) {
		if _, err := menuCapability(state); err != nil {
			return nil, err
		}
		if state.Menu.Visible || state.Prompt != nil {
			return nil, ErrStaleState
		}
		return nil, nil
	})
}

// CloseMenu closes the current menu on an explicit user request
func (r *Remote) CloseMenu(ctx context.Context, generation uint64) error {
	return r.command(ctx, generation, "menu.close", menuCapability)
}

// CloseMenuAt closes a page only while the expected page remains live
func (r *Remote) CloseMenuAt(ctx context.Context, generation, revision uint64) error {
	return r.command(ctx, generation, "menu.close", func(state RemoteSnapshot) (any, error) {
		if _, err := menuCapability(state); err != nil {
			return nil, err
		}
		if !state.Menu.Visible || state.Menu.Revision != revision || state.Prompt != nil {
			return nil, ErrStaleState
		}
		return nil, nil
	})
}

// ToggleMenu lets Couatl toggle its actual visibility at execution time
func (r *Remote) ToggleMenu(ctx context.Context, generation uint64) error {
	return r.command(ctx, generation, "menu.toggle", menuCapability)
}

// menuCapability checks the shared requirement for menu verbs
func menuCapability(state RemoteSnapshot) (any, error) {
	if !state.Capabilities.Menu {
		return nil, fmt.Errorf("%w: menu", ErrUnsupportedCapability)
	}
	return nil, nil
}

// Pick sends a displayed wire index only while its menu revision is current
func (r *Remote) Pick(ctx context.Context, generation, revision uint64, index int) error {
	return r.command(ctx, generation, "menu.pick", func(state RemoteSnapshot) (any, error) {
		if _, err := menuCapability(state); err != nil {
			return nil, err
		}
		menu := state.Menu
		if !menu.Visible || menu.Revision != revision || index < 0 || index >= len(menu.Entries) {
			return nil, ErrStaleState
		}
		if menu.Entries[index].Disabled {
			return nil, ErrMenuDisabled
		}
		return map[string]int{"index": index}, nil
	})
}

// SubmitInput answers the text prompt identified by the displayed token
func (r *Remote) SubmitInput(ctx context.Context, generation, token uint64, value string) error {
	return r.input(ctx, generation, token, "input.submit", &value)
}

// CancelInput dismisses the text prompt identified by the displayed token
func (r *Remote) CancelInput(ctx context.Context, generation, token uint64) error {
	return r.input(ctx, generation, token, "input.cancel", nil)
}

// input resolves the live token to the numeric generation expected by Couatl
func (r *Remote) input(ctx context.Context, generation, token uint64, verb string, text *string) error {
	err := r.command(ctx, generation, verb, func(state RemoteSnapshot) (any, error) {
		if !state.Capabilities.Prompts {
			return nil, fmt.Errorf("%w: prompts", ErrUnsupportedCapability)
		}
		prompt := state.Prompt
		if prompt == nil || prompt.Token != token || r.promptAttempted == token {
			return nil, ErrStaleState
		}
		if text != nil && (!utf8.ValidString(*text) || (prompt.MaxLength > 0 && utf8.RuneCountInString(*text) > prompt.MaxLength)) {
			return nil, errors.New("GSX prompt answer has invalid text or exceeds its maximum length")
		}
		// An acknowledged or unresolved answer must wait for the prompt to change
		r.promptAttempted = token
		return struct {
			Gen  uint64  `json:"gen"`
			Text *string `json:"text,omitempty"`
		}{Gen: prompt.gen, Text: text}, nil
	})
	var rejected *CommandError
	if errors.As(err, &rejected) {
		r.mu.Lock()
		if r.promptAttempted == token {
			r.promptAttempted = 0
		}
		r.mu.Unlock()
	}
	return err
}

// command waits for its own result after a guarded, single write attempt
func (r *Remote) command(ctx context.Context, generation uint64, verb string, prepare func(RemoteSnapshot) (any, error)) error {
	ctx, cancel := context.WithTimeout(ctx, remoteResultTimeout)
	defer cancel()
	id, result, session, err := r.send(ctx, generation, verb, prepare)
	if err != nil {
		return err
	}
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		r.mu.Lock()
		_, stillPending := session.pending[id]
		delete(session.pending, id)
		r.mu.Unlock()
		if stillPending {
			return errors.Join(ErrOutcomeUnknown, ctx.Err())
		}
		// A matching result or retirement already won the race with cancellation
		return <-result
	}
}

// send checks the live target under the same lock used to apply state changes
func (r *Remote) send(ctx context.Context, generation uint64, verb string, prepare func(RemoteSnapshot) (any, error)) (string, <-chan error, *remoteSession, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", nil, nil, err
	}
	if r.state.Generation != generation {
		return "", nil, nil, ErrStaleState
	}
	if !r.state.Ready {
		return "", nil, nil, ErrNotReady
	}
	args, err := prepare(r.state)
	if err != nil {
		return "", nil, nil, err
	}
	id, session := r.nextID(), r.session
	result := make(chan error, 1)
	session.pending[id] = result
	frame := remoteCommand{Type: "command", ID: id, Verb: verb, Args: args}
	if err := writeRemoteFrame(ctx, session.conn, frame); err != nil {
		delete(session.pending, id)
		return "", nil, nil, errors.Join(ErrOutcomeUnknown, err)
	}
	return id, result, session, nil
}
