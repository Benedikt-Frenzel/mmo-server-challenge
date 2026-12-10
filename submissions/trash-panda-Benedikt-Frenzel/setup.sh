#!/usr/bin/env bash
# Optional per-entry tuning, applied as root after ops/tune-linux.sh. Best
# effort only: restricted containers refuse sysctls, and that must not fail
# the submission. Sysctl-only on purpose: M7's iptables/ethtool/tc fast path
# regressed the 13.5k hold (p99 27 -> 53 ms).
set -euo pipefail

if [ "$(id -u)" -ne 0 ]; then
  echo "setup.sh: not root, skipping sysctl tuning" >&2
  exit 0
fi

# 32 MiB socket buffers: the transport asks for 32 MiB per UDP socket
# (sockBuf in internal/transport/linux.go), and the kernel caps it at
# rmem_max/wmem_max.
for kv in \
  net.core.rmem_max=33554432 \
  net.core.wmem_max=33554432 \
  net.core.rmem_default=1048576 \
  net.core.wmem_default=1048576 \
  net.core.netdev_max_backlog=250000 \
  net.core.netdev_budget=600 \
  kernel.io_uring_disabled=0
do
  sysctl -w "$kv" >/dev/null 2>&1 || echo "setup.sh: could not set $kv" >&2
done
