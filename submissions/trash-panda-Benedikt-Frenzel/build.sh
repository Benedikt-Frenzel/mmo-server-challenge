#!/usr/bin/env bash
# Submission contract: runs as a normal user from inside this folder, with a
# 10-minute limit. Builds the server binary next to this script.
set -euo pipefail
cd "$(dirname "$0")"

# Static binary: no libc, so the scoring box needs nothing beyond the kernel.
export CGO_ENABLED=0
# Use the Go install.sh put on PATH; never let go fetch another toolchain.
export GOTOOLCHAIN=local

# amd64 hosts get v3 (AVX2/BMI2); arm64 and any explicit cross GOARCH stay clean.
TARGET_ARCH=$(go env GOARCH)
if [ "$TARGET_ARCH" = amd64 ] && [ "$(uname -m)" = x86_64 ]; then
	export GOAMD64=v3
else
	unset GOAMD64
fi

go build -pgo=auto -ldflags="-s -w" -o trash-panda ./cmd/trash-panda
