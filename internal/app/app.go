// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-gui-org/go-gui/gui"
	"github.com/go-gui-org/go-gui/gui/backend"
	"github.com/ziul510/GSXCommsGo/internal/assets"
	"github.com/ziul510/GSXCommsGo/internal/commands"
	"github.com/ziul510/GSXCommsGo/internal/config"
	"github.com/ziul510/GSXCommsGo/internal/geo"
	"github.com/ziul510/GSXCommsGo/internal/gsx"
	"github.com/ziul510/GSXCommsGo/internal/speech"
)

var (
	bg          = gui.Hex(0x07080a)
	panel       = gui.Hex(0x0e1014)
	card        = gui.Hex(0x13151a)
	elevated    = gui.Hex(0x1a1c22)
	ink         = gui.Hex(0xe8eaee)
	muted       = gui.Hex(0x828995)
	disabledInk = gui.Hex(0x50555f)
	accent      = gui.Hex(0x39a4e3)
	accentHover = gui.Hex(0x60b8ec)
	terminal    = gui.Hex(0x050608)
	terminalInk = gui.Hex(0xc4c8d0)
	green       = gui.Hex(0x22d36a)
	red         = gui.Hex(0xff4d6a)
	orange      = gui.Hex(0xf97316)
)

// UI state stays on the window thread Workers communicate through queues and callbacks
type state struct {
	audioQueue                                       []playback
	audioWake                                        chan struct{}
	clipCache                                        []cachedClip
	audioMu                                          sync.Mutex
	audioCancel                                      context.CancelFunc
	audioServiceCancel                               context.CancelFunc
	crewMute                                         crewMute
	saves                                            chan *saveRequest
	pendingSave                                      *saveRequest
	saved                                            chan struct{}
	debug                                            chan debugEvent
	debugEnabled                                     atomic.Bool
	logSecret                                        *regexp.Regexp
	location                                         atomic.Pointer[geo.Position]
	accentsDir, crewVoice                            string
	reader                                           *speech.Worker
	speaking                                         chan struct{}
	pttHeld, processing, savingKey, settingUpMistral bool
	recording                                        context.CancelFunc
	recognizer                                       *speech.Worker
	sttMu                                            sync.Mutex
	speechReady                                      bool
	speechStatus                                     string
	speechLoading                                    string
	speechLoadCancel                                 context.CancelFunc
	speechGeneration                                 uint64
	speechAttempted                                  map[string]bool
	speechChanged                                    func(string)
	presetReadoutChanged                             func()
	dir                                              string
	cfg                                              config.Values
	host                                             *gui.App
	main                                             *gui.Window
	tray                                             *gui.SystemTrayHandle
	dialogs                                          map[uint64]dialogWindow
	dialogID                                         uint64
	icon                                             []byte
	ctx                                              context.Context
	cancel                                           context.CancelFunc
	remote                                           couatlCommands
	jobs, answers                                    chan remoteJob
	presetWaiting                                    atomic.Bool
	actions                                          menuActions
	done                                             chan struct{}
	lines                                            []string
	input                                            string
	ptt                                              string
	connected, ready, busy, overlay                  bool
	live                                             gsx.RemoteSnapshot
	promptText                                       string
	promptSent                                       uint64
	lastConnect                                      time.Time
	serviceCrew                                      serviceCrew
	telemetryOnline                                  atomic.Bool
	groundSpeed                                      atomic.Pointer[speedReading]
	pttAltitude                                      atomic.Pointer[float64]
	policy                                           atomic.Pointer[transmissionPolicy]

	vocabulary               commands.Loader
	settingsOpen, accentOpen bool
	binding                  func(config.Binding)
	hidPaths                 map[string][]string
	heldHIDPath              string
	heldHIDButton            int
}

func Run(dir string) {
	initErr := config.InitializeSettings(dir)
	settings, err := config.Load(dir)
	icon, _ := assets.Files.ReadFile("app.png")
	archives := assetDir("Accents")
	theme := gui.ThemeDark
	theme.ColorBackground = bg
	theme.ColorPanel = panel
	theme.ColorAccent = accent
	gui.SetTheme(theme)
	if !config.Get[bool](settings, "accent_setup_complete") {
		if restoreAccentSetup(filepath.Join(dir, "Accents"), settings) {
			err = errors.Join(err, config.Save(dir, settings))
		} else {
			settings = runFirstAccentSetup(dir, archives, settings, icon)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	remote := gsx.NewRemote()
	s := &state{remote: remote, dir: dir, cfg: settings, icon: icon, host: gui.NewApp(), ctx: ctx, cancel: cancel, jobs: make(chan remoteJob, 16), answers: make(chan remoteJob, 16), done: make(chan struct{}), ptt: "Idle"}
	s.accentsDir = archives
	s.crewVoice = []string{"female", "male"}[rand.IntN(2)]
	// Use separate native workers for input transcription and menu readout
	s.recognizer = speech.NewWorker("sherpa")
	s.speechAttempted = make(map[string]bool)
	s.reader = speech.NewWorker("kokoro")
	s.speaking = make(chan struct{}, 1)
	s.audioWake = make(chan struct{}, 1)
	// Keep all local audio on one playback loop so it can share the mute watchdog
	go s.playbackLoop()
	defer s.reader.Reset()
	// Start checking for a Couatl mute left by an earlier process
	go s.restoreMute(ctx)
	defer s.recognizer.Reset()
	// Closing a settings dialog should leave the main application running
	s.host.ExitMode = gui.ExitOnMainClose
	s.saves = make(chan *saveRequest, 16)
	s.saved = make(chan struct{})
	s.debug = make(chan debugEvent, 128)
	go s.settingsWriter()
	go s.debugWriter(startDebugTerminal)
	key, _ := config.ReadKey()
	s.setLogSecret(key)
	s.setDebug(config.Get[bool](s.cfg, "debug_mode"))
	s.log("SYS", "Standby for sim connection")
	if initErr != nil {
		s.traceFailure("SYS", "Settings initialization failed", initErr)
		s.log("ERR", initErr.Error())
	}
	if err != nil {
		s.traceFailure("SYS", "Settings load or migration reported a problem", err)
		s.log("SYS", err.Error())
	}
	// Check that recordings for the configured packs are available on startup
	if err := installAccentPacks(ctx, archives, filepath.Join(dir, "Accents"), config.Get[[]string](settings, "installed_packs")); err != nil {
		s.traceFailure("AUDIO", "Accent pack check failed", err)
		s.log("ERR", err.Error())
	}
	var stopDialogHook func()
	w := gui.NewWindow(gui.WindowCfg{
		Title: "GSXComms", Width: 420, Height: 680, MinWidth: 380, MinHeight: 560, State: s, IconPNG: icon,
		OnInit: func(w *gui.Window) {
			s.main = w
			w.SetView(mainView)
			// Start background work after the main window can accept UI callbacks
			go s.simulator(remote)
			s.prepareSpeech(true, false)
			s.configureTray()
			s.setTopmost()
			stopDialogHook = installDialogWindowHook()
			// Load the active PTT key before the keyboard hook starts listening
			captureKey.Store(bindingKey(config.Get[config.Binding](s.cfg, "ptt_bind")))
			go listenKeyboard(ctx, s.keyboardEvent)
			go s.pollController(ctx)
			go s.listenHID(ctx)
			if config.Get[bool](s.cfg, "start_minimized") {
				// Only hide the window if there is a tray icon to bring it back
				if s.tray != nil {
					w.Hide()
				}
			}
			if config.Get[bool](s.cfg, "auto_connect_sim") {
				s.toggleConnect()
			}
		},
		OnEvent:        s.mainWindowEvent,
		OnCloseRequest: func(w *gui.Window) { s.quit() },
	})
	// Request a dark caption before the backend shows the window
	w.TitlebarDark(true)
	// Keep the native dialog hook scoped to the main window's event loop
	defer func() {
		if stopDialogHook != nil {
			stopDialogHook()
		}
	}()
	backend.RunApp(s.host, w)
	// Give queued settings writes time to finish after the UI closes
	close(s.saves)
	select {
	case <-s.saved:
	case <-time.After(2 * time.Second):
	}
	cancel()
	s.crewMute.Lock()
	s.crewMute.stop()
	s.crewMute.Unlock()
	// The Couatl worker may still be closing its own unchanged page
	if s.main != nil {
		select {
		case <-s.done:
		case <-time.After(2500 * time.Millisecond):
		}
	}
}

func runFirstAccentSetup(dir, archives string, prefs config.Values, icon []byte) config.Values {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := firstAccentWindow(ctx, dir, archives, prefs, func(saved config.Values) {
		prefs = saved
	})
	cfg.IconPNG = icon
	w := gui.NewWindow(cfg)
	w.TitlebarDark(true)
	// Run the first-launch wizard before the main window starts reading preferences.
	backend.RunApp(gui.NewApp(), w)
	return prefs
}

func firstAccentWindow(ctx context.Context, dir, archives string, prefs config.Values, onSaved func(config.Values)) gui.WindowCfg {
	recordings := filepath.Join(dir, "Accents")
	var saved config.Values
	view, busy := accentSetupView(ctx, archives, recordings, prefs, func(enabled []string, fallback string, then func(error)) {
		saved = accentPreferences(prefs.Copy(), enabled, fallback)
		// Write the wizard's selection off the window thread so Continue stays responsive.
		go func() { then(config.Save(dir, saved)) }()
	}, func(w *gui.Window) {
		onSaved(saved)
		w.Close()
	})
	cfg := accentWindow()
	cfg.OnInit = func(w *gui.Window) {
		w.SetView(view)
	}
	cfg.OnCloseRequest = func(w *gui.Window) {
		// Keep the wizard open until the install or settings write finishes
		if !busy() {
			w.Close()
		}
	}
	return cfg
}

// Cancel background work before closing the main window and dropping its tray actions
func (s *state) quit() {
	// The main window and tray must respect the same work as the dialogs
	if s.speechDownloading() || s.dialogsBusy() {
		return
	}
	s.cancel()
	if s.tray != nil {
		s.host.RemoveSystemTray(s.tray)
		s.tray = nil
	}
	s.main.Close()
}

func (s *state) configureTray() {
	// Disabling the tray option also removes an icon created by an earlier save
	if !config.Get[bool](s.cfg, "minimize_to_tray") {
		if s.tray != nil {
			s.host.RemoveSystemTray(s.tray)
			s.tray = nil
		}
		return
	}
	if s.tray != nil {
		return
	}
	tray, err := s.host.SetSystemTray(gui.SystemTrayCfg{
		Tooltip: "GSXComms", IconPNG: s.icon,
		Menu: []gui.NativeMenuItemCfg{{ID: "show", Text: "Show"}, {ID: "quit", Text: "Quit"}},
		// Tray callbacks queue their window changes on the UI thread
		OnAction: func(id string) {
			s.main.QueueCommand(func(w *gui.Window) {
				switch id {
				case "", "show":
					w.Show()
					w.Restore()
					focusWindow("GSXComms")
				case "quit":
					s.quit()
				}
			})
		},
	})
	if err != nil {
		s.log("SYS", "Tray is unavailable")
		return
	}
	s.tray = tray
}

func (s *state) mainWindowEvent(e *gui.Event, w *gui.Window) {
	// On Windows the GUI framework reports minimization as occlusion
	if e.Type != gui.EventVisibilityChanged || !w.IsOccluded() {
		return
	}
	// Hide after Windows finishes handling the minimize message
	w.QueueCommand(func(w *gui.Window) {
		if s.tray == nil || !w.IsOccluded() || !w.IsVisible() {
			return
		}
		// Leave dialogs visible if closing them would interrupt their work
		if !s.dialogsBusy() {
			for _, dialog := range s.dialogs {
				dialog.close()
			}
		}
		w.Hide()
	})
}

func (s *state) setLogSecret(key string) {
	if key == "" {
		s.logSecret = nil
	} else {
		// Match the key literally even if it contains regex punctuation or changes case in an error.
		s.logSecret = regexp.MustCompile("(?i)" + regexp.QuoteMeta(key))
	}
}

func (s *state) log(sender, message string) {
	if s.logSecret != nil {
		message = s.logSecret.ReplaceAllString(message, "[redacted]")
	}
	// Keep conversation rows in the window
	for _, line := range strings.Split(strings.TrimSpace(message), "\n") {
		if line != "" {
			s.lines = append(s.lines, fmt.Sprintf("[%s]: %s", sender, line))
		}
	}
	// Bound the text sent to the conversation view on each redraw
	if len(s.lines) > 1000 {
		s.lines = s.lines[len(s.lines)-1000:]
	}
	if s.main != nil && !s.overlay && s.live.Prompt == nil {
		// Scroll after the UI has a chance to lay out the appended text
		s.main.QueueCommand(func(w *gui.Window) {
			if !s.overlay && s.live.Prompt == nil {
				w.ScrollVerticalToPct("conversation", 1)
			}
		})
	}
}

func (s *state) async(f func()) {
	// Background work hands state changes back to the UI thread here
	s.main.QueueCommand(func(w *gui.Window) {
		if s.ctx.Err() == nil {
			f()
			w.InvalidateLayout()
		}
	})
}

// Poll flight telemetry independently of the Couatl connection
func (s *state) pollSimulator(ctx context.Context, sim telemetry) {
	defer func() {
		s.telemetryOnline.Store(false)
		s.groundSpeed.Store(nil)
		s.pttAltitude.Store(nil)
		s.location.Store(nil)
		_ = sim.Close()
		if ctx.Err() == nil {
			s.async(func() {
				s.connected = false
				s.log("SYS", "Disconnected from SimConnect")
				if s.debugEnabled.Load() {
					go s.traceLocation(s.cfg, nil)
				}
			})
		}
	}()
	ticker := time.NewTicker(600 * time.Millisecond)
	defer ticker.Stop()
	var lastGeoPoll time.Time
	var geoLat, geoLon float64
	var high, fast bool
	var hadSpeed, speedAvailable bool
	for ctx.Err() == nil {
		statusCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		speed, err := sim.GroundSpeed(statusCtx)
		cancel()
		if errors.Is(err, gsx.ErrSimDisconnected) {
			s.traceFailure("SIM", "SimConnect telemetry disconnected", err)
			return
		}
		if err == nil {
			s.groundSpeed.Store(&speedReading{speed, time.Now()})
		} else {
			s.groundSpeed.Store(nil)
		}
		if available := err == nil; !hadSpeed || available != speedAvailable {
			if available {
				s.trace("SIM", "Ground speed available")
			} else {
				s.traceLevel("WARN", "SIM", "Ground speed unavailable")
			}
			hadSpeed, speedAvailable = true, available
		}
		altCtx, stop := context.WithTimeout(ctx, 420*time.Millisecond)
		altitude, altErr := sim.Altitude(altCtx)
		stop()
		if errors.Is(altErr, gsx.ErrSimDisconnected) {
			return
		}
		recovered, descended := err == nil && fast && speed <= 50, altErr == nil && high && altitude <= 10000
		if err == nil {
			fast = speed > 50
		}
		if altErr == nil {
			above := altitude > 10000
			if above && !high {
				s.async(func() { s.log("SYS", "Cruise: crew will refresh on descent") })
			}
			high = above
			s.pttAltitude.Store(&altitude)
		} else {
			s.pttAltitude.Store(nil)
		}
		s.async(func() {
			if recovered || descended {
				s.randomizeVoice()
				s.log("SYS", "Crew refreshed")
			}
		})
		if recovered || descended {
			lastGeoPoll = time.Time{}
			s.location.Store(nil)
		}
		interval, movement := 5*time.Second, 0.001
		// A local crew changes less often in flight than while taxiing
		if altitude > 3000 || speed > 80 {
			interval, movement = 30*time.Second, 0.02
		}
		if time.Since(lastGeoPoll) >= interval {
			lastGeoPoll = time.Now()
			geoCtx, stop := context.WithTimeout(ctx, 850*time.Millisecond)
			lat, lon, err := sim.Location(geoCtx)
			stop()
			if errors.Is(err, gsx.ErrSimDisconnected) {
				return
			}
			if err == nil && (s.location.Load() == nil || math.Abs(lat-geoLat) > movement || math.Abs(lon-geoLon) > movement) {
				if pos, err := geo.Nearest(lat, lon); err == nil {
					geoLat, geoLon = lat, lon
					previous := s.location.Swap(&pos)
					if s.debugEnabled.Load() && (previous == nil || *previous != pos) {
						s.async(func() { go s.traceLocation(s.cfg, &pos) })
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type telemetry interface {
	GroundSpeed(context.Context) (float64, error)
	Altitude(context.Context) (float64, error)
	Location(context.Context) (float64, float64, error)
	Close() error
}

// Manual and automatic attempts share the same cooldown
func (s *state) retryConnection() {
	if config.Get[bool](s.cfg, "auto_connect_sim") && time.Since(s.lastConnect) >= 15*time.Second {
		s.toggleConnect()
	}
}

// Connect the flight telemetry helper without interrupting Couatl jobs
func (s *state) toggleConnect() {
	if s.busy || s.connected {
		return
	}
	s.lastConnect = time.Now()
	s.busy = true
	go func() {
		start := time.Now()
		s.trace("SIM", "Connecting to SimConnect")
		sim, err := gsx.ConnectTelemetry(s.ctx)
		elapsed := time.Since(start).Round(time.Millisecond)
		if err != nil {
			s.traceFailure("SIM", fmt.Sprintf("SimConnect handshake failed after %s", elapsed), err)
			s.async(func() { s.busy = false; s.log("ERR", err.Error()) })
			return
		}
		s.telemetryOnline.Store(true)
		s.trace("SIM", fmt.Sprintf("SimConnect handshake completed in %s", elapsed))
		s.async(func() {
			s.busy = false
			s.connected = true
			s.log("SYS", "Connected to SimConnect")
		})
		s.pollSimulator(s.ctx, sim)
	}()
}

const speedFreshness = 2 * time.Second

type speedReading struct {
	knots float64
	at    time.Time
}

type transmissionPolicy struct {
	simulation, ignoreSpeed, speechReady bool
}

func (s *state) publishTransmissionPolicy() {
	// Publish these settings together so the simulator loop reads one consistent snapshot.
	s.policy.Store(&transmissionPolicy{
		simulation:  config.Get[bool](s.cfg, "simulation_mode"),
		ignoreSpeed: config.Get[bool](s.cfg, "ignore_speed_restriction"),
		speechReady: s.speechReady,
	})
}

func (r *speedReading) fresh() bool {
	return r != nil && time.Since(r.at) <= speedFreshness
}

func (s *state) speedBlock(simulation, ignoreSpeed bool) string {
	if simulation || ignoreSpeed {
		return ""
	}
	if speed := s.groundSpeed.Load(); speed.fresh() {
		if speed.knots > 50 {
			return "Taxi speed too high for transmission"
		}
		return ""
	}
	// Treat stale telemetry like a missing reading because the aircraft could have sped up.
	return "Taxi speed unavailable for transmission"
}

func (s *state) loadVocabulary() commands.Vocabulary {
	vocab, warning := s.vocabulary.Load(s.dir)
	// Report a broken vocabulary override while routing continues with the last valid rules.
	if warning != "" {
		s.traceLevel("WARN", "CMD", "Could not load words.json. Using last valid vocabulary")
		s.async(func() {
			s.log("ERR", warning)
			s.main.Toast(gui.ToastCfg{Title: warning})
		})
	}
	return vocab
}
