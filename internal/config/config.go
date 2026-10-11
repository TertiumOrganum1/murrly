// Package config loads and validates the murrly TOML configuration.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/tertiumorganum1/murrly/internal/paths"
)

type Config struct {
	Hotkey  HotkeyConfig  `toml:"hotkey"`
	Audio   AudioConfig   `toml:"audio"`
	Whisper WhisperConfig `toml:"whisper"`
	Output  OutputConfig  `toml:"output"`
	Server  ServerConfig  `toml:"server"`
}

// ServerConfig is the optional local HTTP endpoint (internal/sttserver) that
// lets other programs transcribe with the model Murrly already has loaded.
type ServerConfig struct {
	// Listen is host:port for the endpoint, e.g. "127.0.0.1:8190". Empty
	// (the default) keeps it off. Anything that can reach the address can
	// use the recogniser, so keep it on loopback unless that is the intent.
	Listen string `toml:"listen"`
}

type HotkeyConfig struct {
	Key  string `toml:"key"`
	Mode string `toml:"mode"`
}

type AudioConfig struct {
	Device     string `toml:"device"`
	SampleRate int    `toml:"sample_rate"`
}

type WhisperConfig struct {
	// Model is a short name like "large-v3", "large-v3-turbo",
	// "large-v3-turbo-q5_0". Resolved to <ModelsDir>/ggml-<Model>.bin.
	// Takes precedence over ModelPath when set.
	Model string `toml:"model"`
	// ModelPath is an absolute or ~-expanded path to a .bin file.
	// Used directly if set and Model is empty.
	ModelPath string `toml:"model_path"`
	// Device picks the backend the model is loaded onto: "auto" (default),
	// "cuda" or "cpu". It is a model-LOAD parameter — whisper.cpp decides
	// where the weights live when it reads them — so changing it means
	// reloading the model, which is what the tray toggle does.
	//
	// "auto" and "cuda" differ only in intent, not in outcome: both prefer
	// the GPU and both fall back to the CPU when the weights plainly do not
	// fit in the free VRAM. The fallback is not a courtesy — a cudaMalloc
	// that fails half-way through a load leaves the driver holding memory
	// nothing reclaims, so a load that cannot succeed must not be attempted.
	Device      string `toml:"device"`
	ComputeType string `toml:"compute_type"`
	Language    string `toml:"language"`
	BeamSize    int    `toml:"beam_size"`
	// BeamAdaptive — opt-in: short clips use beam_size=1 (effectively
	// greedy), clips past the long-audio threshold use the upstream
	// beam_search default of 5. Useful on macOS where the configured
	// beam stays at 1 for speed, but long dictations would otherwise
	// risk losing punctuation. Visible in the default config so users
	// know the knob exists.
	BeamAdaptive bool `toml:"beam_adaptive"`
	// PadSilence — when true, every clip is wrapped in 1 s of zero
	// samples at both ends before reaching Whisper. Each manual
	// "Перепроцессить" click then stacks another 1 s of leading
	// silence on top. Exposed in config.toml so the default state
	// survives restarts; flipped at runtime via the tray's "Тишина
	// по краям" toggle.
	PadSilence bool `toml:"pad_silence"`
	// MultiInferenceCount — how many parallel inference variants to run
	// per recording. 1 = single pass (current behavior, no picker).
	// 2..8 = that many Whisper contexts run the same audio with
	// different leading-silence shifts; the best-scoring result is
	// inserted and the rest are cached for the Alt+F12 picker. Clamped
	// to [1,8] on load. Platform-tuned default (Linux 4, macOS 1).
	MultiInferenceCount int `toml:"multi_inference_count"`
	// ScoringMode picks how multi-inference ranks its variants and which
	// one is auto-inserted: "combined" (Whisper confidence + text-shape
	// heuristic, the default), "confidence" (Whisper probability only),
	// or "heuristic" (text-shape only). Switchable live from the tray.
	// Empty is normalized to "combined" on load. Ignored when
	// multi_inference_count == 1.
	ScoringMode string `toml:"scoring_mode"`
	// MultiInference is the live on/off switch for multi-inference. When
	// multi_inference_count > 1 the engine is always built, but this flag
	// decides whether F12 runs the full variant batch (true) or just a
	// single pass over the original sample (false) — the latter avoids the
	// extra latency and the Ctrl+F11 picker entirely. Default true; flipped
	// at runtime via the "Множественное распознавание" menu toggle and
	// persisted here. No effect when multi_inference_count == 1.
	MultiInference bool   `toml:"multi_inference"`
	InitialPrompt  string `toml:"initial_prompt"`
	// PreferredGPU picks the card Whisper loads onto. Needed because CUDA
	// orders devices fastest-first by default, so its "device 0" is the
	// quickest card rather than the first one on the bus — on a mixed pair
	// Whisper would otherwise claim the big card that is wanted for other
	// work.
	//
	// "weakest" (the default) picks the smallest installed card the model
	// still fits on, and is preferred to naming one: a named card can be
	// pulled out of the machine, and then the preference quietly stops
	// applying and CUDA goes back to the fastest card. Any other value is a
	// case-insensitive substring of the device name ("3070" matches "NVIDIA
	// GeForce RTX 3070"); when no installed GPU matches it, CUDA's own
	// default choice stands. Empty means "no preference". Linux/CUDA only;
	// ignored on Metal, where there is nothing to choose between.
	PreferredGPU string `toml:"preferred_gpu"`
}

type OutputConfig struct {
	// Deprecated, parsed only so an existing config.toml still loads and
	// round-trips: the clipboard route no longer saves or restores anything.
	// It publishes the dictation, presses the chord, and hands the clipboard
	// straight back, so there is no restore to time against and no primary
	// selection to put back. What the dictation overwrote is snapshotted into
	// memory when the recording starts and offered from the tray.
	PasteDelayMs   int  `toml:"paste_delay_ms"`
	RestorePrimary bool `toml:"restore_primary"`
	// ProfanityFilter — when true, Russian obscene words (мат) are masked
	// with bullets at display (picker + recent-phrase menu) and insertion
	// only; the recognized text is always stored/scored uncensored. On by
	// default; flipped at runtime via the tray "Фильтр лексики" toggle and
	// persisted here.
	ProfanityFilter bool `toml:"profanity_filter"`
	// ProfanityRemove — when true (and ProfanityFilter is on), obscene words
	// are cut out entirely (with their clinging punctuation) instead of being
	// masked with bullets. On by default; tray "Вырезать, а не маскировать".
	ProfanityRemove bool `toml:"profanity_remove"`
	// ContextInsert — when true, the inserted text is adapted to the
	// cursor's surroundings in the focused field (capitalisation, leading
	// space, terminal punctuation), read via AT-SPI on Linux / the AX API
	// on macOS.
	//
	// Off by default: reading the tree is a synchronous, blocking step in
	// front of every insert (capped at 1500 ms), it answers "unreadable"
	// for a large share of windows, and it only pays off where the app
	// keeps an accessibility tree running — which Electron apps do only
	// once forced into permanent screen-reader mode, at a standing cost to
	// the whole editor. Ctrl+Shift+F12 applies the same mid-sentence
	// transform with no reading at all, which covers the common case.
	ContextInsert bool `toml:"context_insert"`
	// SnapshotClipboard — when true, what the user had in the clipboard is
	// copied into Murrly's memory when a recording starts, so the tray can
	// offer it back after the dictation overwrote it. Text goes back into the
	// clipboard; a picture is written to a file instead.
	//
	// On by default. It is worth knowing why it is safe, because on X11 this
	// is the one clipboard operation Murrly performs that is a request made OF
	// another application: it asks whatever currently owns the clipboard to
	// hand its content over, and a busy Electron window answers when it gets
	// round to it — which has been measured in seconds on this desktop.
	//
	// What makes that harmless is where it runs. The snapshot is taken when
	// the recording STARTS, in its own goroutine: the user is mid-sentence,
	// nobody is waiting, and the insert path never touches it. A slow or
	// hung owner costs a missed snapshot and nothing else. Turn this off if
	// even that background read is unwelcome.
	//
	// macOS and Windows have a real clipboard store with no owning process,
	// so there the read is free and the question does not arise.
	SnapshotClipboard bool `toml:"snapshot_clipboard"`
	// RecentTranscripts — how many of the latest recognized phrases the tray
	// menu keeps as clickable copy slots. Default 20; clamped to [1,50] on
	// load. Applies on all platforms.
	RecentTranscripts int `toml:"recent_transcripts"`
	// InsertMode picks HOW the recognized text reaches the focused field.
	// The clipboard route leaves the dictation in the clipboard; the direct
	// routes below do not touch it at all, at the cost of needing an
	// accessible field or typing the phrase out character by character.
	//
	//	hybrid    — AT-SPI, then typing, then clipboard (default)
	//	atspi     — insert straight into the focused accessible field
	//	type      — synthesise the characters on the keyboard
	//	clipboard — publish, Ctrl+V, release
	//
	// Unknown / missing values normalise to hybrid on load.
	InsertMode string `toml:"insert_mode"`
	// Deprecated, parsed only so an existing config.toml still loads: there
	// is one clipboard behaviour now, the replacing one. See PasteDelayMs.
	ClipboardReplace bool `toml:"clipboard_replace"`
	// TypeDelayMs is the per-keystroke delay for the typing route. Small
	// values are fast but some applications drop characters when fed
	// faster than they redraw; raise it if a long phrase arrives mangled.
	TypeDelayMs int `toml:"type_delay_ms"`
}

// Insert modes accepted by OutputConfig.InsertMode.
const (
	InsertHybrid    = "hybrid"
	InsertAtspi     = "atspi"
	InsertType      = "type"
	InsertClipboard = "clipboard"
)

// normalizeInsertMode maps a configured value to a known mode. Anything
// unrecognised — a typo, a mode from a newer build, or an old config
// written before this setting existed — falls back to the clipboard route,
// which is both the default and the one that puts text of any length in
// instantly. Direct input is opt-in: it cannot lose the clipboard, but it
// types long dictations out character by character.
func normalizeInsertMode(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case InsertAtspi:
		return InsertAtspi
	case InsertType:
		return InsertType
	case InsertHybrid:
		return InsertHybrid
	default:
		return InsertClipboard
	}
}

// Whisper.Device values.
const (
	DeviceAuto = "auto"
	DeviceCUDA = "cuda"
	DeviceCPU  = "cpu"
)

// normalizeDevice maps a configured value to a known backend. "gpu" is
// accepted as a synonym for "cuda" because it is what everybody types.
// Anything else — a typo, an empty field in an old config — becomes "auto",
// which prefers the GPU anyway, so a mistyped value cannot silently cost the
// user the card.
func normalizeDevice(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case DeviceCPU:
		return DeviceCPU
	case DeviceCUDA, "gpu":
		return DeviceCUDA
	default:
		return DeviceAuto
	}
}

func defaults() Config {
	return Config{
		Hotkey: HotkeyConfig{Key: "F12", Mode: "push_to_talk"},
		Audio:  AudioConfig{Device: "", SampleRate: 16000},
		Whisper: WhisperConfig{
			// Model = "" means "use the default ggml-large-v3-turbo.bin".
			// That matches what scripts/bootstrap-{ubuntu,mac}.sh download
			// by default (MODEL=large-v3-turbo). Users who run MODELS=all can
			// switch via the tray menu, which writes a non-empty Model
			// short-name back to config.
			Model:               "",
			ModelPath:           "", // optional absolute path; ignored if Model is set
			Device:              DeviceAuto,
			ComputeType:         "float16",
			Language:            "",
			BeamSize:            defaultBeamSize(),            // platform-tuned: Linux 5, macOS 1
			BeamAdaptive:        false,                        // opt-in; set true to get short=1 / long=5 dynamic switching
			PadSilence:          false,                        // opt-in; wrap every clip in 1 s silence padding
			MultiInferenceCount: defaultMultiInferenceCount(), // platform-tuned: Linux 4, macOS 2
			ScoringMode:         "combined",                   // confidence + heuristic blend; switchable from the tray
			MultiInference:      true,                         // live on/off for the variant batch; toggled from the menu
			InitialPrompt:       "Мы обсуждаем программирование и архитектуру: React, TypeScript, Docker, Kubernetes, microservices, middleware, observability.",
			PreferredGPU:        "weakest", // gpucheck.WeakestName — leave the faster card free for other GPU work
		},
		Output: OutputConfig{PasteDelayMs: 250, RestorePrimary: true, ProfanityFilter: true, ProfanityRemove: true, ContextInsert: false, RecentTranscripts: 20,
			SnapshotClipboard: true, InsertMode: InsertClipboard, TypeDelayMs: defaultTypeDelayMs},
	}
}

// Load reads config from path. If the file doesn't exist, it writes defaults
// and returns them. Missing fields in an existing file are filled from defaults.
func Load(path string) (Config, error) {
	cfg := defaults()

	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := writeDefault(path); err != nil {
			return Config{}, fmt.Errorf("write default config: %w", err)
		}
	} else {
		if _, err := toml.DecodeFile(path, &cfg); err != nil {
			return Config{}, fmt.Errorf("decode %s: %w", path, err)
		}
	}

	// Resolve the model file path. Precedence:
	//   1. Whisper.Model (short name)  → <ModelsDir>/ggml-<Model>.bin
	//   2. Whisper.ModelPath           → used as-is (after ~-expansion)
	//   3. neither set                 → <ModelsDir>/ggml-large-v3-turbo.bin (default)
	if cfg.Whisper.Model != "" {
		dir, err := paths.ModelsDir()
		if err != nil {
			return Config{}, fmt.Errorf("models dir: %w", err)
		}
		cfg.Whisper.ModelPath = filepath.Join(dir, "ggml-"+cfg.Whisper.Model+".bin")
	} else if cfg.Whisper.ModelPath == "" {
		dir, err := paths.ModelsDir()
		if err != nil {
			return Config{}, fmt.Errorf("models dir: %w", err)
		}
		// Default model. Set Model too so the tray/dock model-picker
		// shows the correct checkmark on a fresh install instead of "no
		// active model" (-1).
		cfg.Whisper.Model = "large-v3-turbo"
		cfg.Whisper.ModelPath = filepath.Join(dir, "ggml-"+cfg.Whisper.Model+".bin")
	}

	// Clamp multi-inference count into the supported range. 0 (unset in
	// an old config) becomes the platform default; anything past 8 is
	// capped to keep VRAM bounded.
	if cfg.Whisper.MultiInferenceCount == 0 {
		cfg.Whisper.MultiInferenceCount = defaultMultiInferenceCount()
	}
	if cfg.Whisper.MultiInferenceCount < 1 {
		cfg.Whisper.MultiInferenceCount = 1
	}
	if cfg.Whisper.MultiInferenceCount > 8 {
		cfg.Whisper.MultiInferenceCount = 8
	}

	// Recent-transcript slots: 0 (unset / old config) → default 20; clamp to
	// a sane [1,50] so the menu doesn't balloon.
	if cfg.Output.RecentTranscripts == 0 {
		cfg.Output.RecentTranscripts = 20
	}
	if cfg.Output.RecentTranscripts < 1 {
		cfg.Output.RecentTranscripts = 1
	}
	if cfg.Output.RecentTranscripts > 50 {
		cfg.Output.RecentTranscripts = 50
	}

	cfg.Whisper.Device = normalizeDevice(cfg.Whisper.Device)
	cfg.Output.InsertMode = normalizeInsertMode(cfg.Output.InsertMode)
	// 0 means "not in this config" (or an old one) rather than "type
	// instantly" — a literal zero delay makes several toolkits drop
	// characters, so treat it as unset.
	if cfg.Output.TypeDelayMs <= 0 {
		cfg.Output.TypeDelayMs = defaultTypeDelayMs
	}

	expandPaths(&cfg)
	return cfg, nil
}

// defaultTypeDelayMs is the per-keystroke pause for the typing route. It
// is the whole cost of a long dictation — the text arrives at this rate,
// character by character — so it stays as low as toolkits tolerate. Raise
// it if an application drops characters out of a long phrase.
const defaultTypeDelayMs = 1

func expandPaths(cfg *Config) {
	cfg.Whisper.ModelPath = expandPath(cfg.Whisper.ModelPath)
}

func expandPath(path string) string {
	path = os.ExpandEnv(path)
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return path
	}
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

func writeDefault(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return toml.NewEncoder(f).Encode(defaults())
}

// DefaultPath returns the platform-correct path to murrly's config.toml.
func DefaultPath() (string, error) {
	return paths.ConfigFile()
}
