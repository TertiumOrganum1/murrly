package main

import (
	"sync"

	"github.com/tertiumorganum1/murrly/internal/app"
	"github.com/tertiumorganum1/murrly/internal/gigaam"
	"github.com/tertiumorganum1/murrly/internal/parakeet"
)

// engineSwitch is the single place that knows which recogniser a dictation goes
// to. Everything downstream sees one app.Transcriber and cannot tell which
// engine produced the phrase.
type engineSwitch struct {
	mu       sync.RWMutex
	whisper  app.Transcriber
	multi    app.MultiTranscriber // nil when no variant runner was built
	parakeet *parakeet.Recognizer // non-nil while Parakeet is the chosen model
	gigaam   *gigaam.Recognizer   // non-nil while GigaAM (CUDA/CPU) is active
}

// Transcribe implements app.Transcriber.
func (e *engineSwitch) Transcribe(pcm []float32) (string, error) {
	e.mu.RLock()
	g, p, w := e.gigaam, e.parakeet, e.whisper
	e.mu.RUnlock()
	if g != nil {
		return g.Transcribe(pcm)
	}
	if p != nil {
		return p.Transcribe(pcm)
	}
	return w.Transcribe(pcm)
}

// Run implements app.MultiTranscriber. Transducer engines (GigaAM, Parakeet)
// decode deterministically in a single pass without silence-shift variants.
func (e *engineSwitch) Run(pcm []float32, leadOffsetSec float64) []app.Variant {
	e.mu.RLock()
	g, p, m := e.gigaam, e.parakeet, e.multi
	e.mu.RUnlock()
	if g != nil {
		text, err := g.Transcribe(pcm)
		if err != nil || text == "" {
			return nil
		}
		return []app.Variant{{
			Text:       text,
			Score:      1,
			Confidence: 1,
			Model:      app.ModelGigaAM,
		}}
	}
	if p != nil {
		text, err := p.Transcribe(pcm)
		if err != nil || text == "" {
			return nil
		}
		return []app.Variant{{
			Text:  text,
			Score: 1,
			Model: app.ModelParakeet,
		}}
	}
	if m == nil {
		return nil
	}
	return m.Run(pcm, leadOffsetSec)
}

// Count implements app.MultiTranscriber.
func (e *engineSwitch) Count() int {
	e.mu.RLock()
	g, p, m := e.gigaam, e.parakeet, e.multi
	e.mu.RUnlock()
	if g != nil || p != nil || m == nil {
		return 1
	}
	return m.Count()
}

// UseParakeet routes subsequent dictations to p (nil clears Parakeet) and
// returns the previous Parakeet recogniser.
func (e *engineSwitch) UseParakeet(p *parakeet.Recognizer) *parakeet.Recognizer {
	e.mu.Lock()
	defer e.mu.Unlock()
	old := e.parakeet
	e.parakeet = p
	return old
}

// UseGigaAM routes subsequent dictations to g (nil clears GigaAM) and
// returns the previous GigaAM recogniser.
func (e *engineSwitch) UseGigaAM(g *gigaam.Recognizer) *gigaam.Recognizer {
	e.mu.Lock()
	defer e.mu.Unlock()
	old := e.gigaam
	e.gigaam = g
	return old
}

// ActiveGigaAM returns the currently active GigaAM recogniser, or nil.
func (e *engineSwitch) ActiveGigaAM() *gigaam.Recognizer {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.gigaam
}
