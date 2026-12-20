//go:build !linux

package gigaam

import "fmt"

type Recognizer struct{}

func FilePath(modelName string) (string, error) {
	return "", fmt.Errorf("gigaam: supported on Linux/CUDA only")
}

func Present(modelName string) bool { return false }

func New(modelName string, useGPU bool) (*Recognizer, error) {
	return nil, fmt.Errorf("gigaam: supported on Linux/CUDA only")
}

func (r *Recognizer) Name() string      { return "" }
func (r *Recognizer) ModelPath() string { return "" }
func (r *Recognizer) UseGPU() bool      { return false }
func (r *Recognizer) Transcribe(pcm []float32) (string, error) {
	return "", fmt.Errorf("gigaam: unsupported platform")
}
func (r *Recognizer) Close() error { return nil }
