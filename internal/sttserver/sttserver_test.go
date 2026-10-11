package sttserver

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

type fakeTranscriber struct {
	got []float32
}

func (f *fakeTranscriber) Transcribe(pcm []float32) (string, error) {
	f.got = pcm
	return "привет мир", nil
}

// wav16 builds a mono 16-bit PCM WAV of a sine tone (or silence at amp 0).
func wav16(rate int, seconds float64, amp float64) []byte {
	n := int(float64(rate) * seconds)
	var data bytes.Buffer
	for i := 0; i < n; i++ {
		v := int16(amp * 32767 * math.Sin(2*math.Pi*440*float64(i)/float64(rate)))
		binary.Write(&data, binary.LittleEndian, v)
	}
	var b bytes.Buffer
	w := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	w(uint32(36 + data.Len()))
	b.WriteString("WAVEfmt ")
	w(uint32(16))
	w(uint16(1))
	w(uint16(1))
	w(uint32(rate))
	w(uint32(rate * 2))
	w(uint16(2))
	w(uint16(16))
	b.WriteString("data")
	w(uint32(data.Len()))
	b.Write(data.Bytes())
	return b.Bytes()
}

func post(t *testing.T, h http.Handler, audio []byte) (int, map[string]any) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", "speech.wav")
	part.Write(audio)
	mw.WriteField("language", "ru")
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/inference", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func needFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
}

func TestInferenceResamplesAndFilters(t *testing.T) {
	needFFmpeg(t)
	tr := &fakeTranscriber{}
	h := Handler(tr, strings.ToUpper)
	// 44.1 kHz input must arrive at the recogniser as 16 kHz: one second
	// of audio → ~16000 samples.
	code, out := post(t, h, wav16(44100, 1, 0.5))
	if code != http.StatusOK {
		t.Fatalf("status %d: %v", code, out)
	}
	if out["text"] != "ПРИВЕТ МИР" {
		t.Fatalf("post filter not applied: %v", out)
	}
	if n := len(tr.got); n < 15800 || n > 16200 {
		t.Fatalf("expected ~16000 samples at 16 kHz, got %d", n)
	}
}

func TestInferenceSilenceSkipsRecogniser(t *testing.T) {
	needFFmpeg(t)
	tr := &fakeTranscriber{}
	code, out := post(t, Handler(tr, nil), wav16(16000, 1, 0))
	if code != http.StatusOK || out["text"] != "" {
		t.Fatalf("silence: status %d, %v", code, out)
	}
	if tr.got != nil {
		t.Fatal("recogniser must not run on silence")
	}
}

func TestInferenceRejectsGarbage(t *testing.T) {
	needFFmpeg(t)
	code, out := post(t, Handler(&fakeTranscriber{}, nil), []byte("not audio at all"))
	if code != http.StatusBadRequest || out["error"] == nil {
		t.Fatalf("garbage: status %d, %v", code, out)
	}
}

func TestHealth(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler(&fakeTranscriber{}, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("health status %d", rec.Code)
	}
}
