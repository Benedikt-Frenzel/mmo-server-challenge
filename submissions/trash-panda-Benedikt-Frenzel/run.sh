#!/usr/bin/env bash
# Submission contract: runs as a normal user, in the foreground, so the
# harness's SIGINT/SIGTERM reaches the Go process directly through exec.
# PORT and HOTSPOT_SEED come from the environment (defaults 7000 and 42);
# the server binds PORT..PORT+15.
set -euo pipefail
cd "$(dirname "$0")"

# GC defaults for the 16 GiB scoring box; export GOGC/GOMEMLIMIT to override.
export GOGC="${GOGC:-400}"
export GOMEMLIMIT="${GOMEMLIMIT:-12GiB}"

exec ./trash-panda \
  --port "${PORT:-7000}" \
  --seed "${HOTSPOT_SEED:-42}" \
  --terrain terrain.txt
