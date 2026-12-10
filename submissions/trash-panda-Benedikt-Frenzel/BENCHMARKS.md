# Load, Profile & Tuning Report (M3, Issue #9)

Everything here was measured on this machine: an Intel Core Ultra 9 185H
(16 cores / 22 threads), 30 GB RAM, Go 1.27.4, with `tide-bot` built from
`crates/bot` (kept at `./target/release/tide-bot`, not committed).
The box is a shared desktop laptop running Orca, Firefox and other apps, so
absolute jitter numbers move a lot between runs; the profiles and the Go
benchmarks are the stable evidence, the load runs show the trend.

## Reproduce

```sh
cd submissions/trash-panda-Benedikt-Frenzel
go vet ./... && go test -race -count=1 ./...
go test -bench=BenchmarkEngineTick -benchmem ./internal/engine/...
go test -bench=. -benchmem ./internal/transport/...
go build -o /tmp/trash-panda ./cmd/trash-panda

# in one terminal (add --pprof 127.0.0.1:6060 for CPU/heap profiles)
/tmp/trash-panda --port 7000 --seed 42 --terrain terrain.txt
# in another
./../../target/release/tide-bot --port 7000 --seed 42 --transport udp \
  --terrain terrain.txt --mode check
./../../target/release/tide-bot ... --mode ramp --start 2000 --step 2000 --step-secs 30 --window 20 --max 16000
./../../target/release/tide-bot ... --mode hold --count 12000 --secs 60
```

## Baseline (before this issue)

- `go vet ./...`, `go test -race -count=1 ./...`: all packages pass.
- `BenchmarkEngineTick` (1,024 players): **874,048 / 926,456 / 1,030,883 ns/op**,
  `0 B/op, 0 allocs/op`.
- `BenchmarkInboundSteady`: 418–436 ns/op; `BenchmarkSendTickBatchSteady`:
  159–171 ns/op; both `0 B/op, 0 allocs/op`.
- `tide-bot --mode check`: **CONFORMANT**.
- `tide-bot --mode ramp` (2,000 step, 30 s steps): 2k–10k PASS, **12,000 FAIL**
  (`tick p95 61 ms`, p50 56 ms), 10,500 FAIL. Peak passing step: **10,000**,
  31,099 bytes/player/s.
- CPU profile at 12,000 players: 60% of samples in `Syscall6`, ~50% cumulative
  in `flushBatch`/`sendmmsg`, 65% cumulative in `fanPlayer` (which includes the
  send call). The server only used ~1.4 cores, so the wall was syscall/serial
  work, not raw CPU saturation.
- Heap profile at 12,000 players: 88 MB in use, dominated by the preallocated
  engine (per-worker stamp arrays, SoA) and the transport send batches;
  steady-state ticks still allocate 0.

## What changed

Audit carry-overs from the M1 audit:

- **#12 Snapshot seam:** `Transport.SendTickBatch` now takes one reliable
  `[]byte` run instead of `[][]byte`; the transport splits it into messages.
  The engine's per-slot unreliable snapshot buffer and the `[1][]byte` argument
  wrapper are gone: each fan-out worker owns one reusable `unrel` scratch.
  This removes `unrel`+`relArg` slice headers (~3 MiB at 65,536 slots).
- **#10 Loss/alloc bounds:** out-of-order reliable bodies are kept in a fixed
  `ooo []oooMsg` + `oooArena` on the session (bounded by `maxOOO` entries and
  `maxOOO*REL_MAX` bytes) instead of a fresh Go map and a fresh copy per gap.
  `relScratch` is sized once for `DGRAM_MAX/REL_HDR` messages, the most one
  admitted datagram can carry, so `DecodeData` never grows it.
- **#9 Send diagnostics:** every `(worker, port)` send batch counts datagrams
  the kernel refused and `sendmmsg` errors in atomic counters, exposed by
  `LinuxUDPAdapter.SendStats()` and logged at shutdown when non-zero. No allocs.
- **#13 Incremental hotspot:** `terrain.HotspotPath` keeps the running f64
  position and splitmix64 state; the engine advances one period per jump
  instead of replaying periods `0..N-1`. `Map.HotspotAt` delegates to it, so
  parity with the reference is by construction.
- **Fan-out leave pass:** when the AOI scan sees every previously visible
  player again (the normal dense-crowd case), the second walk over last
  tick's set is skipped.
- **Send/receive batching:** `sendBatchCap` 32 → 64 and `recvBatch` 32 → 64.
  A loopback `sendmmsg` microbenchmark measured ~515k datagrams/s at 32
  entries vs ~568k at 64; bigger batches amortize the syscall entry.

## Tuned results

- `go vet ./...`, `go test -race -count=1 ./...`: all packages pass.
- `BenchmarkEngineTick`: **778–847 µs/op** (median ~817 µs), `0 B/op,
  0 allocs/op`; transport benchmarks unchanged at `0 B/op, 0 allocs/op`.
- `tide-bot --mode check`: **CONFORMANT**, every core check PASS
  (jitter p95 2 ms / p99 3 ms, visibility 100%, 0 violations).
- `tide-bot --mode ramp` (same parameters as baseline): 2k–12k PASS,
  **12,000 PASS with p95 11 ms** (baseline failed at 12k with p95 61 ms),
  14,000 FAIL in that run (the shared box stalled: p50 532 ms). Peak passing
  step: **12,000**, 37,439 bytes/player/s.
- `tide-bot --mode hold --count 14000 --secs 45` (fast warmup, server tick
  timing instrumented): **PASS**, p50 jitter 10 ms, p95 19 ms, p99 24 ms,
  bytes/player/s 17,776; the server's own `StepTick` durations were 2 ms at
  2k players rising to ~30 ms at 14k.
- `tide-bot --mode hold --count 12000 --secs 60` with the official-style slow
  ramp warmup: **FAIL** (tick p95 1,268 ms, 4.2% missed, 70.8 KB/player/s).
  This is the real density wall: after 12 minutes the crowd is fully packed
  around the hotspot and each player's view is much larger.

## pprof findings

- CPU (12k and 14k players): syscall time is ~60% of samples, almost all
  `sendmmsg` from `flushBatch`. `fanPlayer` is ~65% cumulative including the
  send, with the AOI scan/record copy itself ~25%. Receive decoding is ~15%.
  The bottleneck is outbound datagram volume, not the simulation math.
- Heap: steady state allocates 0; the only heap growth is per-session arenas
  and per-slot reliable/snapshot buffers growing once to their working size.
- Escape analysis (`go build -gcflags=-m`): no escapes in the hot paths
  (`fanPlayer`, `SendTickBatch`, `pack`, `bufferOOO`, `takeOOO`,
  `NewHotspotPath`); `HotspotAt` stays stack-allocated (its zero-alloc test
  still passes).
- GC: with `GODEBUG=gctrace=1` a full run did 11 collections, all at startup
  except two (~0.4 ms and ~5.5 ms pauses) with an 80–111 MB heap. GC is not a
  factor at this scale.

## UDP_SEGMENT (GSO) evaluation

A loopback microbenchmark sending 1,400-byte datagrams with `sendmmsg`:

| shape | datagrams/s |
|---|---|
| no GSO, 32 × 1,400 B | 515k |
| GSO, 4 segments/message | 964k |
| GSO, 8 segments/message | 1.52M |

GSO roughly doubles to triples datagram throughput per sender thread on the dense hotspot crowd (2.5+ datagrams/client-tick), at the cost of zero-padding non-final segments to MSS and one cmsg per message. Adopted in M4 (`#12`) with automatic multi-socket fallback when a kernel/NIC rejects `UDP_SEGMENT`.

## Recommended settings

- `GOGC`: keep the default 100. GC ran twice in steady state with ≤6 ms
  pauses. `GOMEMLIMIT=12GiB` is a safe belt-and-braces bound on a 16 GiB box.
- Socket buffers: the server asks for 32 MiB; this box caps at 7 MiB
  (`wmem_max`), the official one at 16 MiB. Keep `ops/tune-linux.sh`'s
  `net.core.rmem_max/wmem_max = 16777216`, `net.ipv4.udp_mem`, and RPS/RFS.
- Nothing in the profile justifies CPU pinning or a custom allocator yet; the
  send syscall is the limit.

## Crowd density (Audit #5)

- Outbound traffic per player grows with packing: ~4 KB/s in a loose 8k hold,
  37–39 KB/s at 12k in a ramp, 70.8 KB/s at 12k after a full slow ramp
  (budget is 100 KB/s). A player's view grows roughly with local density, and
  13-byte STATE records for every visible player are the cost.
- The server tick grows with the same density: 2 ms at 2k, ~30 ms at 14k in a
  45 s hold, ~871 ms p50 at 12k packed. Headroom exists for the official
  15k target only if the send path gets cheaper (GSO) or the box is quiet.
- Hotspot chasing: chasers inside the 200-unit radius varied 0–48%, and
  within 1.5 radii 54–100% in `check`; the official-style hold measured
  4,397/4,711 (93%) within 1.5 radii. Map rule 6 (≥50%) passes, but the
  early-period 54% is a thin margin: wider avenues from the outer districts
  would make it safer.

## AWS `c6in.2xlarge` Official 2-Box Results (`us-east-1` Cluster Placement Group)

Measured with a dedicated `c6in.2xlarge` server (8 vCPU, 16 GiB RAM, 12.5 Gbps NIC, Ubuntu 24.04.5 LTS, `ops/tune-linux.sh` + `setup.sh`, `GOGC=400 GOMEMLIMIT=12GiB`) and a `c6in.4xlarge` load generator (16 vCPU, 32 GiB RAM, 25 Gbps NIC) in the same Cluster Placement Group over private VPC UDP (`7000–7015`).

| Build | Mode | Players | Verdict | Tick jitter (p50 / p95 / p99) | Visibility | Bandwidth (tie-break) |
|---|---|---:|---|---|---|---|
| Pre-M4 (`a2f0f50`) | Ramp (`8k +2k/60s`) | 10,000 | **PASS** | 7 / 13 / 16 ms | 100.000% (3.39M) | 30.9 KB/player/s |
| Pre-M4 (`a2f0f50`) | 5-min Hold (`300s`) | 10,000 | FAIL | 8 / 304 / 310 ms | 100.000% (57.3M) | 37.6 KB/player/s |
| **M4 (`07a36ab`)** | Ramp (`10k +2k/60s`) | **12,500** | **PASS** | **5 / 14 / 24 ms** | **100.000%** (9.48M) | 40.9 KB/player/s |
| **M4 (`07a36ab`)** | 5-min Hold (`300s`) | 13,000 | FAIL (p99 only) | 7 / **30** / 249 ms | 100.000% (78.5M) | 45.2 KB/player/s |
| **M4 (`07a36ab`)** | **5-min Hold (`300s`)** | **12,000** | **PASS** | **6 / 19 / 26 ms** | **100.000%** (73.1M) | **42.1 KB/player/s** |
| **M5 (`f3d43b9`)** | **Ramp (`12k +2k/60s`)** | **14,000** | **PASS** | **10 / 17 / 20 ms** | **100.000%** (7.30M) | **47.5 KB/player/s** |
| M5 (`f3d43b9`, `w=4` pinned) | 5-min Hold (`300s`) | 13,000 | FAIL (peak 60.2 ms) | 11 / 2001 / 2001 ms | 100.000% (68.4M) | 51.6 KB/player/s |
| M5 (`f3d43b9`, `w=8` half-pin) | 5-min Hold (`300s`) | 13,000 | FAIL (p99 only) | 8 / 27 / 273 ms | 100.000% (69.7M) | 52.5 KB/player/s |
| M5 (`f3d43b9`, `w=8` unpinned) | 5-min Hold (`300s`) | 13,000 | FAIL (p99 only) | 7 / **25** / **232 ms** | 100.000% (68.5M) | 51.6 KB/player/s |
| **M5 (`w=8` unpinned)** | **5-min Hold (`300s`)** | **12,500** | **PASS** | **7 / 20 / 27 ms** | **100.000%** (64.8M) | **49.1 KB/player/s** |
| **M6 (`382951c`, `io_uring=8/8`)** | **Ramp (`12k +2k/60s`)** | **14,000** | **PASS** | **8 / 15 / 18 ms** | **100.000%** (7.14M) | **47.8 KB/player/s** |
| **M6 (`382951c`, `io_uring=8/8`)** | **5-min Hold (`300s`)** | **13,000** | **PASS** | **6 / 17 / 24 ms** | **100.000%** (65.29M) | **48.6 KB/player/s** |
| M6 (`382951c`, `io_uring=8/8`) | 5-min Hold (`300s`) | 13,500 | FAIL (p99 only) | 6 / **22** / **105 ms** | 100.000% (70.69M) | 52.6 KB/player/s |
| **M7 (`826f4e2`, `fixed=8/8 send=direct`)** | **Ramp (`12k +2k/60s`)** | **16,000** | **PASS** | **6 / 19 / 25 ms** | **100.000%** (10.75M) | **51.6 KB/player/s** |
| **M7 (`826f4e2`, sysctl-only control)** | **5-min Hold (`300s`)** | **13,500** | **PASS** | **6 / 19 / 27 ms** | **100.000%** (69.08M) | **51.4 KB/player/s** |
| **M7 (`826f4e2`, `fixed=8/8 send=direct`)** | **5-min Hold (`300s`)** | **13,500** | **PASS** | **6 / 22 / 53 ms** | **100.000%** (72.09M) | **53.7 KB/player/s** |
| M7 (`826f4e2`, `fixed=8/8 send=direct`) | 5-min Hold (`300s`) | 14,000 | FAIL (p99 only) | 6 / **26** / **404 ms** | 100.000% (73.27M) | 54.4 KB/player/s |
| **M8 (`c255090`, `coop+nosq`, `single_issuer=8/8`)** | **Ramp (`12k +2k/60s`)** | **16,000** | **PASS** | **5 / 24 / 30 ms** | **100.000%** (10.49M) | **56.4 KB/player/s** |
| **M8 (`c255090`, `coop+nosq`, `single_issuer=8/8`)** | **5-min Hold (`300s`)** | **14,000** | **PASS** | **6 / 24 / 74 ms** | **100.000%** (73.70M) | **54.7 KB/player/s** |
| M8 (`c255090`, `coop+nosq`, `single_issuer=8/8`) | 5-min Hold (`300s`) | 14,500 | FAIL (p99 only) | 6 / **27** / **293 ms** | 100.000% (76.82M) | 56.8 KB/player/s |

### M8 Improvements Verified on `c6in.2xlarge` (`826f4e2` → `c255090`)

1. **Sysctl-only `setup.sh` (`#26`, `44a2a4a`):** Dropped the M6 `iptables`/`ethtool`/`tc` mutations after M7's sysctl-only control beat full `setup.sh` on the 13.5k hold (`p99 27 vs 53 ms`), keeping only 32 MiB socket buffers, `netdev_max_backlog`, `netdev_budget`, and `kernel.io_uring_disabled=0`.
2. **Lock-free session table + pre-sized `AppendStateGrid` (`#27`, `bc91ce5`, `9b4f647`):** Replaced the mutex-guarded session map lookup on the hot TX path with a lock-free atomic session table (handling generation wrap safely for live overflow IDs) and pre-sized `AppendStateGrid` writes.
3. **`io_uring` 1024/512 batching, lazy `msghdr`, and low-overhead flags (`#28`, `75c5369`, `0ccf1b4`, `c255090`):** Raised `txRingEntries` to `1024` and `sendBatchCap` to `512` with cross-port flushing and lazy `Msghdr` initialization; enabled `IORING_SETUP_COOP_TASKRUN | IORING_SETUP_NO_SQARRAY` at startup and `IORING_SETUP_SINGLE_ISSUER` (+ `DEFER_TASKRUN` attempt) via `BindWorkerThread` owned by `fanLoop`, plus refreshed M8 `default.pgo`. Verified on Linux `7.0.0-1021-aws` (`GOAMD64=v3`, `-pgo=.../default.pgo`):
   - Startup: `listening on udp 7000..7015 workers=8 io_uring=8/8 fixed=8/8 send=direct flags=coop+nosq`
   - Post-bind: `io_uring bound: single_issuer=8/8 fixed=8/8`
4. **Grid-order fan-out + split AOI interior scan + conditional `LockOSThread` (`#29`, `e2e8d01`, `c116cea`):** Ordered per-worker fan-out traversal by spatial grid cell for cache locality, split the AOI interior-cell scan from boundary distance checks, and pinned fan-out OS threads only when the transport implements `BindWorkerThread`.
5. **AWS `c6in.2xlarge` results (`c255090`):** On the 5-min hold, **`14,000` PASSED** (up from M7's `13,500`; M7 failed `14,000` at `p99 404 ms` / peak `52.98 ms`): peak 5s server avg dropped **−2.45 ms** to **`50.53 ms`** and client `p99` dropped **5.5×** (`404 → 74 ms`, `p50 6 / p95 24 / p99 74 ms`, input `p95 70 / p99 86 ms`), `84,055,313` ticks, `52` missed ticks (`0.00006%`), `0` drops, `0` protocol violations, `0` UDP gaps (`68` partials), `73,704,176` visibility checks (`99.9997%` / `100.000%` reported: `14,794,732` near with `0` fail, `58,909,444` far with `247` fail), `139,253,924` position checks (`0` fail), `609,935` `USE` rolls (odds PASS), `734/734` locked-layer probes (`REJECT 17`), `244.33 GB` / `238.16M` datagrams (**6.52 Gbps / 794k dgrams/s**, tie-break **`54.7 KB/player/s`**), `0` server TX drops/errs/waits. Pushing to **`14,500`** sustained **`263.20 GB`** / `253.15M` datagrams (**7.02 Gbps / 844k dgrams/s**, tie-break `56.8 KB/player/s`, peak 5s avg **`52.43 ms`** — still below M7's 14k peak), failing only `p99` (`p50 6 / p95 27 / p99 293 ms`, `88` missed ticks = `0.0001%`, `0` drops, `0` protocol violations, `76,817,234` visibility checks at `99.9998%` / `100.000%` reported, `149,991,480` position checks with `0` fail, `615,849` `USE` rolls PASS, `481/481` locked-layer probes, `0` server TX drops/errs/waits). Official Ramp (`12k +2k/60s --window 40 --half 500 --max 20000`) repeated **`16,000` PASS** (`p50 5 / p95 24 / p99 30 ms`, `10,494,936` visibility checks at `100.000%`, `0` drops, `0` protocol violations, peak 5s server avg `47.05 ms`, `56.4 KB/player/s` tie-break, `0` server TX drops/errs/waits; `18,000` and `16,500` failed on tick jitter/missed ticks).

### M7 Improvements Verified on `c6in.2xlarge` (`382951c` → `826f4e2`)

1. **Fixed-file `io_uring` `IORING_OP_SEND` + sticky `UDP_SEGMENT=1400` + intact GSO trains (`#22`, `0fce0f3`, `df47fb8`):** Registered all 16 UDP sockets per worker ring via `IORING_REGISTER_FILES` + `IOSQE_FIXED_FILE` and enabled sticky socket-level `UDP_SEGMENT=1400` (`io_uring=8/8 fixed=8/8 send=direct` verified on Linux `7.0.0-1021-aws`), switching hot-path TX from `IORING_OP_SENDMSG` (per-message `msghdr`/cmsg setup) to direct `IORING_OP_SEND` with intact GSO trains and full batch flush before any stalled train.
2. **Blocking `recvmmsg(MSG_WAITFORONE)` RX + dense `core.tick` sweep (`#24`, `0088885`):** Replaced the `ppoll` + non-blocking RX loop with blocking `recvmmsg(MSG_WAITFORONE)` and mirrored per-shard sessions into a dense slice (`sh.list`) with lazy epoch tracking, eliminating per-tick map iteration and idle RX wakeups.
3. **Fused `SendTickState` gather (`#25`, `cf3d5e7`):** Gathered 13-byte `STATE` records straight into the transport `DATA` scratch buffer instead of building an intermediate engine frame buffer first.
4. **Worker pre-partitioning, off-cycle stamp skip, 4-tick heatmap cohorts, and refreshed PGO (`#23`, `2a88d27`, `826f4e2`):** Pre-partitioned active slots by owning socket once per tick, skipped redundant grid stamp writes on near-only ticks, split the 100-tick 263 B heatmap broadcast across 4 cohorts (`slot & 3`), and refreshed `default.pgo`.
5. **AWS `c6in.2xlarge` results & sysctl-only control (`826f4e2`):** Official Ramp jumped from **14,000 → 16,000 PASS** (`p50 6 / p95 19 / p99 25 ms`, `10.75M` visibility checks at `100.000%`, `0` missed ticks, peak 5s server avg `46.76 ms` during the 16k step, `51.6 KB/player/s`; `14,000` step dropped to `8 / 14 / 17 ms`). On the 5-min hold, **`13,500` PASSED cleanly even in the sysctl-only control** (no `setup.sh`, no `iptables`/`ethtool`/`tc`): peak 5s avg **`48.05 ms`**, `p50 6 / p95 19 / p99 27 ms`, `81,035,062` ticks, `0` missed ticks, `0` drops, `0` protocol violations, `0` UDP gaps/partials, `69,081,005` visibility checks (`100.000%`), `125,534,070` position checks (`0` fail), `586,034` `USE` rolls (odds PASS), `467/467` locked-layer probes (`REJECT 17`), `220.89 GB` / `219.71M` datagrams (**5.89 Gbps / 732k dgrams/s**), `0` server TX drops/errs/waits. Re-running `13,500` with full `setup.sh` also **PASSED** (`p50 6 / p95 22 / p99 53 ms`, peak 5s avg **`49.69 ms`**, `72,091,166` visibility checks at `100.000%`, `230.71 GB` / `225.75M` datagrams, **6.15 Gbps / 753k dgrams/s**, `0` drops/errs/waits — carrying +4.4% more traffic from a denser chaser roll than M6's failed `13,500` at `226.32 GB / 50.60 ms / p99 105 ms`). At `14,000` with `setup.sh`, peak 5s avg hit `52.98 ms` (`242.92 GB` / `236.87M` datagrams, **6.48 Gbps / 790k dgrams/s**), failing only `p99` (`p50 6 / p95 26 / p99 404 ms`, `0` missed ticks, `0` drops, `100.000%` visibility over `73.27M` checks).

### M6 Improvements Verified on `c6in.2xlarge` (`933eb15` → `382951c`)

1. **Pure-Go `io_uring` multi-socket UDP TX + `sendBatchCap` 64 → 256 (`#19`):** One 512-entry `IORING_OP_SENDMSG` ring per fan-out worker (`io_uring=8/8` verified on Linux `7.0.0-1021-aws`) flushes all 16 UDP sockets per `FlushWorker` in a single `io_uring_enter` (chunked at ring capacity) directly from zero-copy worker scratch + `UDP_SEGMENT` GSO trains, keeping retry/rewind, GSO `sendPlain` fallback, `EAGAIN` `POLLOUT` handling, and silent `sendmmsg` fallback.
2. **Kernel & NIC TX fast-path in `setup.sh` (`#18`):** Applied idempotent raw-table `iptables -t raw ... CT --notrack` on UDP `7000:7015` (only when netfilter is loaded), `kernel.io_uring_disabled=0`, 32 MiB socket buffer caps, `ens5` hardware max rings (`RX 8192 / TX 1024`), and `mq` root qdisc across all 8 TX queues.
3. **Tightened AOI hysteresis `aoiKeep` 155.0 → 151.0 (`#20`):** Aged out parked `151..155` far-ring pairs on the next 4-tick cycle, cutting 13,000-player 5-min hold tie-break bandwidth by **5.7%** (`51.6 → 48.6 KB/player/s`, `213.97 → 201.78 GB` / `212.61M → 204.41M` datagrams) with 100.000% visibility.
4. **Dropped `#21` (terrain canals) after 84-seed review:** Cross-seed evaluation showed zero worst-period density reduction, `line_clear` bridge clumping, and Rule-6 hotspot-chase failures (`chase_near < 50%`) on seeds `44` and `79`.
5. **13,000 & 13,500-player 5-min hold counters (`382951c`):** At `13,000`, peak 5s avg server tick dropped from `51.81 ms` (M5) to **`46.38 ms`** and client `p99` dropped nearly 10× (`232 → 24 ms`): `78,023,704` ticks, `0` missed ticks, `0` drops, `0` protocol violations, `0` UDP gaps/partials, `65,290,883` visibility checks (`100.000%`), `114,259,736` position checks (`0` wrong), `558,712` `USE` rolls (odds PASS), `671/671` locked-layer probes (`REJECT 17`), `201.78 GB` / `204.41M` datagrams (**5.38 Gbps / 681k dgrams/s**), `0` server TX drops/errs/waits. At `13,500`, peak 5s avg hit `50.60 ms` (`226.32 GB` / `223.41M` datagrams, **6.04 Gbps / 745k dgrams/s**), missing the 100 ms `p99` gate by 5 ms (`p50 6 / p95 22 / p99 105 ms`, 100.000% visibility over `70.69M` checks). In the official ramp, `14,000` improved to `p50 8 / p95 15 / p99 18 ms` and the `16,000` step held `p50 7 / p95 73 / p99 115 ms` with `0%` missed ticks (vs M5's `p50 1016 / p99 1980 ms`, 2.22% missed).

### M5 Improvements & Empirical A/B on `c6in.2xlarge` (`07a36ab` → M5)

1. **Zero-copy `sendmmsg` / GSO scratch (`#15`):** Each fan-out worker's 8 MiB pack scratch stays live across the tick (`sendmmsg` iovecs and GSO trains point straight at it) and resets only in `FlushWorker` (or on mid-tick cap flush), removing the per-byte copy into `txBatch.data`.
2. **Grid-order `STATE` prebuild + interior-cell skip (`#14`):** Prebuilt each player's 13-byte `STATE` record once per tick in spatial grid order, skipped per-player distance checks for cells fully inside the 50/150 AOI circle, and emitted 105-record datagram-sized `STATE` frames (keeping reliable-segment filling intact so GSO never zero-pads near-empty reliable segments).
3. **`GOAMD64=v3` (amd64 only) + `-pgo=auto` (`#17`):** Enabled `GOAMD64=v3` on `x86_64` (unset on `arm64`) with a committed 19 KB `cmd/trash-panda/default.pgo` captured from a 13k hold; `TestStepParity` stays bit-exact via explicit `float32(...)` rounding in `terrain.Step`.
4. **Why `#16` (`NumCPU/2` + sibling pinning) was reverted after AWS A/B:** On `c6in.2xlarge` (4 physical cores / 8 vCPUs), the 13k hotspot peak is kernel `sendmmsg`-bound, not L2-cache-bound. Restricting fan-out to 4 pinned primary siblings left the 4 SMT siblings underutilized during `sendmmsg` and regressed the 13k hold peak from 50.35 ms (M4) to **60.20 ms** (`p95 2001 / p99 2001 ms`, 0.98% missed ticks). Restoring `runtime.NumCPU()` (8 unpinned workers) improved 13k over M4 (`p95 25 / p99 232 ms`, 0% missed ticks) and passed the **12,500-player 5-min hold** (`p50 7 / p95 20 / p99 27 ms`, `64.77M` visibility checks at 100.000%, `0` drops, `0` violations, ~5.2 Gbps sustained UDP). Official ramp rose from **12,500 → 14,000 PASS** (`p50 10 / p95 17 / p99 20 ms`).

### M4 Improvements Verified on `c6in.2xlarge` (`a2f0f50` → `07a36ab`)

1. **Catch-up tick schedule (`#10`):** Replaced `time.Ticker` with an absolute-deadline `time.Timer` catch-up loop, eliminating permanent +300 ms schedule slips after brief density spikes.
2. **Open hotspot map (`#11`):** Opened park interiors (`mask 3`) and shrank buildings to 4×4, cutting tight hotspot cells (<85% Layer 0 within 300 units) from 37% to **0 / 156,016 (0.00%)** and raising hotspot arrival to **91% → 98% → 99% → 99% → 99%**.
3. **Linux UDP GSO (`UDP_SEGMENT`, `#12`) + Socket-pinned 4-tick AOI (`#13`):** Batched multi-datagram player ticks into single `UDP_SEGMENT` sends (up to 40 segments / 56 KB) and split AOI into 20 Hz near (`r <= 50`) + 5 Hz per-viewer far (`r <= 155`) pinned 1-to-1 per UDP socket.
4. **12,000-player 5-min hold counters (`07a36ab`):** `72,013,159` ticks, `0` missed ticks, `0` drops, `0` protocol violations, `0` UDP gaps/partials, `73,149,101` visibility checks (100.000%), `118,893,403` position checks (0 wrong), `509,183` `USE` rolls (odds PASS), `763/763` locked-layer probes (`REJECT 17`), `208.50 GB` / `204.44M` datagrams delivered (**5.56 Gbps / 681k dgrams/s**).
