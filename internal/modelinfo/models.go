// Package modelinfo lists the speech models Murrly knows how to pick
// from in the menu UI. Shared between the dock menu (macOS) and the
// tray menu (both platforms).
package modelinfo

// Available models, ordered from strongest quality to lightest.
var Available = []string{
	GigaAMMultilingualV2,
	GigaAMV4,
	ParakeetUltra,
	"large-v3-turbo",
	"large-v3-turbo-q5_0",
	"medium-q5_0",
	"small-q5_1",
	Parakeet,
}

const (
	GigaAMMultilingualV2 = "gigaam-multilingual-v2"
	GigaAMV4             = "gigaam-v4"
	ParakeetUltra        = "parakeet-ultra"
	Parakeet             = "parakeet-v3"
)

// IsGigaAM reports whether name selects one of the transcribe.cpp GGUF models
// (GigaAM-v4, GigaAM-Multilingual-v2, or Parakeet Ultra).
func IsGigaAM(name string) bool {
	return name == GigaAMMultilingualV2 || name == GigaAMV4 || name == ParakeetUltra
}

// IsWhisper reports whether name is a whisper.cpp ggml-<name>.bin checkpoint.
func IsWhisper(name string) bool {
	return name != Parakeet && !IsGigaAM(name)
}

// Labels are short user-visible descriptions for each model - paired with
// Available by name.
var Labels = map[string]string{
	GigaAMMultilingualV2:  "gigaam-multilingual-v2 (1.5 ГБ, F16, GPU, 21 язык)",
	GigaAMV4:              "gigaam-v4 (460 МБ, F16, GPU, только Ru+En, быстрее)",
	ParakeetUltra:         "parakeet-ultra (1.3 ГБ, F16, GPU, 25 языков + VAD)",
	"large-v3-turbo":      "large-v3-turbo (1.5 ГБ, быстрее)",
	"large-v3-turbo-q5_0": "large-v3-turbo-q5_0 (550 МБ, быстро, меньше галлюцинаций)",
	"medium-q5_0":         "medium-q5_0 (540 МБ, для процессора)",
	"small-q5_1":          "small-q5_1 (180 МБ, самая быстрая, путает язык)",
	Parakeet:              "parakeet-v3 (620 МБ, процессор, устаревшая)",
}
