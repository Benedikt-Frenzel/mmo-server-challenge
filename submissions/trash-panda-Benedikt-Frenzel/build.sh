#!/usr/bin/env bash
# Submission contract: runs as a normal user from inside this folder, with a
# 10-minute limit. Builds the server binary next to this script.
set -euo pipefail
cd "$(dirname "$0")"

# Static binary: no libc, so the scoring box needs nothing beyond the kernel.
export CGO_ENABLED=0
# Use the Go install.sh put on PATH; never let go fetch another toolchain.
export GOTOOLCHAIN=local

go build -ldflags="-s -w" -o trash-panda ./cmd/trash-panda
