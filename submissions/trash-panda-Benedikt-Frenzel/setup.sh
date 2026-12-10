#!/usr/bin/env bash
# Optional per-entry tuning, applied as root after ops/tune-linux.sh. Best
# effort only: restricted containers refuse sysctls, and that must not fail
# the submission.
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
  net.core.optmem_max=131072 \
  net.ipv4.udp_rmem_min=65536 \
  net.ipv4.udp_wmem_min=65536 \
  kernel.io_uring_disabled=0
do
  sysctl -w "$kv" >/dev/null 2>&1 || echo "setup.sh: could not set $kv" >&2
done

# The server only speaks UDP on PORT..PORT+15, so keep those flows out of
# conntrack entirely: no state table churn on the hot path.
BASE_PORT="${PORT:-7000}"
case "$BASE_PORT" in ''|*[!0-9]*) BASE_PORT=7000 ;; esac
BASE_PORT=$(( 10#$BASE_PORT ))
if [ "$BASE_PORT" -lt 1 ] || [ "$BASE_PORT" -gt 65520 ]; then
  BASE_PORT=7000
fi
END_PORT=$(( BASE_PORT + 15 ))
RANGE="$BASE_PORT:$END_PORT"

if command -v iptables >/dev/null 2>&1; then
  # -C only checks; -I 1 adds when absent, so repeated runs add no duplicates.
  iptables -t raw -C PREROUTING -p udp --dport "$RANGE" -j CT --notrack 2>/dev/null \
    || iptables -t raw -I PREROUTING 1 -p udp --dport "$RANGE" -j CT --notrack 2>/dev/null \
    || true
  iptables -t raw -C OUTPUT -p udp --sport "$RANGE" -j CT --notrack 2>/dev/null \
    || iptables -t raw -I OUTPUT 1 -p udp --sport "$RANGE" -j CT --notrack 2>/dev/null \
    || true
fi

# TX fast path on the primary NIC: a deep ring so transmit bursts never drop,
# moderate coalescing so the queue is drained promptly without per-packet IRQs,
# and one qdisc per TX queue so multi-queue ENA does not serialize through a
# single software queue.
NIC=$(ip route show default 2>/dev/null \
  | awk '{for(i=1;i<=NF;i++) if($i=="dev"){print $(i+1); exit}}' || true)
if [ -z "${NIC:-}" ]; then
  for d in /sys/class/net/*; do
    [ "$(basename "$d")" = lo ] && continue
    NIC=$(basename "$d")
    break
  done
fi

if [ -n "${NIC:-}" ] && [ -d "/sys/class/net/$NIC" ]; then
  if command -v ethtool >/dev/null 2>&1; then
    # First TX: byte count under "Pre-set maximums"; 1024 is a safe fallback.
    MAX_TX=$(ethtool -g "$NIC" 2>/dev/null \
      | awk '/Pre-set maximums/{f=1} f && $1=="TX:"{print $2; exit}' || true)
    case "$MAX_TX" in ''|*[!0-9]*) MAX_TX=1024 ;; esac
    [ "$MAX_TX" -gt 0 ] || MAX_TX=1024
    ethtool -G "$NIC" tx "$MAX_TX" >/dev/null 2>&1 || true
    ethtool -C "$NIC" tx-usecs 64 >/dev/null 2>&1 || true
  fi
  TXQ=$(ls -d "/sys/class/net/$NIC"/queues/tx-* 2>/dev/null | wc -l || true)
  if [ "$TXQ" -ge 2 ] && command -v tc >/dev/null 2>&1; then
    root_qdisc=$(tc qdisc show dev "$NIC" 2>/dev/null | head -n 1 || true)
    case "$root_qdisc" in
      *fq_codel*) tc qdisc replace dev "$NIC" root mq >/dev/null 2>&1 || true ;;
    esac
  fi
fi
