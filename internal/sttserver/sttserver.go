// Package sttserver exposes the loaded recogniser over local HTTP, so other
// programs on the machine can transcribe audio with the model Murrly already
// holds in VRAM instead of loading a second copy of their own.
//
// The protocol mirrors whisper.cpp's whisper-server, so a client written for
// it works unchanged: POST /inference with the audio in multipart field "file",
// answer {"text": "..."}. Other whisper-server form fields (language,
// temperature, response_format) are accepted and ignored — the recogniser runs
// with Murrly's own settings, which is the point: the same model, initial
// prompt and hallucination filtering as F12 dictation.
//
// Any container ffmpeg can decode is accepted (browser webm/opus, mp4/aac,
// wav, ...): the audio is converted to mono 16 kHz float32 by an ffmpeg
// subprocess, so ffmpeg must be on PATH.
package sttserver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"time"
)

// Transcriber is the recogniser behind the endpoint. Murrly passes its engine
// switch, so requests follow whichever model is picked in the tray, and the
// engine's own locking serialises them with F12 dictations.
type Transcriber interface {
	Transcribe(pcm []float32) (string, error)
}

const (
	sampleRateHz = 16000
	// maxUpload caps the request body: ten minutes of webm/opus is a few MB,
	// uncompressed wav of the same length about 20 MB.
	maxUpload = 64 << 20
	// silencePeak mirrors app.silenceThreshold: a recording whose loudest
	// sample stays below it is a muted mic, not speech, and Whisper would
	// only invent subtitles over it.
	silencePeak   = 0.01
	decodeTimeout = 60 * time.Second
)

// Start listens on addr and serves in the background. post, when non-nil, is
// applied to every transcript before it is returned (Murrly passes the
// profanity filter, so the tray toggle covers this route too).
func Start(addr string, tr Transcriber, post func(string) string) (*http.Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: Handler(tr, post), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("sttserver: %v", err)
		}
	}()
	log.Printf("sttserver: listening on http://%s/inference", ln.Addr())
	return srv, nil
}

// Handler is the HTTP side of Start, separate for tests.
func Handler(tr Transcriber, post func(string) string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "engine": "murrly"})
	})
	mux.HandleFunc("/inference", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST only"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxUpload)
		file, _, err := r.FormFile("file")
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "no audio in field \"file\": " + err.Error()})
			return
		}
		defer file.Close()
		audio, err := io.ReadAll(file)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		started := time.Now()
		ctx, cancel := context.WithTimeout(r.Context(), decodeTimeout)
		defer cancel()
		pcm, err := Decode(ctx, audio)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		audioSec := float64(len(pcm)) / sampleRateHz
		if peak(pcm) < silencePeak {
			log.Printf("sttserver: %.2fs of silence, nothing to recognise", audioSec)
			writeJSON(w, http.StatusOK, map[string]any{"text": ""})
			return
		}
		// A client that hung up while ffmpeg ran gets nothing from the answer;
		// don't queue its audio in front of the next F12 dictation.
		if err := r.Context().Err(); err != nil {
			log.Printf("sttserver: client gone before recognition (%v), %.2fs dropped", err, audioSec)
			return
		}
		text, err := tr.Transcribe(pcm)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if post != nil {
			text = post(text)
		}
		log.Printf("sttserver: audio=%.2fs took=%dms: %q", audioSec, time.Since(started).Milliseconds(), text)
		writeJSON(w, http.StatusOK, map[string]any{"text": text})
	})
	return mux
}

// Decode converts any audio ffmpeg understands into mono 16 kHz float32 PCM.
func Decode(ctx context.Context, audio []byte) ([]float32, error) {
	if len(audio) == 0 {
		return nil, errors.New("empty audio")
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
		"-i", "pipe:0", "-ac", "1", "-ar", fmt.Sprint(sampleRateHz), "-f", "f32le", "pipe:1")
	cmd.Stdin = bytes.NewReader(audio)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return pcmFromF32LE(out.Bytes()), nil
}

func pcmFromF32LE(raw []byte) []float32 {
	pcm := make([]float32, len(raw)/4)
	for i := range pcm {
		pcm[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
	}
	return pcm
}

func peak(pcm []float32) float32 {
	var m float32
	for _, s := range pcm {
		if s < 0 {
			s = -s
		}
		if s > m {
			m = s
		}
	}
	return m
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
