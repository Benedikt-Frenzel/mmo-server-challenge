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

# Only bypass conntrack when netfilter is already loaded; xt_CT would otherwise
# autoload nf_conntrack on a box that intentionally kept it off.
if [ -d "${NETFILTER_DIR:-/proc/sys/net/netfilter}" ] && command -v iptables >/dev/null 2>&1; then
  # -C only checks; -I 1 adds when absent, so repeated runs add no duplicates.
  iptables -t raw -C PREROUTING -p udp --dport "$RANGE" -j CT --notrack 2>/dev/null \
    || iptables -t raw -I PREROUTING 1 -p udp --dport "$RANGE" -j CT --notrack 2>/dev/null \
    || true
  iptables -t raw -C OUTPUT -p udp --sport "$RANGE" -j CT --notrack 2>/dev/null \
    || iptables -t raw -I OUTPUT 1 -p udp --sport "$RANGE" -j CT --notrack 2>/dev/null \
    || true
fi

# Primary NIC fast path: deep RX/TX rings so bursts never drop, and one qdisc
# per TX queue when a single root fq_codel would serialize multi-queue NICs.
SYS_NET="${SYS_NET_DIR:-/sys/class/net}"
NIC=$(ip route show default 2>/dev/null \
  | awk '{for(i=1;i<=NF;i++) if($i=="dev"){print $(i+1); exit}}' || true)
if [ -z "${NIC:-}" ]; then
  for d in "$SYS_NET"/*; do
    [ -e "$d" ] || continue
    [ "$(basename "$d")" = lo ] && continue
    NIC=$(basename "$d")
    break
  done
fi

if [ -n "${NIC:-}" ] && [ -d "$SYS_NET/$NIC" ]; then
  if command -v ethtool >/dev/null 2>&1; then
    RING_INFO=$(ethtool -g "$NIC" 2>/dev/null || true)
    MAX_RX=$(printf '%s\n' "$RING_INFO" \
      | awk '/Pre-set maximums/{f=1} /Current hardware/{f=0} f && $1=="RX:"{print $2; exit}' || true)
    MAX_TX=$(printf '%s\n' "$RING_INFO" \
      | awk '/Pre-set maximums/{f=1} /Current hardware/{f=0} f && $1=="TX:"{print $2; exit}' || true)
    case "$MAX_RX" in ''|*[!0-9]*) MAX_RX=1024 ;; esac
    case "$MAX_TX" in ''|*[!0-9]*) MAX_TX=1024 ;; esac
    [ "$MAX_RX" -gt 0 ] || MAX_RX=1024
    [ "$MAX_TX" -gt 0 ] || MAX_TX=1024
    ethtool -G "$NIC" rx "$MAX_RX" tx "$MAX_TX" >/dev/null 2>&1 \
      || { ethtool -G "$NIC" rx "$MAX_RX" >/dev/null 2>&1 || true; ethtool -G "$NIC" tx "$MAX_TX" >/dev/null 2>&1 || true; }
  fi
  TXQ=$(ls -d "$SYS_NET/$NIC"/queues/tx-* 2>/dev/null | wc -l || true)
  if [ "$TXQ" -ge 2 ] && command -v tc >/dev/null 2>&1; then
    root_qdisc=$(tc qdisc show dev "$NIC" 2>/dev/null | head -n 1 || true)
    case "$root_qdisc" in
      *fq_codel*) tc qdisc replace dev "$NIC" root mq >/dev/null 2>&1 || true ;;
    esac
  fi
fi
