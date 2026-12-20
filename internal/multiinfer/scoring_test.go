package multiinfer

import (
	"sort"
	"testing"

	"github.com/tertiumorganum1/murrly/internal/crossjudge"
)

func TestScoreConfidenceMode(t *testing.T) {
	text := "Мы обсуждаем Docker и Kubernetes."
	if got := score(text, 0.42, ScoreConfidence); got != clamp01(0.42) {
		t.Errorf("confidence mode = %.3f, want %.3f", got, 0.42)
	}
}

func TestScoreHeuristicModeIsOurCrossScore(t *testing.T) {
	text := "Мы обсуждаем Docker и Kubernetes."
	if got := score(text, 0.42, ScoreHeuristic); got != crossjudge.Score(text, "") {
		t.Errorf("heuristic mode = %.3f, want cross score %.3f", got, crossjudge.Score(text, ""))
	}
}

func TestScoreCombinedUsesConfidence(t *testing.T) {
	text := "Мы обсуждаем Docker и Kubernetes."
	low := score(text, 0.2, ScoreCombined)
	high := score(text, 0.9, ScoreCombined)
	if high <= low {
		t.Errorf("combined should rise with confidence: low=%.3f high=%.3f", low, high)
	}
}

func TestBatchConsensusDemotesHallucinatedInsertions(t *testing.T) {
	for _, mode := range []ScoreMode{ScoreCombined, ScoreHeuristic} {
		cands := []Candidate{
			{
				Index:      0,
				Text:       "Михаил Барбардов, JR.: Так, а можешь себе как-то записать скилл для формирования вот таких опросников?",
				Confidence: 0.75,
			},
			{
				Index:      1,
				Text:       "Так, а можешь себе как-то записать скилл для формирования вот таких опросников?",
				Confidence: 0.93,
			},
			{
				Index:      2,
				Text:       "А можешь себе записать скилл для формирования таких опросников?",
				Confidence: 0.86,
			},
		}
		for i := range cands {
			cands[i].Score = score(cands[i].Text, cands[i].Confidence, mode)
		}
		applyBatchConsensus(cands, mode)
		sort.SliceStable(cands, func(a, b int) bool { return cands[a].Score > cands[b].Score })
		if cands[0].Index != 1 {
			t.Fatalf("mode %s: expected clean variant #1 first, got #%d (%q, score=%.3f)",
				mode, cands[0].Index, cands[0].Text, cands[0].Score)
		}
	}
}

func TestBatchConsensusDemotesMidSentenceHallucination(t *testing.T) {
	for _, mode := range []ScoreMode{ScoreCombined, ScoreHeuristic} {
		cands := []Candidate{
			{
				Index:      0,
				Text:       "Я взял ее для смешанного русского с техническими терминами. «А что-то у нас есть?» Она очень много лажает.",
				Confidence: 0.85,
			},
			{
				Index:      1,
				Text:       "Я взял ее для смешанного русского с техническими терминами. Она очень много лажает. Следующий вопрос. У нас нет.",
				Confidence: 0.81,
			},
			{
				Index:      2,
				Text:       "Я взял ее для смешанного русского с техническими терминами. Она очень много лажает.",
				Confidence: 0.87,
			},
		}
		for i := range cands {
			cands[i].Score = score(cands[i].Text, cands[i].Confidence, mode)
		}
		applyBatchConsensus(cands, mode)
		sort.SliceStable(cands, func(a, b int) bool { return cands[a].Score > cands[b].Score })
		if cands[0].Index != 2 {
			t.Fatalf("mode %s: expected clean variant #2 first, got #%d (%q, score=%.3f)",
				mode, cands[0].Index, cands[0].Text, cands[0].Score)
		}
	}
}

func TestParseScoreMode(t *testing.T) {
	cases := map[string]ScoreMode{
		"":             ScoreCombined,
		"combined":     ScoreCombined,
		"garbage":      ScoreCombined,
		"confidence":   ScoreConfidence,
		"Whisper":      ScoreConfidence,
		"heuristic":    ScoreHeuristic,
		"  empirical ": ScoreHeuristic,
		"ours":         ScoreHeuristic,
	}
	for in, want := range cases {
		if got := ParseScoreMode(in); got != want {
			t.Errorf("ParseScoreMode(%q) = %v, want %v", in, got, want)
		}
	}
	for _, m := range []ScoreMode{ScoreCombined, ScoreConfidence, ScoreHeuristic} {
		if ParseScoreMode(m.String()) != m {
			t.Errorf("round-trip %v -> %q failed", m, m.String())
		}
	}
}

func TestPadPCM(t *testing.T) {
	in := []float32{1, 2, 3}
	out := padPCM(in, 1.0, 0.5) // 1s lead = 16000, 0.5s trail = 8000
	wantLen := 16000 + 3 + 8000
	if len(out) != wantLen {
		t.Fatalf("padded length = %d, want %d", len(out), wantLen)
	}
	if out[16000] != 1 || out[16001] != 2 || out[16002] != 3 {
		t.Errorf("original samples not preserved at offset 16000")
	}
	if out[0] != 0 || out[len(out)-1] != 0 {
		t.Errorf("pad regions should be zero")
	}
}
