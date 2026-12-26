// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ziul510/GSXCommsGo/internal/config"
	"github.com/ziul510/GSXCommsGo/internal/geo"
	"github.com/ziul510/GSXCommsGo/internal/gsx"
)

type playback struct {
	prefs             config.Values
	pcm               []byte
	rate              int
	cue               string
	voice, crewAccent string
	readout           string
	readoutEntries    int
	readoutStandalone bool
	gsxGeneration     *uint64
	location          *geo.Position
	priority, ordered bool
	dry               bool
}

func (s *state) randomizeVoice() {
	// A fresh crew starts without estimates from the previous crew
	for _, equipment := range s.serviceCrew.equipment {
		equipment.estimate = gsx.GPUConnectionUnknown
	}
	s.crewVoice = []string{"female", "male"}[rand.IntN(2)]
	s.log("SYS", "Crew voice selected: "+s.crewVoice)
}

func (s *state) cue(prefs config.Values, name string, interrupt bool) {
	s.queueCue(prefs, name, interrupt, nil)
}

// Use the same regional recordings for local and connection-bound replies
func (s *state) queueCue(prefs config.Values, name string, interrupt bool, generation *uint64) {
	prefs = prefs.Copy()
	// Use the latest saved accent settings even if the command started before the save
	for _, key := range []string{"force_accent", "fallback_accent", "installed_packs"} {
		prefs[key] = s.cfg[key]
	}
	s.queueAudio(playback{
		prefs: prefs, cue: strings.ToLower(name), voice: s.crewVoice, location: s.location.Load(),
		gsxGeneration: generation, ordered: generation != nil,
	}, interrupt)
}

func (p playback) protected() bool { return p.priority || p.ordered }

func (s *state) queueAudio(request playback, interrupt bool) bool {
	if !s.audioGenerationCurrent(request.gsxGeneration) {
		return false
	}
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	if s.ctx.Err() != nil {
		return false
	}
	// A delayed menu readout can reach the queue after its connection closed
	if generation := request.gsxGeneration; generation != nil &&
		(!s.serviceCrew.ready || *generation != s.serviceCrew.generation) {
		return false
	}
	request.priority = interrupt
	if interrupt {
		if s.audioCancel != nil {
			s.audioCancel()
		}
		s.audioQueue = slices.DeleteFunc(s.audioQueue, func(p playback) bool {
			if p.protected() {
				return false
			}
			s.finishPlayback(p)
			return true
		})
		i := 0
		for i < len(s.audioQueue) && s.audioQueue[i].priority {
			i++
		}
		// Keep interrupts in arrival order and place them ahead of preset audio.
		s.audioQueue = slices.Insert(s.audioQueue, i, request)
	} else if len(s.audioQueue) < 16 || request.ordered && request.readout == "" {
		s.audioQueue = append(s.audioQueue, request)
	} else {
		s.traceLevel("WARN", "AUDIO", "Playback skipped because the queue is full")
		s.async(func() { s.log("AUDIO", "Playback queue is full") })
		return false
	}
	select {
	case s.audioWake <- struct{}{}:
	default:
	}
	return true
}

func (s *state) playbackLoop() {
	var missing string
	for s.ctx.Err() == nil {
		s.audioMu.Lock()
		if len(s.audioQueue) == 0 {
			s.audioMu.Unlock()
			select {
			case <-s.audioWake:
			case <-s.ctx.Done():
				return
			}
			continue
		}
		next := s.audioQueue[0]
		s.audioQueue[0] = playback{}
		s.audioQueue = s.audioQueue[1:]
		ctx, cancel := context.WithCancel(s.ctx)
		// Only expose a cancel function for playback that an interrupt may cut short.
		if !next.protected() {
			s.audioCancel = cancel
		}
		// Retirement must also stop GSX audio protected from ordinary interrupts
		if next.gsxGeneration != nil {
			s.audioServiceCancel = cancel
		}
		s.audioMu.Unlock()

		if next.cue != "" && ctx.Err() == nil && s.audioGenerationCurrent(next.gsxGeneration) {
			next.pcm, next.rate, next.crewAccent = s.regionalCue(next)
		}
		if ctx.Err() == nil && s.audioGenerationCurrent(next.gsxGeneration) {
			if next.cue != "" && len(next.pcm) == 0 {
				// Suppress repeated warnings for the same missing cue.
				if missing != next.cue {
					message := "No installed crew recording for " + next.cue
					s.async(func() { s.log("AUDIO", message) })
					s.traceLevel("WARN", "AUDIO", "No installed crew recording matched the cue")
				}
				missing = next.cue
			} else if err := s.output(ctx, next); err != nil && ctx.Err() == nil {
				s.async(func() { s.log("AUDIO", err.Error()) })
				s.traceFailure("AUDIO", "Windows audio playback failed", err)
			}
		}
		cancel()
		s.audioMu.Lock()
		s.audioCancel = nil
		s.audioServiceCancel = nil
		s.finishPlayback(next)
		s.audioMu.Unlock()
	}
}

// Release the standalone reader slot when its playback ends or is discarded
func (s *state) finishPlayback(request playback) {
	if request.readoutStandalone {
		<-s.speaking
	}
}

type serviceCrew struct {
	services   map[string]gsx.RemoteService // UI thread only
	equipment  map[string]*crewEquipment    // UI thread only
	generation uint64                       // audioMu
	ready      bool                         // audioMu
}

// Keep physical reports separate from the last accepted toggle for each crew
type crewEquipment struct {
	reported       gsx.RemoteGPUConnection
	estimate       gsx.RemoteGPUConnection
	spokenRevision uint64
}

const (
	gpuConnectCue    = "gpu-connect"
	gpuDisconnectCue = "gpu-disconnect"
)

// Match the regional pack names to the IDs Couatl uses for the same services
func serviceRecording(id string) string {
	switch key := serviceKey(id); key {
	case "departure":
		return "pushback"
	case "jetways", "operatejetways":
		return "jetway"
	case "operatestairs":
		return "stairs"
	case "refuelling":
		return "refueling"
	case "deicing":
		return "deice"
	default:
		return key
	}
}

// Share equipment history between service triggers and menu-only aliases
func (crew *serviceCrew) equipmentFor(cue string) *crewEquipment {
	// All three start unknown, including on menu-only connections
	if crew.equipment == nil {
		crew.equipment = map[string]*crewEquipment{"gpu": {}, "jetway": {}, "stairs": {}}
	}
	return crew.equipment[cue]
}

// Some builds expose only the elapsed time and running state in statusText
var equipmentTimerLine = regexp.MustCompile(`(?im)^[ \t]*[0-9]+:[0-5][0-9]:[0-5][0-9]\s+(running|paused|stopped)\b`)

// Only explicit attachment reports identify direction, never lifecycle phases
func equipmentReport(service gsx.RemoteService) gsx.RemoteGPUConnection {
	// Structured reports take precedence over display text
	switch {
	case service.Detail.Connected != "":
		return service.Detail.Connected
	case service.ID == "OperateJetways" && service.Detail.Docked != "":
		return service.Detail.Docked
	case service.ID == "OperateStairs" && service.Detail.Deployed != "":
		return service.Detail.Deployed
	}
	// Couatl can append a billing timer below the status line
	for _, text := range []string{service.Detail.Phase, service.StatusText, service.StateText} {
		line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
		// Some status lines include the equipment name before the state
		label := strings.ToLower(strings.TrimSpace(line))
		if name, state, ok := strings.Cut(label, " "); ok && serviceRecording(name) == serviceRecording(service.ID) {
			label = state
		}
		// Exact labels exclude pending actions and negated phrases
		switch label {
		case "connected", "docked", "deployed":
			return gsx.GPUConnected
		case "in position":
			// Stairs can reach the doors before their billing timer resumes
			if service.ID == "OperateStairs" {
				return gsx.GPUConnected
			}
		case "disconnected", "undocked", "retracted":
			return gsx.GPUDisconnected
		}
	}
	// A running timer indicates use even when the operation is available
	if service.Timer != "" {
		return service.Timer
	}
	// Only equipment timers measure attachment, other services bill work
	if match := equipmentTimerLine.FindStringSubmatch(service.StatusText); match != nil && equipmentService(service.ID) {
		// A stopped clock records past use only
		if !strings.EqualFold(match[1], "running") {
			return gsx.GPUDisconnected
		}
		return gsx.GPUConnected
	}
	return gsx.GPUConnectionUnknown
}

// Use the same directional recordings for acknowledgements and native actions
func equipmentCue(cue string, target gsx.RemoteGPUConnection) string {
	// Only a positive target selects the connect recording
	if target == gsx.GPUConnected {
		return cue + "-connect"
	}
	return cue + "-disconnect"
}

// Reply on acceptance, with GPU observations taking priority over estimates
func (s *state) acknowledgeService(prefs config.Values, before gsx.RemoteSnapshot, id string, target gsx.RemoteGPUConnection) {
	current := s.remote.Snapshot()
	if current.Generation != before.Generation || !current.Ready {
		return
	}
	cue := serviceRecording(id)
	// An accepted toggle deserves a reply even if no further patch arrives
	if equipment := s.serviceCrew.equipmentFor(cue); equipment != nil {
		// A report may already be on the socket while its UI update is pending
		if equipment.spokenRevision > before.ServicesRevision {
			return
		}
		prior := equipmentReport(before.Services[id])
		latest := equipmentReport(current.Services[id])
		// A changed report is the result, not the starting point for another toggle
		switch {
		case latest != "" && latest != prior:
			target = latest
		case target == "":
			// Without a live flag, prefer an intervening request to an older report
			prior = cmp.Or(prior, equipment.estimate, equipment.reported)
			target = gsx.GPUConnected
			// An attached unit will be dismissed by the toggle
			if prior == gsx.GPUConnected {
				target = gsx.GPUDisconnected
			}
		}
		equipment.estimate = target
		cue = equipmentCue(cue, target)
	}
	s.queueCue(prefs, cue, false, &before.Generation)
}

// Keep the last known state through sparse updates without guessing a transition
func (equipment *crewEquipment) observe(service, before gsx.RemoteService, revision uint64, baseline bool) bool {
	connection := equipmentReport(service)
	// Missing detail leaves the last observation intact
	if connection == "" {
		return false
	}
	// Repeated status patches can carry unrelated progress changes
	if connection == equipment.reported {
		// A fresh report after a gap supersedes any intervening estimate
		if equipmentReport(before) == "" {
			equipment.estimate = gsx.GPUConnectionUnknown
		}
		return false
	}
	previous := equipment.reported
	equipment.reported = connection
	estimated := equipment.estimate
	equipment.estimate = gsx.GPUConnectionUnknown
	// A reconnect or a confirmation of an accepted action needs no second reply
	if baseline || estimated == connection {
		return false
	}
	// A first report can confirm a new connection as the service begins
	if previous == gsx.GPUConnectionUnknown &&
		(estimated != "" || connection != gsx.GPUConnected || service.State != "performing" || before.State == "performing") {
		return false
	}
	equipment.spokenRevision = revision
	return true
}

// Check the socket state even if the window is still processing older updates
func (s *state) audioGenerationCurrent(generation *uint64) bool {
	if generation == nil || s.remote == nil {
		return true
	}
	current := s.remote.Snapshot()
	return current.Generation == *generation && current.Connected && current.Ready && !current.Restarting
}

// Retire queued and playing audio tied to a previous GSX connection
func (s *state) setAudioGeneration(generation uint64, ready bool) bool {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	crew := &s.serviceCrew
	// A queued window update cannot reactivate a connection retired by the worker
	if generation < crew.generation || generation == crew.generation && ready == crew.ready {
		return false
	}
	crew.generation, crew.ready = generation, ready
	if s.audioServiceCancel != nil {
		s.audioServiceCancel()
	}
	s.audioQueue = slices.DeleteFunc(s.audioQueue, func(request playback) bool {
		if request.gsxGeneration == nil {
			return false
		}
		s.finishPlayback(request)
		return true
	})
	return true
}

// Compare ordered service updates on the window thread, including native actions
func (s *state) observeServices(update gsx.RemoteUpdate) {
	snapshot := update.Snapshot
	ready := snapshot.Connected && snapshot.Ready && !snapshot.Restarting
	if ready && !s.audioGenerationCurrent(&snapshot.Generation) {
		return
	}
	generationChanged := s.setAudioGeneration(snapshot.Generation, ready)
	previous := s.serviceCrew.services
	// Reports belong to one socket, estimates survive until the crew refreshes
	if !ready || generationChanged {
		// Discard the previous session's attachment evidence for every unit
		for _, equipment := range s.serviceCrew.equipment {
			equipment.reported = gsx.GPUConnectionUnknown
			equipment.spokenRevision = 0
		}
	}
	if !ready {
		s.serviceCrew.services = nil
		return
	}
	// Establish a silent baseline if the service array was previously absent
	baseline := generationChanged || update.Baseline || previous == nil
	if !baseline && !update.ServicesChanged {
		return
	}
	s.serviceCrew.services = snapshot.Services
	// A single patch can describe several transitions without a wire order
	for _, id := range slices.Sorted(maps.Keys(snapshot.Services)) {
		service := snapshot.Services[id]
		before := previous[id]
		phase := servicePhase(service)
		// GPU attachment can change while the service stays in the same phase
		cue := serviceRecording(id)
		equipment := s.serviceCrew.equipmentFor(cue)
		if equipment != nil && equipment.observe(service, before, snapshot.ServicesRevision, baseline) {
			s.queueCue(s.cfg, equipmentCue(cue, equipment.reported), false, &snapshot.Generation)
		} else if baseline {
			// Initial service phases are already in progress
			continue
		} else {
			switch phase {
			case "requested", "waiting", "performing", "completing", "completed":
			default:
				continue
			}
			if phase == servicePhase(before) {
				continue
			}
		}
		s.log("GSX", serviceStatus(service))
	}
}

// Waiting takes precedence over the underlying operation phase
func servicePhase(service gsx.RemoteService) string {
	if service.Waiting {
		return "waiting"
	}
	switch service.State {
	case "available", "unavailable", "bypassed", "requested", "performing", "completing", "completed":
		return service.State
	default:
		return "unknown"
	}
}

// Identify services whose physical equipment state matters in the status display
func equipmentService(id string) bool {
	switch serviceRecording(id) {
	case "gpu", "jetway", "stairs":
		return true
	default:
		return false
	}
}

// Format the observed phase and any progress Couatl supplies for a service
func serviceStatus(service gsx.RemoteService) string {
	name := strings.TrimSpace(service.DisplayName)
	if name == "" {
		name = service.ID
	}
	parts := []string{name + " " + servicePhase(service)}
	progress := strings.Join(strings.Fields(service.ProgressText), " ")
	// Some services supply structured progress without a display string
	if progress == "" && service.Progress != nil {
		progress = fmt.Sprintf("%g / %g", service.Progress.Current, service.Progress.Total)
		if unit := strings.TrimSpace(service.Progress.Unit); unit != "" {
			progress += " " + unit
		}
	}
	if progress != "" {
		parts = append(parts, progress)
	}
	status := strings.Join(strings.Fields(service.StatusText), " ")
	if status != "" && !strings.EqualFold(status, progress) {
		parts = append(parts, status)
	}
	if report := equipmentReport(service); equipmentService(service.ID) && report != "" {
		reported := string(report)
		// The live status can already print the reported state with billing details
		if !strings.HasPrefix(strings.ToLower(status)+" ", reported+" ") {
			parts = append(parts, reported)
		}
	} else if equipmentService(service.ID) {
		parts = append(parts, "equipment state unknown")
	}
	return strings.Join(parts, " · ")
}

type crewMute struct {
	sync.Mutex
	active int
	window *muteWindow
	timer  *time.Timer
	until  time.Time
}

type muteWindow struct {
	ready  chan struct{}
	cancel context.CancelFunc
}

// Let the watchdog scan before Couatl can announce the selected action
func (s *state) muteBeforeSelection(ctx context.Context, prefs config.Values) func() {
	if prefs == nil {
		return func() {}
	}
	ready, release := s.muteCrew(ctx, prefs, 20*time.Second)
	// Give a cold watchdog its startup budget before Couatl can speak
	waitForMute(ctx, ready, muteStartupTimeout)
	return release
}

// Hold the watchdog through overlapping commands and audio plus the grace period
func (s *state) muteCrew(ctx context.Context, prefs config.Values, grace time.Duration) (<-chan struct{}, func()) {
	if !config.Get[bool](prefs, "mute_gsx_audio_during_crew_voice") || ctx.Err() != nil {
		return nil, func() {}
	}
	return s.crewMute.hold(s.ctx, grace, s.runMute)
}

// Start the watchdog off the menu and playback paths
func (m *crewMute) hold(ctx context.Context, grace time.Duration, run func(context.Context, func())) (<-chan struct{}, func()) {
	m.Lock()
	defer m.Unlock()
	if ctx.Err() != nil {
		return nil, func() {}
	}
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	if m.window == nil {
		watchCtx, cancel := context.WithCancel(ctx)
		window := &muteWindow{ready: make(chan struct{}), cancel: cancel}
		m.window = window
		go func() {
			defer cancel()
			ready := sync.OnceFunc(func() { close(window.ready) })
			run(watchCtx, ready)
			ready()
			m.Lock()
			defer m.Unlock()
			// A failed watchdog can be retried by the next hold
			if m.window == window {
				m.stop()
			}
		}()
	}
	m.active++
	return m.window.ready, func() {
		m.Lock()
		defer m.Unlock()
		m.active--
		// A playback release must preserve any later command deadline.
		until := time.Now().Add(grace)
		if until.After(m.until) {
			m.until = until
		}
		// Restore audio only after both the active holds and their grace periods end.
		if m.active == 0 && m.window != nil {
			var timer *time.Timer
			timer = time.AfterFunc(time.Until(m.until), func() {
				m.Lock()
				defer m.Unlock()
				// A newer speech window may have replaced this timer while it waited for the lock
				if m.timer == timer {
					m.stop()
				}
			})
			m.timer = timer
		}
	}
}

// The caller holds the mute lock when stopping the watchdog
func (m *crewMute) stop() {
	m.until = time.Time{}
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	if m.window != nil {
		m.window.cancel()
		m.window = nil
	}
}
