package multiinfer

import (
	"sort"
	"strings"
	"unicode"

	"github.com/tertiumorganum1/murrly/internal/crossjudge"
)

// ScoreMode selects WHICH metric ranks the variants and picks the one to
// insert.
type ScoreMode int

const (
	// ScoreCombined - model confidence + our cross score + batch consensus.
	ScoreCombined ScoreMode = iota
	// ScoreConfidence - the model's mean per-token probability only.
	ScoreConfidence
	// ScoreHeuristic - our cross score + batch consensus.
	ScoreHeuristic
)

// ParseScoreMode maps a config string to a ScoreMode, defaulting to
// combined for empty/unknown values.
func ParseScoreMode(s string) ScoreMode {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "confidence", "whisper", "probability":
		return ScoreConfidence
	case "heuristic", "empirical", "text", "ours", "cross":
		return ScoreHeuristic
	default:
		return ScoreCombined
	}
}

// String is the canonical config token for a mode.
func (m ScoreMode) String() string {
	switch m {
	case ScoreConfidence:
		return "confidence"
	case ScoreHeuristic:
		return "heuristic"
	default:
		return "combined"
	}
}

const crossNormDivisor = 3.0

// score ranks a single candidate in isolation.
func score(text string, confidence float64, mode ScoreMode) float64 {
	switch mode {
	case ScoreConfidence:
		return clamp01(confidence)
	case ScoreHeuristic:
		return crossjudge.Score(text, "")
	default:
		return 0.65*clamp01(confidence) + 0.35*clamp01(crossjudge.Score(text, "")/crossNormDivisor)
	}
}

/*
applyBatchConsensus вычисляет подтвержденное ядро речи (слова, встретившиеся
минимум в двух проходах пакета, либо входящие в технический словарь) и
штрафует варианты за фантомные вставки поверх этого ядра.

Схема выделения подтвержденного ядра (medCorroborated) при независимых сбоях:

  Проход 1: [Я взял модель] + «А что-то у нас есть?»   -> ядро=3, хвост df=1 (+4 слова)
  Проход 2: [Я взял модель] + Следующий вопрос. Нет.   -> ядро=3, хвост df=1 (+3 слова)
  Проход 3: [Я взял модель]                            -> ядро=3, хвост df=1 ( 0 слов)

Даже если сразу два прохода из трех добавили разные галлюцинации, их мусорные
вставки не пересекаются друг с другом (df=1), поэтому размер подтвержденного
ядра остается равным 3, и чистый проход 3 уверенно занимает первое место.
Одиночная замена одного слова (орфографическая вариация "4-битная" /
"четырехбитная") допускает +1 неподтвержденный токен без штрафа.
*/
func applyBatchConsensus(cands []Candidate, mode ScoreMode) {
	if len(cands) < 2 || mode == ScoreConfidence {
		return
	}

	tokLists := make([][]string, len(cands))
	lengths := make([]int, len(cands))
	df := make(map[string]int)

	for i, c := range cands {
		toks := normalizedWords(c.Text)
		tokLists[i] = toks
		lengths[i] = len(toks)
		seen := make(map[string]bool, len(toks))
		for _, w := range toks {
			if !seen[w] {
				seen[w] = true
				df[w]++
			}
		}
	}

	corroborated := make([]int, len(cands))
	for i, toks := range tokLists {
		for _, w := range toks {
			if df[w] >= 2 || crossjudge.IsKnownTerm(w) {
				corroborated[i]++
			}
		}
	}
	sortedCore := append([]int(nil), corroborated...)
	sort.Ints(sortedCore)
	medCore := sortedCore[len(sortedCore)/2]

	perWordPenalty := 0.14
	truncPenalty := 0.45
	if mode == ScoreHeuristic {
		perWordPenalty = 0.85
		truncPenalty = 2.50
	}

	for i := range cands {
		if medCore >= 5 && float64(lengths[i]) < 0.60*float64(medCore) {
			cands[i].Score -= truncPenalty
			continue
		}
		uncorroborated := 0
		for _, w := range tokLists[i] {
			if len([]rune(w)) < 2 || crossjudge.IsKnownTerm(w) {
				continue
			}
			if df[w] == 1 {
				uncorroborated++
			}
		}
		// Allow a 1-for-1 single-word spelling variation without penalty.
		excessOverCore := lengths[i] - (medCore + 1)
		if excessOverCore <= 0 || uncorroborated < 2 {
			continue
		}
		fabricated := uncorroborated
		if excessOverCore+1 < fabricated {
			fabricated = excessOverCore + 1
		}
		cands[i].Score -= perWordPenalty * float64(fabricated)
		if mode == ScoreCombined {
			cands[i].Score = clamp01(cands[i].Score)
		}
	}
}

func normalizedWords(text string) []string {
	raw := strings.Fields(text)
	out := make([]string, 0, len(raw))
	for _, w := range raw {
		var b strings.Builder
		for _, r := range w {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				b.WriteRune(unicode.ToLower(r))
			}
		}
		if s := b.String(); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
