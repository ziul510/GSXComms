// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package gsx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	remoteWireVersion      = 1
	remoteReconnectDelay   = 2 * time.Second
	remoteHandshakeTimeout = 5 * time.Second
	remoteWriteTimeout     = 2 * time.Second
	remoteResultTimeout    = 8 * time.Second
	// Live state can exceed 1 MiB with handler data and embedded menu art
	remoteReadLimit = 16 << 20
)

// Couatl is a localhost endpoint, including when its port has been reused
var remoteDialOptions = &websocket.DialOptions{
	HTTPClient: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}},
}

// Remote owns one Couatl state stream and the commands sent on it
type Remote struct {
	port  func() int
	retry time.Duration
	id    atomic.Uint64

	mu              sync.Mutex
	session         *remoteSession
	state           RemoteSnapshot
	promptToken     uint64
	promptAttempted uint64
	serviceAttempts map[string]*remoteServiceAttempt
	changes         chan struct{}
	updates         chan RemoteUpdate
	updateWake      chan struct{}
	watching        bool
	updatesDone     bool
	queue           []RemoteUpdate
}

// remoteSession tracks subscription and refresh state on one socket
type remoteSession struct {
	conn             *websocket.Conn
	running          bool
	baselineDeadline time.Time
	baselineID       string
	baselineAck      bool
	pending          map[string]chan error // guarded by Remote.mu
}

// NewRemote prepares a client without connecting until Run is called
func NewRemote() *Remote {
	return newRemote(discoverRemotePort, remoteReconnectDelay)
}

// newRemote lets tests supply another localhost endpoint and retry delay
func newRemote(port func() int, retry time.Duration) *Remote {
	return &Remote{
		port: port, retry: retry, changes: make(chan struct{}),
		updates: make(chan RemoteUpdate), updateWake: make(chan struct{}, 1),
	}
}

// Snapshot returns a copy that callers can retain or modify
func (r *Remote) Snapshot() RemoteSnapshot {
	r.mu.Lock()
	state := r.state
	r.mu.Unlock()
	return state.clone()
}

// Changes closes on the next state update; capture it before reading Snapshot
func (r *Remote) Changes() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.changes
}

// Updates delivers a baseline followed by ordered changes to one consumer
func (r *Remote) Updates() <-chan RemoteUpdate {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.watching && !r.updatesDone {
		r.watching = true
		if r.state.Generation != 0 {
			r.enqueueLocked(true, true)
		}
	}
	return r.updates
}

// publishLocked records state before waking independent waiters and the consumer
func (r *Remote) publishLocked(baseline, servicesChanged bool) {
	close(r.changes)
	r.changes = make(chan struct{})
	if r.watching && !r.updatesDone {
		r.enqueueLocked(baseline, servicesChanged)
	}
}

// enqueueLocked wakes the delivery goroutine without waiting for the consumer
func (r *Remote) enqueueLocked(baseline, servicesChanged bool) {
	r.queue = append(r.queue, RemoteUpdate{Snapshot: r.state, Baseline: baseline, ServicesChanged: servicesChanged})
	select {
	case r.updateWake <- struct{}{}:
	default:
	}
}

// deliverUpdates keeps the socket reader and command results independent of the app
func (r *Remote) deliverUpdates(ctx context.Context) {
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.updatesDone = true
		r.queue = nil
		close(r.updates)
	}()
	for ctx.Err() == nil {
		r.mu.Lock()
		if len(r.queue) == 0 {
			r.mu.Unlock()
			select {
			case <-r.updateWake:
			case <-ctx.Done():
			}
			continue
		}
		update := r.queue[0]
		r.queue[0] = RemoteUpdate{}
		r.queue = r.queue[1:]
		r.mu.Unlock()
		update.Snapshot = update.Snapshot.clone()
		select {
		case r.updates <- update:
		case <-ctx.Done():
		}
	}
}

// Run connects and reconnects until ctx ends; call it once per client
func (r *Remote) Run(ctx context.Context) {
	var delivery sync.WaitGroup
	delivery.Go(func() { r.deliverUpdates(ctx) })
	defer delivery.Wait()
	for ctx.Err() == nil {
		r.runSession(ctx)
		timer := time.NewTimer(r.retry)
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
		timer.Stop()
	}
}

// runSession validates the greeting before subscribing to Couatl state
func (r *Remote) runSession(ctx context.Context) {
	handshake, cancel := context.WithTimeout(ctx, remoteHandshakeTimeout)
	url := "ws://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(r.port()))
	conn, _, err := websocket.Dial(handshake, url, remoteDialOptions)
	if err != nil {
		cancel()
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(remoteReadLimit)
	hello, _, err := readRemoteFrame(handshake, conn)
	cancel()
	if err != nil || hello.Type != "hello" || hello.Protocol != remoteWireVersion || hello.GSXRunning == nil ||
		hello.AuthRequired == nil || *hello.AuthRequired || !slices.Contains(hello.Capabilities, "state") {
		return
	}
	session := &remoteSession{conn: conn, running: *hello.GSXRunning, pending: make(map[string]chan error)}
	session.expectBaseline("")
	r.mu.Lock()
	r.session = session
	r.state.Generation++
	r.state.Connected = true
	r.state.Capabilities = RemoteCapabilities{
		Services: slices.Contains(hello.Capabilities, "services"),
		Menu:     slices.Contains(hello.Capabilities, "menu"),
		Prompts:  slices.Contains(hello.Capabilities, "prompts"),
	}
	r.publishLocked(false, false)
	r.mu.Unlock()
	defer r.disconnect(session)
	// Subscribe only after validating the protocol and localhost authentication
	subscribe := struct {
		Type     string   `json:"type"`
		Channels []string `json:"channels"`
	}{Type: "subscribe", Channels: []string{"state"}}
	if err := writeRemoteFrame(ctx, conn, subscribe); err != nil {
		return
	}
	for {
		readCtx, stopRead := ctx, func() {}
		if !session.baselineDeadline.IsZero() {
			readCtx, stopRead = context.WithDeadline(ctx, session.baselineDeadline)
		}
		frame, data, err := readRemoteFrame(readCtx, conn)
		stopRead()
		if err != nil || r.receive(ctx, session, frame, data) != nil {
			return
		}
	}
}

// readRemoteFrame accepts one versioned JSON object per text message
func readRemoteFrame(ctx context.Context, conn *websocket.Conn) (remoteFrame, []byte, error) {
	var frame remoteFrame
	kind, data, err := conn.Read(ctx)
	if err != nil {
		return frame, nil, err
	}
	if kind != websocket.MessageText {
		return frame, nil, errors.New("Couatl sent a non-text message")
	}
	if err := json.Unmarshal(data, &frame); err != nil {
		return frame, nil, err
	}
	if frame.Version != remoteWireVersion || frame.Type == "" {
		return frame, nil, fmt.Errorf("unsupported Couatl frame version %d or missing type", frame.Version)
	}
	return frame, data, nil
}

// writeRemoteFrame bounds each write even if the caller has no deadline
func writeRemoteFrame(ctx context.Context, conn *websocket.Conn, frame any) error {
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	deadline, cancel := context.WithTimeout(ctx, remoteWriteTimeout)
	defer cancel()
	return conn.Write(deadline, websocket.MessageText, data)
}

// expectBaseline blocks live mutations until the matching ack and fresh state
func (s *remoteSession) expectBaseline(id string) {
	s.baselineID = id
	s.baselineAck = false
	s.baselineDeadline = time.Now().Add(remoteHandshakeTimeout)
}

// receive routes results without waiting for the state consumer
func (r *Remote) receive(ctx context.Context, s *remoteSession, frame remoteFrame, data []byte) error {
	switch frame.Type {
	case "result":
		if !s.baselineDeadline.IsZero() && !s.baselineAck && frame.ID == s.baselineID {
			err := frame.commandResult()
			s.baselineAck = err == nil
			return err
		}
		r.mu.Lock()
		if pending, ok := s.pending[frame.ID]; ok {
			delete(s.pending, frame.ID)
			pending <- frame.commandResult()
		}
		r.mu.Unlock()
	case "event":
		if frame.Topic == "engine" && frame.GSXRunning != nil {
			return r.engineEvent(ctx, s, frame)
		}
	case "snapshot":
		if s.baselineDeadline.IsZero() || s.baselineAck {
			s.baselineDeadline = time.Time{}
			r.applyBaseline(s, frame)
		}
	case "patch":
		if s.running && s.baselineDeadline.IsZero() {
			return r.applyPatch(frame.Path, data)
		}
	}
	return nil
}

// engineEvent retires stale targets and requests a new baseline on recovery
func (r *Remote) engineEvent(ctx context.Context, s *remoteSession, frame remoteFrame) error {
	if !*frame.GSXRunning || frame.Restarting {
		r.mu.Lock()
		if s.running || (frame.Restarting && !r.state.Restarting) {
			r.retireLocked(s, true, r.state.Restarting || frame.Restarting)
		}
		s.running = false
		r.mu.Unlock()
		return nil
	}
	if s.running {
		return nil
	}
	s.running = true
	id := r.nextID()
	s.expectBaseline(id)
	return writeRemoteFrame(ctx, s.conn, remoteCommand{Type: "command", ID: id, Verb: "state.get"})
}

// applyBaseline replaces all known state after subscribe or state.get
func (r *Remote) applyBaseline(s *remoteSession, frame remoteFrame) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state.Ready = s.running
	if s.running {
		r.state.Restarting = false
	} else {
		// A listening server may report old fields while GSX is offline
		frame = remoteFrame{}
	}
	r.state.Menu.Visible = frame.MenuShown
	r.state.Menu.replace(frame.Menu)
	r.setPromptLocked(frame.Prompt)
	// Reconnects must not inherit timers from the previous aircraft
	r.state.timers = equipmentTimers(frame.Billing)
	r.setServicesLocked(frame.Services)
	r.publishLocked(true, true)
}

// applyPatch replaces only the named top-level key, including explicit nulls
func (r *Remote) applyPatch(path string, data []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	baseline, servicesChanged := false, false
	switch path {
	case "/menuShown":
		visible, err := decodeRemotePatch[bool](data)
		if err != nil {
			return err
		}
		// Invalidate a page on close while allowing fresh rows staged while hidden
		if r.state.Menu.Visible && !visible {
			r.state.Menu.replace(nil)
		} else {
			r.state.Menu.Revision++
		}
		r.state.Menu.Visible = visible
	case "/menu":
		menu, err := decodeRemotePatch[*remoteWireMenu](data)
		if err != nil {
			return err
		}
		r.state.Menu.replace(menu)
	case "/prompt":
		prompt, err := decodeRemotePatch[*remoteWirePrompt](data)
		if err != nil {
			return err
		}
		r.setPromptLocked(prompt)
	// Billing can change while the service stays available
	case "/billing":
		value, err := decodeRemotePatch[json.RawMessage](data)
		// Reject malformed envelopes like other patch types
		if err != nil {
			return err
		}
		timers := equipmentTimers(value)
		// Elapsed time and price changes do not indicate new actions
		if maps.Equal(timers, r.state.timers) {
			return nil
		}
		// Only a valid running state for the requested equipment can lift its guard
		for id, attempt := range r.serviceAttempts {
			// Missing or invalid running flags cannot confirm an equipment change
			if running := timers[id]; running != GPUConnectionUnknown && running != attempt.timerBefore {
				attempt.observed = true
			}
		}
		r.state.timers = timers
		r.state.ServicesRevision++
		servicesChanged = true
	case "/services":
		services, err := decodeRemotePatch[[]RemoteService](data)
		if err != nil {
			return err
		}
		baseline, servicesChanged = r.state.Services == nil && services != nil, true
		r.setServicesLocked(services)
	default:
		return nil
	}
	r.publishLocked(baseline, servicesChanged)
	return nil
}

// Only an update to the requested service can lift its repeat guard early
func (r *Remote) setServicesLocked(services []RemoteService) {
	next := servicesByID(services)
	for id, attempt := range r.serviceAttempts {
		if !next[id].Equal(r.state.Services[id]) {
			attempt.observed = true
		}
	}
	r.state.Services = next
	r.state.ServicesRevision++
}

// disconnect clears the socket and preserves a restart reported by Couatl
func (r *Remote) disconnect(s *remoteSession) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.session = nil
	r.retireLocked(s, false, r.state.Restarting)
}

// retireLocked clears stale data and resolves attempted mutations as unknown
func (r *Remote) retireLocked(s *remoteSession, connected, restarting bool) {
	for id, pending := range s.pending {
		delete(s.pending, id)
		pending <- ErrOutcomeUnknown
	}
	r.promptAttempted = 0
	r.serviceAttempts = nil
	capabilities := RemoteCapabilities{}
	if connected {
		capabilities = r.state.Capabilities
	}
	r.state = RemoteSnapshot{
		Connected: connected, Restarting: restarting, Generation: r.state.Generation + 1,
		Capabilities: capabilities, Menu: RemoteMenu{Revision: r.state.Menu.Revision + 1},
		ServicesRevision: r.state.ServicesRevision + 1,
	}
	r.publishLocked(true, true)
}

// nextID gives both public commands and internal refreshes unique correlations
func (r *Remote) nextID() string { return strconv.FormatUint(r.id.Add(1), 10) }
