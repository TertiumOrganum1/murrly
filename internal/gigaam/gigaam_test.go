package gigaam

import (
	"encoding/binary"
	"math"
	"os"
	"testing"

	"github.com/tertiumorganum1/murrly/internal/modelinfo"
)

func loadWav16kMono(path string) ([]float32, error) {
	b, err := os.ReadFile(path)
	if err != nil || len(b) < 44 {
		return nil, os.ErrInvalid
	}
	audioFormat := binary.LittleEndian.Uint16(b[20:22])
	for i := 12; i+8 <= len(b); {
		id := string(b[i : i+4])
		sz := int(binary.LittleEndian.Uint32(b[i+4 : i+8]))
		if id == "data" && i+8+sz <= len(b) {
			payload := b[i+8 : i+8+sz]
			if audioFormat == 3 {
				out := make([]float32, len(payload)/4)
				for j := range out {
					out[j] = math.Float32frombits(binary.LittleEndian.Uint32(payload[j*4 : j*4+4]))
				}
				return out, nil
			}
			out := make([]float32, len(payload)/2)
			for j := range out {
				s := int16(binary.LittleEndian.Uint16(payload[j*2 : j*2+2]))
				out[j] = float32(s) / 32768.0
			}
			return out, nil
		}
		i += 8 + sz
		if sz%2 == 1 {
			i++
		}
	}
	return nil, os.ErrInvalid
}

func TestGigaAMCUDAInference(t *testing.T) {
	sample := make([]float32, 16000)
	if wavPath := os.Getenv("MURRLY_TEST_WAV"); wavPath != "" {
		if pcm, err := loadWav16kMono(wavPath); err == nil && len(pcm) > 0 {
			if len(pcm) > 16000*20 {
				pcm = pcm[:16000*20]
			}
			sample = pcm
		}
	}
	for _, name := range []string{modelinfo.GigaAMV4, modelinfo.GigaAMMultilingualV2, modelinfo.ParakeetUltra} {
		if !Present(name) {
			t.Skipf("%s or libtranscribe_bundle.so not present yet", name)
		}
		rec, err := New(name, true)
		if err != nil {
			t.Fatalf("New(%s, gpu=true): %v", name, err)
		}
		if !rec.UseGPU() {
			_ = rec.Close()
			t.Fatalf("%s did not bind to CUDA backend", name)
		}
		text, err := rec.Transcribe(sample)
		_ = rec.Close()
		if err != nil {
			t.Fatalf("Transcribe(%s): %v", name, err)
		}
		t.Logf("%s (gpu=%v) -> %q", name, rec.UseGPU(), text)
	}
}
