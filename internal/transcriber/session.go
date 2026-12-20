package transcriber

import (
	"fmt"
	"strings"
	"sync"

	whisper "github.com/ggerganov/whisper.cpp/bindings/go/pkg/whisper"
)

// Model is a loaded Whisper model, shareable across many Sessions.
// Sessions created from one Model share its weights in VRAM - only the
// per-session KV cache and compute buffers are duplicated.
type Model struct {
	m whisper.Model
}

// OpenModel loads the model weights, into VRAM when useGPU is true and into
// system memory otherwise. Call Close to release.
func OpenModel(path string, useGPU bool) (*Model, error) {
	m, err := whisper.NewWithGPU(path, useGPU)
	if err != nil {
		return nil, fmt.Errorf("load model %s: %w", path, err)
	}
	return &Model{m: m}, nil
}

// Close releases the model weights. Sessions created from it must not be
// used afterward.
func (mm *Model) Close() error { return mm.m.Close() }

// Session is a single inference context bound to a Model.
type Session struct {
	ctx whisper.Context
	mu  sync.Mutex
}

// NewSession allocates and configures an inference context from the model.
func (mm *Model) NewSession(cfg Config) (*Session, error) {
	ctx, err := mm.m.NewContext()
	if err != nil {
		return nil, fmt.Errorf("new context: %w", err)
	}
	if err := configureContext(ctx, cfg); err != nil {
		return nil, err
	}
	return &Session{ctx: ctx}, nil
}

// Run does one inference pass over unpadded PCM and returns the post-processed
// text plus a confidence score in [0,1].
func (s *Session) Run(pcm []float32) (text string, confidence float64, err error) {
	return s.RunWindow(pcm, 0, 0)
}

/*
RunWindow выполняет декодирование буфера со сдвигом и отсекает фантомные
сегменты, сгенерированные внутри искусственных полей тишины.

Механика временной фильтрации сегментов при сдвиге сетки Whisper:

  Буфер PCM:  |--- тишина (lead) ---|====== живая речь ======|--- хвост ---|
  Ось времени: 0              speechStartSec           speechEndSec       T
                    [галлюцинация]      [реальные сегменты]     [эхо титров]
                       seg.End <= S+e      остаются в потоке     seg.Start >= E-e
                         (отбросить)                               (отбросить)

Такой контур сохраняет фазовый сдвиг мел-спектрограммы и позиционных
эмбеддингов внутри 30-секундного окна энкодера, но не позволяет декодеру
вставить субтитровые штампы в заведомо немые краевые интервалы.
*/
func (s *Session) RunWindow(pcm []float32, speechStartSec, speechEndSec float64) (text string, confidence float64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ctx.Process(pcm, nil, nil, nil); err != nil {
		return "", 0, fmt.Errorf("process: %w", err)
	}

	const (
		leadSlackSec  = 0.08
		trailSlackSec = 0.05
	)

	var segs []string
	var sumTextP, sumAllP float64
	var nTextTok, nAllTok int
	for {
		seg, segErr := s.ctx.NextSegment()
		if segErr != nil {
			break
		}
		if speechStartSec > 0.10 && seg.End > 0 && seg.End.Seconds() <= speechStartSec+leadSlackSec {
			continue
		}
		if speechEndSec > 0 && seg.Start.Seconds() >= speechEndSec-trailSlackSec {
			continue
		}
		if shouldDropNoSpeechSegment(s.ctx, seg) {
			continue
		}
		if txt := strings.TrimSpace(seg.Text); txt != "" {
			segs = append(segs, txt)
		}
		for _, tok := range seg.Tokens {
			sumAllP += float64(tok.P)
			nAllTok++
			if s.ctx.IsText(tok) {
				sumTextP += float64(tok.P)
				nTextTok++
			}
		}
	}

	conf := 0.0
	if nTextTok > 0 {
		conf = sumTextP / float64(nTextTok)
	} else if nAllTok > 0 {
		conf = sumAllP / float64(nAllTok)
	}
	return formatSegments(segs), conf, nil
}
