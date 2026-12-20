package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/tertiumorganum1/murrly/internal/a11ysetup"
	"github.com/tertiumorganum1/murrly/internal/app"
	"github.com/tertiumorganum1/murrly/internal/autostart"
	"github.com/tertiumorganum1/murrly/internal/clipboard"
	"github.com/tertiumorganum1/murrly/internal/config"
	"github.com/tertiumorganum1/murrly/internal/crossjudge"
	"github.com/tertiumorganum1/murrly/internal/dockmenu"
	"github.com/tertiumorganum1/murrly/internal/gigaam"
	"github.com/tertiumorganum1/murrly/internal/gpucheck"
	"github.com/tertiumorganum1/murrly/internal/hotkey"
	"github.com/tertiumorganum1/murrly/internal/inserter"
	"github.com/tertiumorganum1/murrly/internal/logfile"
	"github.com/tertiumorganum1/murrly/internal/macospermissions"
	"github.com/tertiumorganum1/murrly/internal/menuactions"
	"github.com/tertiumorganum1/murrly/internal/modelinfo"
	"github.com/tertiumorganum1/murrly/internal/multiinfer"
	"github.com/tertiumorganum1/murrly/internal/overlay"
	"github.com/tertiumorganum1/murrly/internal/parakeet"
	"github.com/tertiumorganum1/murrly/internal/paster"
	"github.com/tertiumorganum1/murrly/internal/paths"
	"github.com/tertiumorganum1/murrly/internal/picker"
	"github.com/tertiumorganum1/murrly/internal/recorder"
	"github.com/tertiumorganum1/murrly/internal/ruprofane"
	"github.com/tertiumorganum1/murrly/internal/sttserver"
	"github.com/tertiumorganum1/murrly/internal/transcriber"
	"github.com/tertiumorganum1/murrly/internal/transcripthistory"
	"github.com/tertiumorganum1/murrly/internal/tray"
	// internal/uicontext is wired on LINUX only (see uicontext_glue.go):
	// AT-SPI reads Electron / Chromium / Qt / GTK fields fine there once
	// the per-toolkit prerequisites are on (the tray's "Контекстная
	// вставка" item applies them). The macOS AX path stays unwired — it
	// reliably returns no-focused for Electron targets (VS Code chat,
	// Slack, …), which is where Murrly is used the most; enabling it for
	// the remaining 30% would only confuse the behaviour ("works here,
	// silently no-ops there"). See conversation 2026-05-23.
)

// iconFS and iconDir are provided by icons_linux.go / icons_darwin.go —
// the tray pack is different per platform (Linux gets the colored cat,
// macOS keeps the menu-bar-style monochrome silhouettes everyone else
// uses up there).

// releaseModel hands the loaded Whisper model back to the GPU driver. main
// replaces it with the real teardown as soon as an engine exists; before that
// it is a no-op. It lives at package scope so the log.Fatal paths — which skip
// every defer — can still free the device buffers before the process dies.
var releaseModel = func() {}

func main() {
	closeLog := setupLogging()
	defer closeLog()

	// A second Murrly fighting for the same GPU is the usual cause of an
	// out-of-VRAM abort at model load (which itself can leak a CUDA
	// context). Terminate any prior instance FIRST and wait for its clean
	// teardown, so this one loads into the freed memory.
	terminateOtherInstances()

	setupMetalResources()

	cfgPath, err := config.DefaultPath()
	if err != nil {
		log.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	// Apply the persisted profanity-filter state before anything can display
	// or insert text; the tray toggle flips it live afterwards.
	ruprofane.SetEnabled(cfg.Output.ProfanityFilter)
	ruprofane.SetRemoveMode(cfg.Output.ProfanityRemove)

	if !macospermissions.EnsureAccessibility() {
		// First-launch prompt. macOS only shows the system alert once
		// per TCC state — for a real user this is a single dialog they
		// either accept or dismiss. During development the cdhash
		// changes on every rebuild and install-mac.sh resets TCC, so
		// the prompt fires repeatedly; if many invisibly stack up,
		// `killall UserNotificationCenter` clears them.
		log.Printf("accessibility: not granted yet — paste will not work until you enable Murrly in System Settings → Privacy & Security → Accessibility")
	}
	if err := recorder.InitPortAudio(); err != nil {
		log.Fatalf("portaudio: %v", err)
	}
	defer recorder.TerminatePortAudio()
	// Pin the capture device by name when [audio] device is set; empty (the
	// default) keeps the OS default input — so a change of the system default
	// is the only thing that switches the mic.
	recorder.SetInputDevice(cfg.Audio.Device)

	// Surface the mic permission prompt right at startup by momentarily
	// opening (and immediately closing) a default input stream. Only
	// stream.Start() reliably triggers the macOS TCC dialog — bare
	// AudioUnitInitialize or AVCaptureDevice.requestAccess can both be
	// silent in this app shape, so we go through the same PortAudio
	// path the real record code uses. On Linux this is a harmless
	// noop-ish open/close.
	if err := recorder.Probe(); err != nil {
		log.Printf("mic probe: %v", err)
	}

	userWantsGPU := cfg.Whisper.Device != config.DeviceCPU
	startParakeet := cfg.Whisper.Model == modelinfo.Parakeet && parakeet.Present()
	startGigaAM := modelinfo.IsGigaAM(cfg.Whisper.Model) && gigaam.Present(cfg.Whisper.Model)
	preferCheckPath := cfg.Whisper.ModelPath
	if startGigaAM {
		if gp, gerr := gigaam.FilePath(cfg.Whisper.Model); gerr == nil {
			preferCheckPath = gp
		}
	}
	whisperBootCfg := cfg.Whisper
	if startParakeet || startGigaAM {
		whisperBootCfg.Device = config.DeviceCPU
		if p := whisperFallbackPath(); p != "" {
			whisperBootCfg.ModelPath = p
		}
	}

	// Choose the card BEFORE anything touches CUDA - the driver reads
	// CUDA_VISIBLE_DEVICES once, at initialisation.
	gpucheck.PreferDevice(cfg.Whisper.PreferredGPU, preferCheckPath)

	// Where the weights go is decided before anything is loaded - see
	// chooseBackend. A hopeless GPU load is not attempted at all; we start on
	// the CPU instead, slowly but alive.
	useGPU, modelPath := chooseBackend(whisperBootCfg)
	// The model the GPU side runs, which is not always the one loaded now: a
	// CPU start is steered to the quantized file. Follows the model picker, so
	// switching back to the card returns to what the user chose.
	gpuModelPath := whisperBootCfg.ModelPath
	trCfg := transcriber.Config{
		ModelPath:     modelPath,
		Language:      cfg.Whisper.Language,
		BeamSize:      cfg.Whisper.BeamSize,
		BeamAdaptive:  cfg.Whisper.BeamAdaptive,
		InitialPrompt: cfg.Whisper.InitialPrompt,
		UseGPU:        useGPU,
	}

	// Always build multiRunner on Linux when MultiInferenceCount > 1 so switching
	// from GigaAM/Parakeet back to GPU Whisper has multi-inference ready.
	configuredCount := cfg.Whisper.MultiInferenceCount
	inferenceCount := configuredCount
	if !useGPU && inferenceCount > 1 {
		log.Printf("cpu: множественное распознавание для фонового whisper поставлено на 1 проход (было %d)", inferenceCount)
		inferenceCount = 1
	}

	var loader *transcriberLoader
	var multiRunner *multiinfer.Runner
	scoreMode := multiinfer.ParseScoreMode(cfg.Whisper.ScoringMode)
	if configuredCount > 1 {
		multiRunner, err = multiinfer.New(trCfg, inferenceCount, scoreMode)
		if err != nil {
			log.Fatalf("multi-inference: %v", err)
		}
		log.Printf("multi-inference: %d sequential variants per recording (model %s, scoring %s)", inferenceCount, cfg.Whisper.Model, scoreMode)
	} else {
		tr, terr := transcriber.New(trCfg)
		if terr != nil {
			log.Fatalf("transcriber: %v", terr)
		}
		loader = newTranscriberLoader(tr, cfg.Whisper, trCfg)
	}

	// The engine switch is what the app actually talks to. The Whisper engine
	// built above stays live underneath it whichever recogniser is selected, so
	// coming back from Parakeet is a menu click and not a model load.
	eng := &engineSwitch{}
	if multiRunner != nil {
		ma := &multiAdapter{r: multiRunner}
		eng.whisper, eng.multi = ma, ma
	} else {
		eng.whisper = loader
	}
	if startParakeet {
		p, perr := parakeet.New(0)
		if perr != nil {
			log.Printf("parakeet: %v - остаёмся на whisper", perr)
			startParakeet = false
		} else {
			eng.UseParakeet(p)
		}
	} else if startGigaAM {
		gigaGPU := userWantsGPU
		if gigaGPU {
			if gp, gerr := gigaam.FilePath(cfg.Whisper.Model); gerr == nil {
				if verr := gpucheck.EnsureFree(gp); verr != nil {
					log.Printf("gigaam gpucheck: %v - старт на процессоре", verr)
					gigaGPU = false
				}
			}
		}
		g, gerr := gigaam.New(cfg.Whisper.Model, gigaGPU)
		if gerr != nil {
			log.Printf("gigaam: %v - остаёмся на whisper", gerr)
			startGigaAM = false
		} else {
			eng.UseGigaAM(g)
		}
	}

	// Optional local HTTP endpoint ([server] listen): other programs transcribe
	// through the same engine switch, so they get the model picked in the tray
	// and the same filtering, and the engines' inference locks queue them with
	// F12 dictations. The profanity filter follows the tray toggle here too.
	if cfg.Server.Listen != "" {
		if _, serr := sttserver.Start(cfg.Server.Listen, eng, ruprofane.Filter); serr != nil {
			log.Printf("sttserver: не запущен на %s: %v", cfg.Server.Listen, serr)
		}
	}

	// Releasing the model is whisper_free, which tears down the ggml-CUDA (or
	// Metal) backend and gives the device buffers back — ~2.5 GB for
	// large-v3-turbo at beam_size=8. Both engines close under their own
	// inference lock, so this blocks until an in-flight transcription has
	// finished: the process must never reach exit() with whisper_full still
	// running on the GPU.
	//
	// Skipping it is not merely untidy. The buffers would then be reclaimed
	// only by the kernel tearing down our /dev/nvidia* fds on process death,
	// and an exit that lands mid-cudaMalloc leaves the driver holding an
	// allocation it never gives back — nvidia-smi shows the VRAM charged to a
	// PID that no longer exists and only a reboot clears it. Same reasoning as
	// terminateOtherInstances, applied to our own shutdown.
	//
	// Idempotent: the fatal paths and the normal shutdown at the end of main
	// both go through it.
	var releaseOnce sync.Once
	releaseModel = func() {
		releaseOnce.Do(func() {
			if g := eng.UseGigaAM(nil); g != nil {
				_ = g.Close()
			}
			if p := eng.UseParakeet(nil); p != nil {
				_ = p.Close()
			}
			var cerr error
			switch {
			case multiRunner != nil:
				cerr = multiRunner.Close()
			case loader != nil:
				cerr = loader.Close()
			default:
				return
			}
			if cerr != nil {
				log.Printf("shutdown: release model: %v", cerr)
				return
			}
			log.Printf("shutdown: model released, GPU buffers freed")
		})
	}
	// Covers a panic in this goroutine, plus any early return added here
	// later. The sync.Once means it cannot double-fire with the explicit call
	// at the end of main.
	defer releaseModel()

	var handOverToParakeet func() error
	var handOverToGigaAM func(name string) error
	var handBackToWhisper func(name string) error

	// switchModel / reloadConfig route the model-picker and reload-config
	// menu actions to whichever engine is active.
	switchModel := func(name string) error {
		if name == modelinfo.Parakeet {
			return handOverToParakeet()
		}
		if modelinfo.IsGigaAM(name) {
			return handOverToGigaAM(name)
		}
		return handBackToWhisper(name)
	}
	reloadConfig := func() error {
		newCfg, lerr := config.Load(cfgPath)
		if lerr != nil {
			return lerr
		}
		if newCfg.Whisper.Model == modelinfo.Parakeet {
			return handOverToParakeet()
		}
		if modelinfo.IsGigaAM(newCfg.Whisper.Model) {
			userWantsGPU = newCfg.Whisper.Device != config.DeviceCPU
			return handOverToGigaAM(newCfg.Whisper.Model)
		}
		if multiRunner != nil {
			// device= is re-read with the rest of the file, and the VRAM
			// check runs again: a hand edit is the one place the user can
			// move inference to the processor without the tray.
			newGPU, newPath := chooseBackend(newCfg.Whisper)
			if err := multiRunner.ReloadConfig(transcriber.Config{
				ModelPath:     newPath,
				Language:      newCfg.Whisper.Language,
				BeamSize:      newCfg.Whisper.BeamSize,
				BeamAdaptive:  newCfg.Whisper.BeamAdaptive,
				InitialPrompt: newCfg.Whisper.InitialPrompt,
				UseGPU:        newGPU,
			}); err != nil {
				return err
			}
			n := newCfg.Whisper.MultiInferenceCount
			if !newGPU {
				n = 1
			}
			multiRunner.SetCount(n)
			gpuModelPath = newCfg.Whisper.ModelPath
			return nil
		}
		if err := loader.ReloadConfig(cfgPath); err != nil {
			return err
		}
		// Keep the GPU-side model in step with the file the user just edited,
		// so a later switch back to the card goes to what it now names.
		if newCfg, lerr := config.Load(cfgPath); lerr == nil {
			gpuModelPath = newCfg.Whisper.ModelPath
		}
		return nil
	}

	cb := clipboard.New()

	icons := map[tray.State][]byte{
		tray.StateIdle:         mustReadIcon("idle_44" + iconExt),
		tray.StateRecording:    mustReadIcon("recording_44" + iconExt),
		tray.StateTranscribing: mustReadIcon("transcribing_44" + iconExt),
		tray.StateError:        mustReadIcon("error_44" + iconExt),
	}

	ctx, cancel := context.WithCancel(context.Background())
	history := transcripthistory.New(cfg.Output.RecentTranscripts)

	// Filter the model picker to only models actually downloaded — if
	// the user has just one, the submenu is hidden entirely (nothing to
	// pick). Bootstrap with MODELS=all populates all three.
	presentModelNames, presentModelLabels := presentModels()

	// events drives the App state machine. Declared early so the
	// menu callbacks (OnReprocess in particular) can send into it.
	// The hotkey goroutine below pumps EventKeyDown/Up into the same
	// channel.
	events := make(chan app.Event, 8)

	var t *tray.Tray
	var a *app.App
	actions := &menuactions.Actions{
		OnCopyTranscript: func(index int) {
			text, ok := history.Get(index)
			if !ok {
				return
			}
			// History keeps the uncensored original; censor on the way out
			// when the filter is on (no-op when off), matching insertion.
			if err := cb.Set(ruprofane.Filter(text)); err != nil {
				log.Printf("copy transcript %d: %v", index, err)
			}
		},
		RecentCount: cfg.Output.RecentTranscripts,
		OnPickModel: func(index int) {
			if index < 0 || index >= len(presentModelNames) {
				return
			}
			name := presentModelNames[index]
			if err := switchModel(name); err != nil {
				log.Printf("model pick: %v", err)
				return
			}
			if err := persistModelChoice(cfgPath, cfg, name); err != nil {
				log.Printf("model pick: persist config: %v", err)
			}
			cfg.Whisper.Model = name
			cfg.Whisper.ModelPath = ""
			dockmenu.SetActiveModel(index)
			t.SetActiveModel(index)
		},
		ModelLabels:      presentModelLabels,
		ActiveModelIndex: indexOf(presentModelNames, cfg.Whisper.Model),
		OnReloadConfig: func() {
			if err := reloadConfig(); err != nil {
				log.Printf("reload config: %v", err)
			}
		},
		OnOpenConfig: func() { openPath(cfgPath) },
		OnOpenLog: func() {
			if p, err := logfile.DefaultPath(logAppName()); err == nil {
				openPath(p)
			} else {
				log.Printf("open log: %v", err)
			}
		},
		OnReprocess: func() {
			// Non-blocking: if the channel is full (very unusual —
			// it's buffered to 8 events) we drop the click rather
			// than stall the menu thread. App.handle ignores
			// EventReprocess unless state is Idle/Error, so
			// click-while-busy is naturally a no-op.
			select {
			case events <- app.EventReprocess:
			default:
				log.Printf("reprocess: event channel full, ignored")
			}
		},
		IsAutostartOn: autostart.Enabled,
		OnToggleAutostart: func() bool {
			if autostart.Enabled() {
				if err := autostart.Disable(); err != nil {
					log.Printf("autostart disable: %v", err)
				}
			} else {
				if err := autostart.Enable(); err != nil {
					log.Printf("autostart enable: %v", err)
				}
			}
			newState := autostart.Enabled()
			// Tray uses the return value to update its own checkmark; the
			// dock menu has its own NSMenuItem state, sync it here.
			dockmenu.SetAutostart(newState)
			return newState
		},
		IsPadSilenceOn: func() bool {
			if a == nil {
				return cfg.Whisper.PadSilence
			}
			return a.PadSilenceOn()
		},
		OnTogglePadSilence: func() bool {
			newState := !a.PadSilenceOn()
			a.SetPadSilence(newState)
			if err := persistPadSilence(cfgPath, cfg, newState); err != nil {
				log.Printf("pad-silence persist: %v", err)
			}
			cfg.Whisper.PadSilence = newState
			return newState
		},
		IsDirectInsert: func() bool { return cfg.Output.InsertMode != config.InsertClipboard },
		IsProfanityOn:  ruprofane.Enabled,
		OnToggleProfanity: func() bool {
			newState := !ruprofane.Enabled()
			ruprofane.SetEnabled(newState)
			if err := persistProfanityFilter(cfgPath, cfg, newState); err != nil {
				log.Printf("profanity-filter persist: %v", err)
			}
			cfg.Output.ProfanityFilter = newState
			return newState
		},
		IsProfanityRemove: ruprofane.RemoveMode,
		OnToggleProfanityRemove: func() bool {
			newState := !ruprofane.RemoveMode()
			ruprofane.SetRemoveMode(newState)
			if err := persistProfanityRemove(cfgPath, cfg, newState); err != nil {
				log.Printf("profanity-remove persist: %v", err)
			}
			cfg.Output.ProfanityRemove = newState
			return newState
		},
		OnQuit: func() { cancel(); t.Quit() },
	}
	if privacyPanesSupported() {
		actions.OnOpenMicSettings = func() {
			// When the user has not yet answered the prompt, the right
			// UX is to *show the prompt*, not bounce them to Settings
			// where Murrly doesn't even appear in the list yet. Once a
			// decision exists (granted or denied), the prompt won't
			// reappear, and Settings is the only place to flip it —
			// fall through there.
			if macospermissions.MicrophoneAuthStatus() == 0 {
				if err := recorder.Probe(); err != nil {
					log.Printf("mic probe: %v", err)
				}
				return
			}
			openPrivacyPane("Microphone")
		}
		actions.OnOpenAccessibility = func() { openPrivacyPane("Accessibility") }
	}
	// Scoring-mode menu (multi-inference only): switch live between the
	// combined blend, Whisper confidence alone, and the text-shape
	// heuristic alone — and persist the choice. Single-pass mode has no
	// variants to rank, so the group stays hidden there.
	if multiRunner != nil {
		actions.ScoringLabels = scoringModeLabels
		actions.ActiveScoringIndex = scoringIndexOf(scoreMode)
		actions.OnPickScoringMode = func(index int) {
			if index < 0 || index >= len(scoringModeOrder) {
				return
			}
			mode := scoringModeOrder[index]
			multiRunner.SetScoreMode(mode)
			if err := persistScoringMode(cfgPath, cfg, mode.String()); err != nil {
				log.Printf("scoring mode persist: %v", err)
			}
			cfg.Whisper.ScoringMode = mode.String()
			// Keep both menus' checkmarks in sync regardless of which one
			// the pick came from (tray vs Dock).
			dockmenu.SetActiveScoring(index)
			t.SetActiveScoring(index)
			log.Printf("scoring mode -> %s (applies to next recording / Ctrl+F12 batch)", mode)
		}

		// Live multi-inference on/off. When off, F12 does a single pass on
		// the original sample (no variant batch, no Ctrl+F11 picker) and
		// Ctrl+F12 reprocess behaves like the old single-pass retry.
		actions.IsMultiOn = func() bool {
			if a == nil {
				return cfg.Whisper.MultiInference
			}
			return a.MultiInferenceOn()
		}
		actions.OnToggleMulti = func() bool {
			newState := !a.MultiInferenceOn()
			a.SetMultiInference(newState)
			if err := persistMultiInference(cfgPath, cfg, newState); err != nil {
				log.Printf("multi-inference persist: %v", err)
			}
			cfg.Whisper.MultiInference = newState
			dockmenu.SetMulti(newState)
			return newState
		}
	}
	t = tray.New(icons, actions)

	// Where the clipboard a dictation overwrites goes, so the tray can hand it
	// back. In memory only and one slot deep — see clipboard.Stash.
	displaced := &clipboard.Stash{}
	// On unless the config says otherwise. It is the one clipboard operation
	// that waits on another application, which is survivable only because of
	// where it runs — see OutputConfig.SnapshotClipboard and the goroutine
	// below.
	clipboard.EnableSnapshot(cfg.Output.SnapshotClipboard)
	// snapshotClipboard runs when the recording starts, not when the text is
	// ready: the user is speaking, so a read of somebody else's selection costs
	// nothing that anybody waits for, and the insert path stays free of it. In
	// its own goroutine because a hung selection owner must not hold up the
	// state machine, and best-effort because it is a courtesy — a failed
	// snapshot simply leaves the previous one in place.
	snapshotClipboard := func() {
		go func() {
			s, ok := cb.Snapshot()
			if !ok {
				return
			}
			displaced.Put(s)
			if t != nil {
				t.SetDisplacedClipboard(s.HasText(), s.HasImage())
			}
			if s.HasImage() {
				log.Printf("clipboard: kept the %s (%d KB) that was in the clipboard; the menu can write it to a file",
					s.ImageTarget, len(s.Image)>>10)
			}
		}()
	}
	buildRoutes := func(mode string) *inserter.Chain {
		return inserter.ForMode(mode, cfg.Output.TypeDelayMs, cb, paster.New())
	}
	insertRoutes := buildRoutes(cfg.Output.InsertMode)
	log.Printf("insert: mode %q (routes: %s)", cfg.Output.InsertMode, insertRoutes.Name())

	// Tray toggle: direct input vs the classic clipboard paste. Turning it
	// off restores exactly the old behaviour; turning it on returns to
	// whichever direct mode the config names (hybrid unless the user picked
	// atspi or type by hand), so an explicit choice is not silently
	// rewritten to something else by a double toggle.
	directMode := cfg.Output.InsertMode
	if directMode == config.InsertClipboard {
		directMode = config.InsertHybrid
	}
	actions.OnToggleDirectInsert = func() bool {
		on := cfg.Output.InsertMode == config.InsertClipboard // flipping TO direct
		mode := config.InsertClipboard
		if on {
			mode = directMode
		}
		routes := buildRoutes(mode)
		if a != nil {
			a.SetInserter(routes)
		}
		if err := persistInsertMode(cfgPath, cfg, mode); err != nil {
			log.Printf("insert-mode persist: %v", err)
		}
		cfg.Output.InsertMode = mode
		log.Printf("insert: mode %q (routes: %s)", mode, routes.Name())
		return on
	}

	// GPU ⇄ CPU while running. The backend is fixed when the weights are
	// read, so this is a model reload, not a setting: the old model is torn
	// down and a new one is built on the other side. The whole point is the
	// case where the card is needed for something else — a dictation that
	// takes several times longer still beats no dictation at all.
	//
	// Both engines answer it: whichever one was built holds the live config,
	// takes the new one, and reloads under its own inference lock.
	liveBackend := func() transcriber.Config {
		if multiRunner != nil {
			return multiRunner.Config()
		}
		return loader.Config()
	}
	applyBackend := func(tc transcriber.Config) error {
		if multiRunner != nil {
			return multiRunner.ReloadConfig(tc)
		}
		return loader.ReloadTo(tc)
	}
	// Parakeet runs on the processor only — there is no CUDA build of it here —
	// so taking it hands the card back: the Whisper weights, the one thing in
	// VRAM, move to host memory, and the card checkbox stops being a choice
	// until a Whisper model is picked again. Failing to free the card is logged
	// and not fatal: the recogniser has already changed, and a Murrly that
	// dictates through Parakeet while Whisper still sits in VRAM is worse
	// housekeeping, not a broken app.
	evictWhisperFromVRAM := func() {
		if tc := liveBackend(); tc.UseGPU {
			next := tc
			next.UseGPU = false
			next.ModelPath = cpuModelPath(gpuModelPath)
			if err := applyBackend(next); err != nil {
				log.Printf("whisper: видеокарту освободить не удалось: %v", err)
			} else if multiRunner != nil {
				multiRunner.SetCount(1)
			}
		}
	}

	handOverToParakeet = func() error {
		p, err := parakeet.New(0)
		if err != nil {
			return err
		}
		if oldG := eng.UseGigaAM(nil); oldG != nil {
			_ = oldG.Close()
		}
		if old := eng.UseParakeet(p); old != nil {
			_ = old.Close()
		}
		evictWhisperFromVRAM()
		t.SetGPUInference(false, false)
		log.Printf("распознавание: parakeet (процессор)")
		return nil
	}

	handOverToGigaAM = func(name string) error {
		if oldG := eng.UseGigaAM(nil); oldG != nil {
			_ = oldG.Close()
		}
		if oldP := eng.UseParakeet(nil); oldP != nil {
			_ = oldP.Close()
		}
		evictWhisperFromVRAM()

		wantGPU := userWantsGPU
		if wantGPU {
			if gp, gerr := gigaam.FilePath(name); gerr == nil {
				if verr := gpucheck.EnsureFree(gp); verr != nil {
					log.Printf("gigaam gpucheck: %v - загрузка на процессор", verr)
					wantGPU = false
				}
			}
		}
		g, err := gigaam.New(name, wantGPU)
		if err != nil {
			return err
		}
		eng.UseGigaAM(g)
		t.SetGPUInference(g.UseGPU(), true)
		log.Printf("распознавание: %s (%s)", name, backendLabel(g.UseGPU()))
		return nil
	}

	handBackToWhisper = func(name string) error {
		if oldG := eng.UseGigaAM(nil); oldG != nil {
			_ = oldG.Close()
		}
		if oldP := eng.UseParakeet(nil); oldP != nil {
			_ = oldP.Close()
		}
		dir, derr := paths.ModelsDir()
		if derr != nil {
			return derr
		}
		targetPath := filepath.Join(dir, "ggml-"+name+".bin")
		gpuModelPath = targetPath

		wantGPU := userWantsGPU
		loadPath := targetPath
		if wantGPU {
			if verr := gpucheck.EnsureFree(targetPath); verr != nil {
				log.Printf("whisper gpucheck: %v - остаёмся на процессоре", verr)
				wantGPU = false
			}
		}
		if !wantGPU {
			loadPath = cpuModelPath(targetPath)
		}

		next := liveBackend()
		next.ModelPath = loadPath
		next.UseGPU = wantGPU
		if err := applyBackend(next); err != nil {
			return err
		}
		if multiRunner != nil {
			n := 1
			if wantGPU {
				n = configuredCount
			}
			multiRunner.SetCount(n)
		}
		t.SetGPUInference(wantGPU, true)
		log.Printf("распознавание: whisper %s (%s)", name, backendLabel(wantGPU))
		return nil
	}

	actions.IsGPUInference = func() bool {
		if g := eng.ActiveGigaAM(); g != nil {
			return g.UseGPU()
		}
		return liveBackend().UseGPU
	}
	actions.OnToggleGPUInference = func() bool {
		if g := eng.ActiveGigaAM(); g != nil {
			want := !g.UseGPU()
			name := g.Name()
			if want {
				if gp, gerr := gigaam.FilePath(name); gerr == nil {
					if verr := gpucheck.EnsureFree(gp); verr != nil {
						log.Printf("gpucheck: %v - остаёмся на процессоре", verr)
						desktopNotify("Murrly", "Не хватает видеопамяти - распознавание осталось на процессоре.")
						return false
					}
				}
			}
			_ = eng.UseGigaAM(nil)
			_ = g.Close()
			nextG, err := gigaam.New(name, want)
			if err != nil {
				log.Printf("gigaam backend switch: %v", err)
				desktopNotify("Murrly", "Не удалось переключить GigaAM - подробности в логе.")
				return false
			}
			eng.UseGigaAM(nextG)
			userWantsGPU = nextG.UseGPU()
			if err := persistWhisperDevice(cfgPath, cfg, userWantsGPU); err != nil {
				log.Printf("device persist: %v", err)
			}
			return nextG.UseGPU()
		}
		tc := liveBackend()
		want := !tc.UseGPU
		userWantsGPU = want
		next := tc
		next.UseGPU = want
		if want {
			next.ModelPath = gpuModelPath
			if err := gpucheck.EnsureFree(next.ModelPath); err != nil {
				log.Printf("gpucheck: %v — остаёмся на процессоре", err)
				desktopNotify("Murrly", "Не хватает видеопамяти — распознавание осталось на процессоре.")
				return false
			}
		} else {
			next.ModelPath = cpuModelPath(gpuModelPath)
		}
		if err := applyBackend(next); err != nil {
			log.Printf("backend switch: %v", err)
			desktopNotify("Murrly", "Не удалось переключить распознавание — подробности в логе.")
			return tc.UseGPU
		}
		// The variant batch is a GPU-only luxury — see Runner.SetCount.
		if multiRunner != nil {
			n := 1
			if want {
				n = cfg.Whisper.MultiInferenceCount
			}
			multiRunner.SetCount(n)
		}
		if err := persistWhisperDevice(cfgPath, cfg, want); err != nil {
			log.Printf("device persist: %v", err)
		}
		cfg.Whisper.Device = config.DeviceCPU
		if want {
			cfg.Whisper.Device = config.DeviceCUDA
		}
		log.Printf("распознавание: %s (модель %s)", backendLabel(want), filepath.Base(next.ModelPath))
		return want
	}

	// The safety net: put back the clipboard the last dictation overwrote.
	// Peek rather than take — the snapshot stays available, since the user may
	// restore it, copy something else by accident, and want it again.
	actions.OnRestoreDisplacedClipboard = func() bool {
		s, ok := displaced.Peek()
		// Text only, and never an empty one: publishing "" is not a restore,
		// it is wiping whatever the user has copied since.
		if !ok || !s.HasText() {
			return false
		}
		if err := cb.Set(s.Text); err != nil {
			log.Printf("clipboard: could not put the previous content back: %v", err)
			return false
		}
		log.Printf("clipboard: previous content put back from the menu")
		return true
	}

	// A displaced picture leaves as a file — see cmd/murrly/clipimage.go for
	// why it must never go back into the clipboard.
	actions.OnSaveDisplacedImage = func() (string, bool) {
		s, ok := displaced.Peek()
		if !ok || !s.HasImage() {
			return "", false
		}
		path, err := saveClipboardImage(s)
		if err != nil {
			log.Printf("clipboard: could not save the displaced picture: %v", err)
			desktopNotify("Murrly", "Не удалось сохранить картинку: "+err.Error())
			return "", false
		}
		log.Printf("clipboard: displaced picture saved to %s", path)
		desktopNotify("Murrly", "Картинка из буфера сохранена:\n"+path)
		return path, true
	}

	// pasteLast backs Shift+F12: put the phrase recognised last on the
	// clipboard and paste it at the caret.
	//
	// Unlike a dictation it keeps the clipboard afterwards rather than handing
	// it straight back: the user asked for the phrase to be there. Set
	// publishes it as the SOLE clipboard content on every platform, which also
	// clears out whatever image, PDF or private format was sitting there; a
	// clipboard left in that state is what hangs applications mid-paste, so
	// this key doubles as the way out of one.
	//
	// The phrase is the same one the top tray item copies — history index 0,
	// which the picker also updates, so "last recognised" means the variant
	// the user last chose when they chose one.
	pastePaster := paster.New()
	pasteLast := func() {
		text, ok := history.Get(0)
		if !ok {
			log.Printf("paste-last: nothing recognised yet")
			return
		}
		// History keeps the uncensored original; censor on the way out when
		// the filter is on, exactly as the menu and the insert paths do.
		text = ruprofane.Filter(text)
		if text == "" {
			return
		}
		if err := cb.Set(text); err != nil {
			log.Printf("paste-last: clipboard.Set: %v", err)
			return
		}
		// ReleaseModifiers as the beforeKey hook: this fires on the PRESS of
		// Shift+F12, so without it the user's Shift is still down when the
		// chord goes out and the target gets Ctrl+Shift+V.
		if err := pastePaster.Paste(pastePaster.ReleaseModifiers); err != nil {
			log.Printf("paste-last: %v", err)
			return
		}
		log.Printf("paste-last: pasted %d chars; they stay in the clipboard", len([]rune(text)))
	}

	appCfg := app.Config{
		Recorder:      recorder.New(),
		Transcriber:   eng,
		Inserter:      insertRoutes,
		PasteLast:     pasteLast,
		OnRecordStart: snapshotClipboard,
		PadSilence:    cfg.Whisper.PadSilence,
		Notify:        desktopNotify,
		OnState: func(s app.State) {
			t.SetState(toTrayState(s))
			switch s {
			case app.StateRecording:
				overlay.Show(icons[tray.StateRecording], "Listening…")
			case app.StateTranscribing:
				overlay.Show(icons[tray.StateTranscribing], "Transcribing…")
			case app.StateError:
				overlay.Show(icons[tray.StateError], "Error")
			default:
				overlay.Hide()
			}
		},
		OnTranscript: func(text string) {
			history.Add(text)
			snap := history.Snapshot()
			t.SetRecentTranscripts(snap)
			// Mirror the snapshot into the Dock menu so the right-click
			// menu shows the same three previews as the tray.
			latest, _ := first(snap, 0)
			prev, _ := first(snap, 1)
			older, _ := first(snap, 2)
			dockmenu.SetTranscripts(latest, prev, older)
		},
	}
	// Multi-inference takes over the transcribe path when a runner was
	// built (count > 1) AND the live toggle is on. The same adapter also
	// serves the single-pass path (Transcriber → Runner.RunOne), so turning
	// multi-inference off costs nothing — no second model is loaded. The
	// picker backs Ctrl+F11 selection.
	if multiRunner != nil {
		// Through the switch, not straight at the runner: the variant batch is
		// Whisper's, and while Parakeet holds the dictation the switch answers
		// with its single result instead.
		appCfg.MultiTranscriber = eng
		appCfg.MultiInference = cfg.Whisper.MultiInference
	}

	if multiRunner != nil {
		appCfg.Picker = pickerAdapter{}
		// Menu twin of the Ctrl+F11 hotkey. actions is already handed to
		// tray.New, but the items render at t.Run() — late assignment is
		// fine.
		actions.OnPickVariants = func() {
			select {
			case events <- app.EventPickCandidate:
			default:
			}
		}
	}

	// Context-aware insertion: adapt the pasted text to the focused field's
	// cursor surroundings. Linux reads it via AT-SPI, Windows via UI
	// Automation (uicontext.Capture); macOS leaves it unwired. The config
	// flag is the power-user kill switch.
	if cfg.Output.ContextInsert && (runtime.GOOS == "linux" || runtime.GOOS == "windows") {
		appCfg.AdjustText = adjustTextForContext
		uictxActive = true
	}
	// Ctrl+Shift+F12 forces the mid-sentence transform on every platform and
	// regardless of the context_insert auto-mode — it reads no field, so it
	// always works (decapitalise, leading space, strip terminator).
	appCfg.AdjustTextForced = adjustTextForcedMid
	// Setup item: Linux applies the AT-SPI prerequisites (gsettings + VS Code);
	// Windows applies the VS Code editor.accessibilitySupport flag that
	// Electron/Chromium need to expose their UIA tree. macOS leaves it unwired.
	if runtime.GOOS == "linux" || runtime.GOOS == "windows" {
		actions.IsContextInsertReady = func() bool { return a11ysetup.Check().Ready() }
		actions.OnSetupContextInsert = func() bool {
			st, msgs, err := a11ysetup.Apply()
			if err != nil {
				log.Printf("a11y setup: %v", err)
			}
			if len(msgs) > 0 {
				desktopNotify("Murrly: контекстная вставка", strings.Join(msgs, "\n"))
			}
			return st.Ready()
		}
	}
	// eXpress relaunch-with-accessibility (Linux): tray item + startup fix-up.
	// No-op off Linux or when eXpress isn't installed.
	wireExpressSetup(actions)
	a = app.New(appCfg)

	hk, err := hotkey.New(cfg.Hotkey.Key)
	if err != nil {
		// The model is already in VRAM by now and log.Fatalf skips defers, so
		// free it by hand — a hotkey clash (another dictation app holding the
		// key) must not exit with the buffers still on the GPU.
		releaseModel()
		log.Fatalf("hotkey: %v", err)
	}
	go hk.Start()

	go func() {
		for e := range hk.Events() {
			switch e {
			case hotkey.EventDown:
				events <- app.EventKeyDown
			case hotkey.EventUp:
				// Stamp the release before queueing the event: the paste
				// chord's guard against the still-rising key is measured
				// from here, and transcription eats it whole.
				paster.NoteKeyUp()
				events <- app.EventKeyUp
			}
		}
	}()

	// Shift+<hotkey> (Shift+F12) — paste the phrase recognised last: it goes
	// into the clipboard and out through the paste chord, and it STAYS in
	// the clipboard afterwards. Fires on the press, not the release; there
	// is no recording to bound, so waiting for the key to come up would only
	// add latency to the one route that exists to be dependable under load.
	// Separate grab, like the Ctrl variants below; non-fatal registration.
	if pasteLastHk, err := hotkey.NewWithShift(cfg.Hotkey.Key); err != nil {
		log.Printf("paste-last hotkey: %v", err)
	} else {
		go pasteLastHk.Start()
		go func() {
			for e := range pasteLastHk.Events() {
				if e != hotkey.EventDown {
					continue
				}
				select {
				case events <- app.EventPasteLast:
				default:
					log.Printf("paste-last: event channel full, hotkey press ignored")
				}
			}
		}()
	}

	// Ctrl+Shift+<hotkey> (Ctrl+Shift+F12) — push-to-talk that FORCES the
	// mid-sentence insert transform (decapitalise, leading space, strip
	// terminator), no field reading. It used to live on Shift+<hotkey>, which
	// now pastes the last phrase.
	if forceMidHk, err := hotkey.NewWithCtrlShift(cfg.Hotkey.Key); err != nil {
		log.Printf("force-mid hotkey: %v", err)
	} else {
		go forceMidHk.Start()
		go func() {
			for e := range forceMidHk.Events() {
				switch e {
				case hotkey.EventDown:
					events <- app.EventKeyDownForceMid
				case hotkey.EventUp:
					paster.NoteKeyUp()
					events <- app.EventKeyUpForceMid
				}
			}
		}()
	}

	// Microsoft Ergonomic keyboard's emoji key (Linux + Windows): the keyboard
	// sends the chord Ctrl+Shift+(Alt+)Super+Space, so we grab Space with those
	// modifiers and treat it as a push-to-talk that FORCES the mid-sentence
	// insert (same as Shift+F12), not the plain F12 path. Non-fatal if the grab
	// is taken. No such key on Mac. (The Office key can't be grabbed cleanly —
	// its chord is a prefix of the emoji one — so it's left for a keyd remap.)
	if runtime.GOOS == "linux" || runtime.GOOS == "windows" {
		if emojiHk, err := hotkey.NewWithCtrlShiftSuper("space"); err != nil {
			log.Printf("emoji-key hotkey: %v", err)
		} else {
			go emojiHk.Start()
			go func() {
				for e := range emojiHk.Events() {
					switch e {
					case hotkey.EventDown:
						events <- app.EventKeyDownForceMid
					case hotkey.EventUp:
						paster.NoteKeyUp()
						events <- app.EventKeyUpForceMid
					}
				}
			}()
		}
	}

	// Ctrl+<hotkey> triggers manual reprocess. Separate Listener because
	// X11 routes by exact modifier state — sharing a grab with the
	// push-to-talk key would lose either the bare or the modified
	// variant. Registration failure (e.g. another app owns the chord)
	// is non-fatal: reprocess stays reachable via the tray/dock menu.
	if reprocessHk, err := hotkey.NewWithCtrl(cfg.Hotkey.Key); err != nil {
		log.Printf("reprocess hotkey: %v — menu item remains the only way to trigger it", err)
	} else {
		go reprocessHk.Start()
		go func() {
			for e := range reprocessHk.Events() {
				if e != hotkey.EventDown {
					continue
				}
				select {
				case events <- app.EventReprocess:
				default:
					log.Printf("reprocess: event channel full, hotkey press ignored")
				}
			}
		}()
	}

	// Ctrl+F11 opens the multi-inference picker over the cached variants.
	// A fixed key distinct from push-to-talk (F12) and reprocess
	// (Ctrl+F12); Alt and Ctrl+Alt variants of F12 turned out to be
	// grabbed by the desktop environment. Wired only when
	// multi-inference is active — without a runner there's nothing to
	// pick. Non-fatal registration like the others.
	if appCfg.Picker != nil {
		if pickHk, err := hotkey.NewWithCtrl("F11"); err != nil {
			log.Printf("picker hotkey: %v", err)
		} else {
			go pickHk.Start()
			go func() {
				for e := range pickHk.Events() {
					if e != hotkey.EventDown {
						continue
					}
					select {
					case events <- app.EventPickCandidate:
					default:
					}
				}
			}()
		}
	}

	// a.Run is the one goroutine that reaches the model. A panic in it would
	// otherwise tear the process down without running a single defer above,
	// stranding the GPU buffers.
	go func() {
		defer func() {
			handlePanic("app loop", recover(), debug.Stack(), releaseModel, os.Exit)
		}()
		a.Run(ctx, events)
	}()

	// Dock right-click menu (macOS only) — same Actions as the tray, so
	// "Открыть конфиг" or "Перезагрузить конфиг" do the same thing
	// regardless of which menu the user opens. On Linux dockmenu.Install
	// is a no-op.
	dockmenu.Install(actions)
	// Reflect current state in the menus on startup.
	dockmenu.SetAutostart(autostart.Enabled())
	dockmenu.SetActiveModel(indexOf(presentModelNames, cfg.Whisper.Model))
	if multiRunner != nil {
		dockmenu.SetActiveScoring(scoringIndexOf(scoreMode))
		dockmenu.SetMulti(cfg.Whisper.MultiInference)
	}

	sigs := make(chan os.Signal, 1)
	// SIGHUP joins SIGINT/SIGTERM: ending the desktop session used to kill us
	// outright, taking the GPU buffers along. SIGQUIT is deliberately left to
	// the Go runtime — its default goroutine dump is worth more than
	// intercepting the signal.
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-sigs
		cancel()
		t.Quit()
	}()

	t.Run() // blocks until systray.Quit() is called
	// Stop the hotkey first so no new recording can start, then wait for any
	// in-flight transcription and free the GPU buffers before we exit.
	hk.Stop()
	releaseModel()
	// Hand the X selection back. An xclip we started outlives us — X11
	// selections are served by the owning process — so exiting without this
	// leaves an orphan owning the desktop's clipboard.
	cb.Release()
}

// scoringModeOrder fixes the menu row order; scoringModeLabels are the
// matching tray labels (rendered as "Оценка: <label>"). Index i in the
// menu maps to scoringModeOrder[i].
var (
	scoringModeOrder  = []multiinfer.ScoreMode{multiinfer.ScoreCombined, multiinfer.ScoreConfidence, multiinfer.ScoreHeuristic}
	scoringModeLabels = []string{"уверенность + наша", "только уверенность", "только наша метрика"}
)

// scoringIndexOf returns the menu row for a mode (0 = combined default).
func scoringIndexOf(m multiinfer.ScoreMode) int {
	for i, e := range scoringModeOrder {
		if e == m {
			return i
		}
	}
	return 0
}

// presentModels returns the subset of modelinfo.Available whose model
// file exists on disk under <ModelsDir>/ggml-<name>.bin, plus the
// matching human-readable labels in the same order. Used to hide
// missing models from the picker — a user with just large-v3 doesn't
// see two clickable-but-broken siblings, and a user with one model
// total sees no picker at all (tray.go hides the "Модель" header
// when fewer than 2 labels are passed).
func presentModels() (names []string, labels []string) {
	dir, err := paths.ModelsDir()
	if err != nil {
		return nil, nil
	}
	for _, name := range modelinfo.Available {
		present := false
		switch {
		case name == modelinfo.Parakeet:
			present = parakeet.Present()
		case modelinfo.IsGigaAM(name):
			present = gigaam.Present(name)
		default:
			if _, err := os.Stat(filepath.Join(dir, "ggml-"+name+".bin")); err == nil {
				present = true
			}
		}
		if present {
			names = append(names, name)
			labels = append(labels, modelinfo.Labels[name])
		}
	}
	return
}

// indexOf returns the position of v in s, or -1 if absent.
func indexOf(s []string, v string) int {
	for i, e := range s {
		if e == v {
			return i
		}
	}
	return -1
}

// first returns snap[i] (or empty + false if out of range).
func first(snap []string, i int) (string, bool) {
	if i < 0 || i >= len(snap) {
		return "", false
	}
	return snap[i], true
}

// desktopNotify shows a transient desktop notification. Best-effort: any
// failure (notify-send / osascript missing) is ignored. Used for non-error
// hints like a silent microphone.
func desktopNotify(title, body string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("osascript", "-e", fmt.Sprintf("display notification %q with title %q", body, title))
	case "windows":
		// WinRT toast via PowerShell — no external module needed on Win10+.
		// Single-quoted PS literals escape ' by doubling it.
		esc := func(s string) string { return strings.ReplaceAll(s, "'", "''") }
		script := fmt.Sprintf(`$ErrorActionPreference='SilentlyContinue';`+
			`[void][Windows.UI.Notifications.ToastNotificationManager,Windows.UI.Notifications,ContentType=WindowsRuntime];`+
			`$t=[Windows.UI.Notifications.ToastNotificationManager]::GetTemplateContent([Windows.UI.Notifications.ToastTemplateType]::ToastText02);`+
			`$x=$t.GetElementsByTagName('text');`+
			`$x.Item(0).AppendChild($t.CreateTextNode('%s'))|Out-Null;`+
			`$x.Item(1).AppendChild($t.CreateTextNode('%s'))|Out-Null;`+
			`$n=[Windows.UI.Notifications.ToastNotification]::new($t);`+
			`[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier('Murrly').Show($n);`,
			esc(title), esc(body))
		cmd = exec.Command("powershell", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-Command", script)
	default:
		cmd = exec.Command("notify-send", "-a", "Murrly", title, body)
	}
	startAndReap(cmd)
}

// startAndReap runs a fire-and-forget helper without leaving it behind as a
// zombie: Start alone never collects the exit status, so every notification
// used to stay in the process table as <defunct> until Murrly exited.
func startAndReap(cmd *exec.Cmd) {
	if err := cmd.Start(); err != nil {
		return
	}
	go func() { _ = cmd.Wait() }()
}

// openPath opens a file (config or log) in the user's default handler.
// macOS: `open path` lets LaunchServices pick the registered handler.
// Linux: `xdg-open` does the same via the freedesktop standard.
// Windows: `cmd /c start` hands off to the shell's file association.
func openPath(path string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", path)
	case "windows":
		// The empty first argument is start's window-title parameter; the
		// path is then treated as the target rather than the title.
		cmd = exec.Command("cmd", "/c", "start", "", path)
	default:
		cmd = exec.Command("xdg-open", path)
	}
	startAndReap(cmd)
}

func setupLogging() func() {
	path, err := logfile.DefaultPath(logAppName())
	if err != nil {
		log.Printf("log path: %v", err)
		return func() {}
	}
	file, err := logfile.Open(path, 5*1024*1024, 5)
	if err != nil {
		log.Printf("open log %s: %v", path, err)
		return func() {}
	}
	log.SetOutput(file)
	log.Printf("log file: %s", path)
	return func() {
		if err := file.Close(); err != nil {
			log.Printf("close log: %v", err)
		}
	}
}

func toTrayState(s app.State) tray.State {
	switch s {
	case app.StateRecording:
		return tray.StateRecording
	case app.StateTranscribing:
		return tray.StateTranscribing
	case app.StateError:
		return tray.StateError
	default:
		return tray.StateIdle
	}
}

func mustReadIcon(name string) []byte {
	b, err := iconFS.ReadFile(iconDir + "/" + name)
	if err != nil {
		// Called after the model is loaded, and log.Fatalf skips defers.
		releaseModel()
		log.Fatalf("embed read %s: %v", name, err)
	}
	return b
}


// multiAdapter bridges *multiinfer.Runner to app.MultiTranscriber,
// translating multiinfer.Candidate into app.Variant.
type multiAdapter struct{ r *multiinfer.Runner }

func (m *multiAdapter) Count() int { return m.r.Count() }

// Transcribe is the single-pass path (app.Transcriber): one inference over
// the audio as-is, used when the multi-inference toggle is off. Backed by
// the same model/session as the variant batch.
func (m *multiAdapter) Transcribe(pcm []float32) (string, error) {
	return m.r.RunOne(pcm)
}

func (m *multiAdapter) Run(pcm []float32, leadOffsetSec float64) []app.Variant {
	cands := m.r.Run(pcm, leadOffsetSec)
	out := make([]app.Variant, len(cands))
	for i, c := range cands {
		out[i] = app.Variant{
			Text:       c.Text,
			Score:      c.Score,
			Confidence: c.Confidence,
			PadLeadSec: c.PadLeadSec,
			Model:      app.ModelWhisper, // so the picker shows the Ⓦ glyph
		}
	}
	return out
}

// pickerAdapter bridges the platform picker to app.Picker, rendering
// each variant as a single truncated preview line. The variant our
// ranking would auto-insert (highest score) is marked with a leading
// star so the user can see which one the scoring chose.
type pickerAdapter struct{}

func (pickerAdapter) Pick(variants []app.Variant) (int, bool) {
	// Snapshot the insertion context BEFORE the picker window steals
	// the focus — the post-pick insert must adapt to the target field,
	// not to the picker's own UI. No-op when context-insert is off.
	stashUIContext()
	// Cap the window at the 8 most-recent variants: reprocess rounds grow the
	// cache past what fits on screen and stays scannable. The returned index
	// is mapped back to the full slice.
	start := 0
	if len(variants) > 8 {
		start = len(variants) - 8
	}
	shown := variants[start:]
	// Display order: highest score first. `order` maps display position →
	// index into `shown`, so the clicked card maps back to the right variant.
	order := make([]int, len(shown))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return shown[order[a]].Score > shown[order[b]].Score
	})
	// ★ marks the best variant by the SAME principle the menu selected
	// (v.Score = that principle: confidence / our cross score / blend), so ★
	// lands on whatever the chosen metric ranks first and coincides with the
	// inserted ✓.
	best := bestByScore(shown)
	opts := make([]string, len(order))
	for d, si := range order {
		v := shown[si]
		marks := ""
		if v.Inserted {
			marks += "✓" // what was actually inserted
		}
		if si == best {
			marks += "★" // best by the chosen metric
		}
		// Left gutter (fixed-width in the picker): line 1 = marks, line 2 =
		// "<internal>/<our>" — internal is the model-native mean token
		// probability ∈[0,1], our is the 7-criteria cross score. The reply
		// text is sent after a \x1f separator so the picker can align every
		// card's text to one x. Score on the ORIGINAL text; censor only what
		// is shown (toggle-gated).
		gutter := fmt.Sprintf("%s\n%.2f/%.2f", marks, v.Confidence, crossjudge.Score(v.Text, ""))
		opts[d] = gutter + "\x1f" + variantPreview(ruprofane.Filter(v.Text))
	}
	d, ok := picker.Pick("", opts)
	if !ok || d < 0 || d >= len(order) {
		dropUIContext() // cancelled — don't let the snapshot leak into the next insert
		return 0, false
	}
	return start + order[d], true
}

// bestByScore returns the index into shown of the highest-v.Score variant, or
// -1 when shown is empty. v.Score is whatever the active menu principle
// produced (confidence / our cross score / blend), so ★ follows the user's
// choice and coincides with the inserted ✓.
func bestByScore(shown []app.Variant) int {
	best := -1
	var bestScore float64
	for i := range shown {
		if best < 0 || shown[i].Score > bestScore {
			best, bestScore = i, shown[i].Score
		}
	}
	return best
}

// bestVariant returns the index of the highest-scoring variant (the one
// auto-inserted). -1 only for an empty slice.
func bestVariant(vs []app.Variant) int {
	best := -1
	for i := range vs {
		if best < 0 || vs[i].Score > vs[best].Score {
			best = i
		}
	}
	return best
}

// variantPreview collapses runs of whitespace (including segment-break
// newlines from Whisper) into single spaces. The picker word-wraps and
// caps each card at its own maxCardLines with an ellipsis, so we don't
// truncate here — sending the full text lets a long dictation actually
// fill those five lines instead of stopping at two.
func variantPreview(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
