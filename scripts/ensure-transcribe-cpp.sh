#!/usr/bin/env bash
set -euo pipefail
TRANSCRIBE_DIR="${TRANSCRIBE_DIR:-third_party/transcribe.cpp}"
if [[ ! -d "$TRANSCRIBE_DIR" ]]; then
    mkdir -p third_party
    git -C third_party clone --depth 1 https://github.com/handy-computer/transcribe.cpp.git
fi
