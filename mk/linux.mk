.DEFAULT_GOAL := build
# Machine-specific overrides stay outside version control.
-include mk/linux.local.mk
CUDA_HOST_COMPILER ?= $(or $(wildcard /usr/bin/g++-8),$(shell command -v g++))
CUDA_ARCHS ?= 61-virtual;80-virtual
WHISPER_JOBS ?= $(shell nproc)
CUDA_NVCC := $(if $(CUDA_HOME),$(CUDA_HOME)/bin/nvcc,$(shell command -v nvcc))
CUDA_LIBDIR := $(if $(CUDA_HOME),$(CUDA_HOME)/lib64)
# A different toolkit, host compiler or architecture must not reuse a PTX-only archive.
CUDA_KEY := $(shell printf '%s\n' "$(CUDA_NVCC)" "$(CUDA_HOST_COMPILER)" "$(CUDA_ARCHS)" | sha256sum | cut -c1-12)
WHISPER_BUILD := $(WHISPER_DIR)/build-linux-$(CUDA_KEY)

TRANSCRIBE_DIR := third_party/transcribe.cpp
TRANSCRIBE_BUILD := $(TRANSCRIBE_DIR)/build-cuda
TRANSCRIBE_BUNDLE := $(TRANSCRIBE_BUILD)/libtranscribe_bundle.so

INCLUDE_PATH := $(abspath $(WHISPER_DIR)/include):$(abspath $(WHISPER_DIR)/ggml/include):$(abspath $(TRANSCRIBE_DIR)/include)
LIBRARY_PATH := $(abspath $(WHISPER_BUILD)/src):$(abspath $(WHISPER_BUILD)/ggml/src):$(abspath $(WHISPER_BUILD)/ggml/src/ggml-cpu):$(abspath $(WHISPER_BUILD)/ggml/src/ggml-cuda):$(if $(CUDA_LIBDIR),$(CUDA_LIBDIR):)/usr/lib/x86_64-linux-gnu
# -rpath-link lets the linker resolve TRANSITIVE shared deps (libX11 → libxcb,
# libportaudio → libjack) from the system lib dir. Needed when a non-system ld
# is first in PATH (e.g. a linuxbrew binutils), which otherwise doesn't search
# /usr/lib/x86_64-linux-gnu for indirect deps and fails with undefined
# xcb_*/jack_* references. Harmless with the system ld.
CUDA_LDFLAGS = $(CUDA_LINK_PATH) -Wl,-rpath-link=/usr/lib/x86_64-linux-gnu -Wl,--build-id=0x$(CUDA_BUILD_ID) -lggml-cuda -lcudart -lcublas -lcuda -lstdc++
ifneq ($(CUDA_LIBDIR),)
CUDA_LINK_PATH := -L$(CUDA_LIBDIR) -Wl,-rpath,$(CUDA_LIBDIR) -Wl,-rpath-link,$(CUDA_LIBDIR)
endif

# GGML_CUDA_LIB / CUDA_BUILD_ID close a trap that cost a whole debugging
# session. go build caches the external link step, and its cache key covers
# the ldflags STRING but not the CONTENTS of the static libraries those flags
# name. Rebuild libggml-cuda.a with different CUDA kernels and go happily
# hands back the previously linked binary — same size, same bytes, new mtime.
# The binary that shipped that way carried sm_75 cubins for an hour after the
# library on disk had been rebuilt as PTX, and every measurement taken against
# it was measuring the old kernels. `go clean -cache` did not dislodge it.
#
# So the archive's own digest goes into --build-id: a real, meaningful linker
# flag (it identifies the build) that also makes the ldflags string change
# whenever the kernels change, which is exactly what the cache key needs.
GGML_CUDA_LIB := $(WHISPER_BUILD)/ggml/src/ggml-cuda/libggml-cuda.a
CUDA_BUILD_ID = $(shell md5sum $(GGML_CUDA_LIB) 2>/dev/null | cut -c1-32)
INSTALL_DATA_DIR := $(HOME)/.local/share/murrly

# The portable PTX default is for older toolkits. For native Ada and Blackwell
# kernels use CUDA 12.8 or newer and CUDA_ARCHS=89-real;120-real (see README).
.PHONY: whisper-rebuild print-cuda-nvcc print-cuda-host
print-cuda-nvcc:
	@printf '%s\n' "$(CUDA_NVCC)"
print-cuda-host:
	@printf '%s\n' "$(CUDA_HOST_COMPILER)"

whisper-rebuild:
	$(MAKE) -B whisper

$(WHISPER_BUILD)/src/libwhisper.a: mk/linux.mk $(wildcard mk/linux.local.mk) $(if $(CUDA_HOME),$(CUDA_NVCC))
	@scripts/ensure-whisper-cpp.sh
	cmake -S "$(WHISPER_DIR)" -B "$(WHISPER_BUILD)" \
		-DCMAKE_BUILD_TYPE=Release \
		-DBUILD_SHARED_LIBS=OFF \
		-DGGML_CUDA=ON \
		-DGGML_CUDA_FORCE_MMQ=ON \
		-DCMAKE_CUDA_ARCHITECTURES="$(CUDA_ARCHS)" \
		-DCMAKE_CUDA_COMPILER="$(CUDA_NVCC)" \
		$(if $(CUDA_HOME),-DCUDAToolkit_ROOT="$(CUDA_HOME)") \
		-DCMAKE_CUDA_HOST_COMPILER="$(CUDA_HOST_COMPILER)"
	cmake --build "$(WHISPER_BUILD)" --target whisper -j$(WHISPER_JOBS)

$(TRANSCRIBE_BUNDLE): mk/linux.mk $(wildcard mk/linux.local.mk) $(if $(CUDA_HOME),$(CUDA_NVCC))
	@chmod +x scripts/ensure-transcribe-cpp.sh && scripts/ensure-transcribe-cpp.sh
	cmake -S "$(TRANSCRIBE_DIR)" -B "$(TRANSCRIBE_BUILD)" \
		-DCMAKE_BUILD_TYPE=Release \
		-DTRANSCRIBE_BUILD_SHARED=OFF \
		-DCMAKE_POSITION_INDEPENDENT_CODE=ON \
		-DTRANSCRIBE_CUDA=ON \
		-DTRANSCRIBE_BUILD_TESTS=OFF \
		-DTRANSCRIBE_BUILD_EXAMPLES=OFF \
		-DTRANSCRIBE_BUILD_TOOLS=OFF \
		-DCMAKE_CUDA_ARCHITECTURES="$(CUDA_ARCHS)" \
		-DCMAKE_CUDA_COMPILER="$(CUDA_NVCC)" \
		$(if $(CUDA_HOME),-DCUDAToolkit_ROOT="$(CUDA_HOME)") \
		-DCMAKE_CUDA_HOST_COMPILER="$(CUDA_HOST_COMPILER)"
	cmake --build "$(TRANSCRIBE_BUILD)" -j$(WHISPER_JOBS)
	printf '{\n  global:\n    transcribe_*;\n  local:\n    *;\n};\n' > "$(TRANSCRIBE_BUILD)/transcribe.map"
	"$(CUDA_HOST_COMPILER)" -shared -fPIC \
		-Wl,-soname,libtranscribe_bundle.so \
		-Wl,-Bsymbolic \
		-Wl,--version-script="$(TRANSCRIBE_BUILD)/transcribe.map" \
		-Wl,--whole-archive "$(TRANSCRIBE_BUILD)/src/libtranscribe.a" -Wl,--no-whole-archive \
		"$(TRANSCRIBE_BUILD)/ggml/src/libggml.a" \
		"$(TRANSCRIBE_BUILD)/ggml/src/libggml-cpu.a" \
		"$(TRANSCRIBE_BUILD)/ggml/src/ggml-cuda/libggml-cuda.a" \
		"$(TRANSCRIBE_BUILD)/ggml/src/libggml-base.a" \
		$(CUDA_LINK_PATH) -lcudart -lcublas -lcublasLt -lcuda -lpthread -ldl -lm \
		-o "$(TRANSCRIBE_BUNDLE)"

transcribe: $(TRANSCRIBE_BUNDLE)

build: whisper transcribe
	mkdir -p bin
	C_INCLUDE_PATH="$(INCLUDE_PATH)" \
	LIBRARY_PATH="$(LIBRARY_PATH)" \
	go build -ldflags "-extldflags '$(CUDA_LDFLAGS)'" -o $(BIN) ./cmd/murrly
	# The multi-inference picker is a standalone Fyne GUI (separate binary
	# because systray and a Fyne window can't share the main OS thread).
	# Pure Go + OpenGL — no whisper/CUDA linkage, so no special env needed.
	go build -o bin/picker ./cmd/picker

# test runs the full Go test suite with the same linker paths as build,
# so the cgo-using packages (transcriber, anything else hitting
# libwhisper / libggml) can resolve their externals. Without these env
# vars `go test ./...` from a bare shell fails on internal/transcriber
# even though the code is fine — the linker just can't find the
# vendored whisper.cpp static libs.
test: whisper
	C_INCLUDE_PATH="$(INCLUDE_PATH)" \
	LIBRARY_PATH="$(LIBRARY_PATH)" \
	go test -ldflags "-extldflags '$(CUDA_LDFLAGS)'" ./...

# Same environment, one package: `make test-pkg PKG=./internal/parakeet`.
# The full suite loads speech models from disk, so narrowing it is the
# difference between a few seconds and a few minutes.
PKG ?= ./...
ARGS ?=
test-pkg: whisper
	C_INCLUDE_PATH="$(INCLUDE_PATH)" \
	LIBRARY_PATH="$(LIBRARY_PATH)" \
	go test -ldflags "-extldflags '$(CUDA_LDFLAGS)'" $(ARGS) $(PKG)

install: build
	INSTALL_DATA_DIR="$(INSTALL_DATA_DIR)" scripts/install-linux.sh

start:
	scripts/start-linux.sh

# stop / restart — single-command wrappers around the kill+install+start
# cycle so a tooling-agnostic caller (CI, editor task runner, an
# automation permissions allow-list) can redeploy Murrly without composing
# the steps by hand. restart is the common "I changed code, deploy
# it" target: kill the running binary, rebuild via install's deps,
# launch the fresh one.
stop:
	@-pkill -x murrly 2>/dev/null || true

restart:
	@-pkill -x murrly 2>/dev/null || true
	@$(MAKE) install
	@scripts/start-linux.sh

autostart: build
	INSTALL_DATA_DIR="$(INSTALL_DATA_DIR)" AUTOSTART=1 scripts/install-linux.sh

uninstall-autostart:
	rm -f $$HOME/.config/autostart/murrly.desktop
