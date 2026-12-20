// Package crossjudge scores a transcription candidate on cheap, applied,
// cosmetic signals - no external dictionary. It rates which candidate reads as
// a clean decode without rewarding Whisper subtitle hallucinations.
package crossjudge

import (
	"strings"
	"unicode"
)

// knownTerms is a compact whitelist of technical terms expected in Latin.
var knownTerms = map[string]bool{
	"rabbitmq": true, "kafka": true, "kubernetes": true, "k8s": true,
	"docker": true, "postgresql": true, "postgres": true, "redis": true,
	"grpc": true, "rest": true, "graphql": true, "prometheus": true,
	"grafana": true, "nginx": true, "react": true, "typescript": true,
	"javascript": true, "nodejs": true, "elasticsearch": true, "clickhouse": true,
	"mongodb": true, "terraform": true, "ansible": true, "helm": true,
	"envoy": true, "istio": true, "jaeger": true, "opentelemetry": true,
	"websocket": true, "json": true, "yaml": true, "kotlin": true, "golang": true,
	"qwen": true, "deepseek": true, "gpt": true, "claude": true, "codex": true,
	"antigravity": true, "frostpi": true, "userver": true, "manifold": true,
	"qdrant": true, "whisper": true, "parakeet": true, "cuda": true, "onnx": true,
	"linux": true, "systemd": true, "git": true, "html": true, "css": true,
	"python": true, "rust": true, "cmake": true, "ddd": true,
	"microservices": true, "middleware": true, "observability": true,
}

// IsKnownTerm reports whether w (ignoring surrounding punctuation and case)
// belongs to the technical Latin glossary.
func IsKnownTerm(w string) bool {
	return knownTerms[lettersLower(w)]
}

/*
Score оценивает структурную чистоту распознанной фразы.

Профиль полезности плотности пунктуации (знаков на слово):

  Балл
  +0.6 |        .----------- плато естественной русской речи (0.18 - 0.42)
       |       /             лишние запятые и вопросы больше не дают бонуса
  +0.0 |------'              \
       |                      \--- штраф за спам титров ("JR.:", "Нет. Нет.")
       +-------------------------------------------------> знаков / слово
       0.0   0.22           0.42                        1.0

Насыщение на уровне 0.22 сохраняет преимущество нормальной пунктуации над
плоским fast-mode потоком без знаков препинания, но лишает субтитровые
вставки возможности выиграть отбор за счет двоеточий, кавычек и титров.
*/
func Score(text, other string) float64 {
	t := strings.TrimSpace(text)
	words := strings.Fields(t)
	if len(words) == 0 {
		return -1e9
	}
	s := 0.0
	lat := latinRatio(t)
	if lat > 0.35 {
		lat = 0.35
	}
	s += 2.0 * lat                          // 1. runglish preserved (saturated)
	s += punctScore(t, len(words))          // 2. natural punctuation (saturated, spam penalised)
	if hasUpper(t) {                        // 3. has capital letters
		s += 1.0
	}
	s -= 2.0 * float64(stutterRuns(words))  // 4. adjacent repeated words = stutter loop
	s -= 3.0 * junkRatio(words)             // 6. single-letter / non-letter junk tokens
	s -= subtitleArtifactPenalty(t, words)  // 8. speaker tags ("Name:") and TV-subtitle quotes
	if h := knownTermHits(words); h > 0 {   // 7. recognised real terms (capped)
		if h > 4 {
			h = 4
		}
		s += 0.6 * float64(h)
	}
	// 5. relative length: penalise both severe truncation and bolted-on hallucinations.
	if o := len([]rune(strings.TrimSpace(other))); o > 0 {
		cur := len([]rune(t))
		ratio := float64(cur) / float64(o)
		if ratio < 0.6 {
			s -= 3.0
		} else if ratio > 1.30 && cur-o >= 15 {
			s -= 2.5
		}
	}
	return s
}

// Better reports whether a is at least as good as b (a wins ties).
func Better(a, b string) bool { return Score(a, b) >= Score(b, a) }

func latinRatio(text string) float64 {
	var latin, letters int
	for _, r := range text {
		if !unicode.IsLetter(r) {
			continue
		}
		letters++
		if unicode.Is(unicode.Latin, r) {
			latin++
		}
	}
	if letters == 0 {
		return 0
	}
	return float64(latin) / float64(letters)
}

func punctScore(text string, words int) float64 {
	if words == 0 {
		return 0
	}
	n := strings.Count(text, ".") + strings.Count(text, ",") +
		strings.Count(text, "!") + strings.Count(text, "?") +
		strings.Count(text, ";") + strings.Count(text, ":")
	d := float64(n) / float64(words)
	const naturalPlateau = 0.22
	useful := d
	if useful > naturalPlateau {
		useful = naturalPlateau
	}
	score := 0.6 * (useful / naturalPlateau)
	if words >= 4 && d > 0.42 {
		score -= 2.0 * (d - 0.42)
	}
	return score
}

func subtitleArtifactPenalty(text string, words []string) float64 {
	penalty := 0.0
	// Whisper inserts guillemets around phantom TV-dialogue lines («А что-то у нас есть?»).
	if strings.ContainsRune(text, '«') || strings.ContainsRune(text, '»') {
		penalty += 0.8
	}
	// Speaker credit at the start of an utterance ("Михаил Барбардов, JR.: Так...").
	limit := len(words)
	if limit > 4 {
		limit = 4
	}
	for i := 0; i < limit; i++ {
		if strings.HasSuffix(words[i], ":") && hasUpper(words[0]) {
			penalty += 1.8
			break
		}
	}
	return penalty
}

func hasUpper(text string) bool {
	for _, r := range text {
		if unicode.IsUpper(r) {
			return true
		}
	}
	return false
}

// stutterRuns counts adjacent duplicate words (case-insensitive).
func stutterRuns(words []string) int {
	n := 0
	for i := 1; i < len(words); i++ {
		if strings.EqualFold(words[i], words[i-1]) {
			n++
		}
	}
	return n
}

// junkRatio is the fraction of tokens that are a single letter or contain no
// letters at all - a marker of garbled decode. Common Russian one-letter
// prepositions/conjunctions are excluded so natural speech is not penalised.
func junkRatio(words []string) float64 {
	if len(words) == 0 {
		return 0
	}
	junk := 0
	for _, w := range words {
		if isJunk(w) {
			junk++
		}
	}
	return float64(junk) / float64(len(words))
}

var validSingleLetterWords = map[string]bool{
	"а": true, "в": true, "и": true, "к": true, "о": true,
	"с": true, "у": true, "я": true,
}

func isJunk(w string) bool {
	letters := 0
	var only rune
	for _, r := range w {
		if unicode.IsLetter(r) {
			letters++
			only = unicode.ToLower(r)
		}
	}
	if letters == 0 {
		for _, r := range w {
			if unicode.IsDigit(r) {
				return false
			}
		}
		return true
	}
	if letters == 1 {
		return !validSingleLetterWords[string(only)]
	}
	return false
}

func knownTermHits(words []string) int {
	hits := 0
	for _, w := range words {
		if knownTerms[lettersLower(w)] {
			hits++
		}
	}
	return hits
}

func lettersLower(w string) string {
	var b strings.Builder
	for _, r := range w {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}
