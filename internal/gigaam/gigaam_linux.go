//go:build linux

/*
Package gigaam запускает модели семейства GigaAM (GigaAM-v4 e2e-RNN-T и
GigaAM-Multilingual-v2 e2e-RNN-T) в формате GGUF на видеокарте (CUDA) или
процессоре через нативную библиотеку transcribe.cpp.

Изоляция символов ggml внутри одного процесса Go:

  +----------------------- процесс murrly -----------------------+
  |                                                              |
  |  [whisper.cpp static]          [libtranscribe_bundle.so]     |
  |   свой граф ggml/CUDA           dlopen(RTLD_LOCAL|RTLD_NOW)  |
  |   символы в бинарнике           -Wl,-Bsymbolic + version map |
  |                                 наружу видны только          |
  |                                 transcribe_*                 |
  +--------------------------------------------------------------+

Такая загрузка через RTLD_LOCAL исключает пересечение таблиц символов двух
разных версий ggml в одном адресном пространстве и позволяет горячо
переключать видеопамять между Whisper и GigaAM без внешних Python-процессов.
*/
package gigaam

/*
#cgo LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdlib.h>
#include <transcribe.h>

typedef void (*fn_load_params_init)(struct transcribe_model_load_params *);
typedef transcribe_status (*fn_open)(const char *, const struct transcribe_model_load_params *, const struct transcribe_session_params *, struct transcribe_session **);
typedef void (*fn_close)(struct transcribe_session *);
typedef const struct transcribe_model * (*fn_get_model)(const struct transcribe_session *);
typedef const char * (*fn_model_backend)(const struct transcribe_model *);
typedef transcribe_status (*fn_run)(struct transcribe_session *, const float *, int, const struct transcribe_run_params *);
typedef const char * (*fn_full_text)(const struct transcribe_session *);
typedef const char * (*fn_status_string)(int);

struct tc_api {
	void * handle;
	fn_load_params_init load_params_init;
	fn_open             open_session;
	fn_close            close_session;
	fn_get_model        get_model;
	fn_model_backend    model_backend;
	fn_run              run;
	fn_full_text        full_text;
	fn_status_string    status_string;
};

static int tc_load_library(const char * so_path, struct tc_api * out, const char ** err_msg) {
	void * h = dlopen(so_path, RTLD_NOW | RTLD_LOCAL);
	if (!h) {
		*err_msg = dlerror();
		return -1;
	}
	out->handle           = h;
	out->load_params_init = (fn_load_params_init) dlsym(h, "transcribe_model_load_params_init");
	out->open_session     = (fn_open)             dlsym(h, "transcribe_open");
	out->close_session    = (fn_close)            dlsym(h, "transcribe_close");
	out->get_model        = (fn_get_model)        dlsym(h, "transcribe_get_model");
	out->model_backend    = (fn_model_backend)    dlsym(h, "transcribe_model_backend");
	out->run              = (fn_run)              dlsym(h, "transcribe_run");
	out->full_text        = (fn_full_text)        dlsym(h, "transcribe_full_text");
	out->status_string    = (fn_status_string)    dlsym(h, "transcribe_status_string");
	if (!out->load_params_init || !out->open_session || !out->close_session ||
	    !out->get_model || !out->model_backend || !out->run ||
	    !out->full_text || !out->status_string) {
		*err_msg = "missing transcribe_* symbols in libtranscribe_bundle.so";
		dlclose(h);
		out->handle = NULL;
		return -2;
	}
	return 0;
}

static transcribe_status tc_open(
	const struct tc_api * api,
	const char * model_path,
	int use_cuda,
	struct transcribe_session ** out_sess
) {
	struct transcribe_model_load_params lp;
	api->load_params_init(&lp);
	lp.backend = use_cuda ? TRANSCRIBE_BACKEND_CUDA : TRANSCRIBE_BACKEND_CPU;
	return api->open_session(model_path, &lp, NULL, out_sess);
}

static void tc_close(const struct tc_api * api, struct transcribe_session * sess) {
	if (sess) {
		api->close_session(sess);
	}
}

static const char * tc_backend(const struct tc_api * api, const struct transcribe_session * sess) {
	const struct transcribe_model * m = api->get_model(sess);
	if (!m) {
		return "";
	}
	return api->model_backend(m);
}

static transcribe_status tc_run(
	const struct tc_api * api,
	struct transcribe_session * sess,
	const float * pcm,
	int n_samples,
	const char ** out_text
) {
	transcribe_status st = api->run(sess, pcm, n_samples, NULL);
	if (st != TRANSCRIBE_OK) {
		return st;
	}
	*out_text = api->full_text(sess);
	return TRANSCRIBE_OK;
}

static const char * tc_err_str(const struct tc_api * api, transcribe_status st) {
	return api->status_string((int) st);
}
*/
import "C"

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/tertiumorganum1/murrly/internal/modelinfo"
	"github.com/tertiumorganum1/murrly/internal/paths"
	"github.com/tertiumorganum1/murrly/internal/transcriber"
)

const (
	sampleRateHz = 16000
	minSamples   = sampleRateHz / 10
	bundleLib    = "libtranscribe_bundle.so"
)

var (
	libOnce sync.Once
	libAPI  C.struct_tc_api
	libErr  error
)

func ensureLib() error {
	libOnce.Do(func() {
		soPath, err := locateBundleLib()
		if err != nil {
			libErr = err
			return
		}
		cPath := C.CString(soPath)
		defer C.free(unsafe.Pointer(cPath))
		var cErr *C.char
		if rc := C.tc_load_library(cPath, &libAPI, &cErr); rc != 0 {
			msg := "unknown dlopen error"
			if cErr != nil {
				msg = C.GoString(cErr)
			}
			libErr = fmt.Errorf("gigaam: dlopen %s: %s", soPath, msg)
			return
		}
		log.Printf("gigaam: загружена библиотека %s", soPath)
	})
	return libErr
}

func locateBundleLib() (string, error) {
	var candidates []string
	if env := os.Getenv("MURRLY_TRANSCRIBE_LIB"); env != "" {
		candidates = append(candidates, env)
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".local", "share", "murrly", "lib", bundleLib))
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, bundleLib),
			filepath.Join(exeDir, "..", "share", "murrly", "lib", bundleLib),
		)
	}
	if _, srcFile, _, ok := runtime.Caller(0); ok {
		repoRoot := filepath.Clean(filepath.Join(filepath.Dir(srcFile), "..", ".."))
		matches, _ := filepath.Glob(filepath.Join(repoRoot, "third_party", "transcribe.cpp", "build*", bundleLib))
		candidates = append(candidates, matches...)
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("gigaam: не найден %s (проверено %d путей)", bundleLib, len(candidates))
}

// FilePath resolves the GGUF checkpoint path for a GigaAM model short name.
func FilePath(modelName string) (string, error) {
	dir, err := paths.ModelsDir()
	if err != nil {
		return "", err
	}
	var globs []string
	switch modelName {
	case modelinfo.GigaAMMultilingualV2:
		globs = []string{
			"gigaam-multilingual-v2-e2e-rnnt-*.gguf",
			"gigaam-multilingual-v2*.gguf",
		}
	case modelinfo.GigaAMV4:
		globs = []string{
			"gigaam-v4-e2e-rnnt-*.gguf",
			"gigaam-v4*.gguf",
		}
	case modelinfo.ParakeetUltra:
		globs = []string{
			"parakeet-ultra-*.gguf",
			"parakeet-ultra*.gguf",
		}
	default:
		return "", fmt.Errorf("gigaam: неизвестная модель %q", modelName)
	}
	for _, g := range globs {
		matches, err := filepath.Glob(filepath.Join(dir, g))
		if err == nil && len(matches) > 0 {
			return matches[0], nil
		}
	}
	return "", fmt.Errorf("gigaam: нет файла %s в %s", modelName, dir)
}

// Present reports whether both the GGUF checkpoint and libtranscribe_bundle.so
// are available on disk.
func Present(modelName string) bool {
	if _, err := locateBundleLib(); err != nil {
		return false
	}
	_, err := FilePath(modelName)
	return err == nil
}

// Recognizer holds a loaded GigaAM session in transcribe.cpp.
type Recognizer struct {
	mu      sync.Mutex
	sess    *C.struct_transcribe_session
	name    string
	path    string
	useGPU  bool
	backend string
}

// New loads the named GigaAM model onto CUDA GPU (when useGPU is true) or CPU.
func New(modelName string, useGPU bool) (*Recognizer, error) {
	if err := ensureLib(); err != nil {
		return nil, err
	}
	path, err := FilePath(modelName)
	if err != nil {
		return nil, err
	}

	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))

	wantCUDA := C.int(0)
	if useGPU {
		wantCUDA = 1
	}

	t0 := time.Now()
	var sess *C.struct_transcribe_session
	st := C.tc_open(&libAPI, cPath, wantCUDA, &sess)
	if st != C.TRANSCRIBE_OK && useGPU {
		log.Printf("gigaam(%s): CUDA не открылась (%s), откат на процессор",
			modelName, C.GoString(C.tc_err_str(&libAPI, st)))
		st = C.tc_open(&libAPI, cPath, 0, &sess)
	}
	if st != C.TRANSCRIBE_OK || sess == nil {
		return nil, fmt.Errorf("gigaam: загрузка %s: %s",
			filepath.Base(path), C.GoString(C.tc_err_str(&libAPI, st)))
	}

	backend := strings.ToLower(C.GoString(C.tc_backend(&libAPI, sess)))
	onGPU := strings.HasPrefix(backend, "cuda")
	log.Printf("gigaam: модель %s (%s) загружена на %s за %dms",
		modelName, filepath.Base(path), backend, time.Since(t0).Milliseconds())

	return &Recognizer{
		sess:    sess,
		name:    modelName,
		path:    path,
		useGPU:  onGPU,
		backend: backend,
	}, nil
}

// Name returns the modelinfo identifier.
func (r *Recognizer) Name() string { return r.name }

// ModelPath returns the loaded GGUF path.
func (r *Recognizer) ModelPath() string { return r.path }

// UseGPU reports whether this session is actively running on CUDA.
func (r *Recognizer) UseGPU() bool { return r.useGPU }

// Transcribe runs GigaAM inference over 16 kHz mono float32 PCM.
func (r *Recognizer) Transcribe(pcm []float32) (string, error) {
	if len(pcm) == 0 {
		return "", nil
	}
	if len(pcm) < minSamples {
		padded := make([]float32, minSamples)
		copy(padded, pcm)
		pcm = padded
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sess == nil {
		return "", fmt.Errorf("gigaam: сессия закрыта")
	}

	t0 := time.Now()
	var cText *C.char
	st := C.tc_run(&libAPI, r.sess, (*C.float)(unsafe.Pointer(&pcm[0])), C.int(len(pcm)), &cText)
	if st != C.TRANSCRIBE_OK {
		return "", fmt.Errorf("gigaam(%s): decode: %s",
			r.name, C.GoString(C.tc_err_str(&libAPI, st)))
	}
	raw := strings.TrimSpace(C.GoString(cText))
	audioSec := float64(len(pcm)) / sampleRateHz
	elapsed := time.Since(t0)
	log.Printf("gigaam(%s/%s): %.1fs аудио за %dms (rtf %.3f)",
		r.name, r.backend, audioSec, elapsed.Milliseconds(), elapsed.Seconds()/audioSec)

	formatted := transcriber.FilterText(raw)
	if raw != formatted {
		log.Printf("gigaam(%s): raw=%q formatted=%q", r.name, raw, formatted)
	}
	return formatted, nil
}

// Close releases the session and frees GPU/CPU buffers. Idempotent.
func (r *Recognizer) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sess == nil {
		return nil
	}
	C.tc_close(&libAPI, r.sess)
	r.sess = nil
	return nil
}
