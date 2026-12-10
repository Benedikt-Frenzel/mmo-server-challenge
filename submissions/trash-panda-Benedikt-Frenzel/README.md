# Trash Panda Tycoon

A raccoon scavenging MMO for the [MMO Server Challenge](../../README.md): one shared
10,000 × 10,000 city at 20 ticks a second, no shards, no instances. Chase the moving
**Pizza Truck** hotspot, rummage through trash, pry open Gold Dumpsters, unlock the
Sewer and Rooftop layers, buy ridiculous hats from the Trash King, and splat or
screech at the pandas next to you.

Written in Go, self-contained in this folder (`go.mod`, `cmd/`, `internal/`, `web/`,
`terrain.txt`), with a vanilla JS canvas client that needs no bundler.

## Quick start

```bash
sudo ./install.sh        # once, as root: pinned Go toolchain -> /usr/local/go
./build.sh               # non-root: builds ./trash-panda
PORT=7000 HOTSPOT_SEED=42 ./run.sh
```

`run.sh` runs in the foreground and `exec`s the server, so Ctrl-C or SIGTERM stops
the Go process directly. Environment knobs:

| Variable | Default | Meaning |
|---|---|---|
| `PORT` | `7000` | Base UDP port; the server binds `PORT..PORT+15` |
| `HOTSPOT_SEED` | `42` | Seed for the Pizza Truck path (must match the bots' `--seed`) |
| `GOGC` | `400` | GC target percentage |
| `GOMEMLIMIT` | `12GiB` | Soft heap limit for the 16 GiB scoring box |

On a real box, run `sudo ../../ops/tune-linux.sh` first and then `sudo ./setup.sh`
for sysctl-only tuning, including 32 MiB socket buffers and `io_uring` enablement.

## Controls

**Desktop:** `WASD` / arrows to roam · `Space` to scavenge · `E` to interact
(dumpsters, manholes, ramps, Trash King shops) · `Q` to throw a splat · `R` to
screech · `1`–`4` to switch layer · `Enter` to chat · `M` mute · `H` help ·
mouse wheel to zoom.

**Touch:** thumbstick to move, and the Scavenge / Interact / Splat / Screech
buttons plus the layer bar.

## Architecture: five deep modules

| Module | Hides | Seam |
|---|---|---|
| `internal/transport` | 16 UDP sockets, cookie handshake, reliable lane, `recvmmsg`, per-worker `io_uring` TX (`sendmmsg` fallback), UDP GSO | `Start`, `DrainInbound`, `SendTickState` |
| `internal/engine` | The 20 Hz single-writer simulation, SoA player state, spatial grid, AOI fan-out | `StepTick(now)` / `Run(ctx)` |
| `internal/game` | Trash Panda rules: economy, shops, dumpster minigame, splats, chat, heatmap | `OnPlayerJoin`, `OnUseReward`, `HandleExtension`, `OnTick` |
| `internal/terrain` | 400 × 400 four-layer map, exact `f32` sliding movement, hotspot path | `Load`, `Step`, `Allows`, `HotspotAt` |
| `internal/protocol` | Core and extension frame codecs, UDP datagram framing | `DecodeFrame`, zero-alloc `Append*` |

`cmd/trash-panda` is the only place that wires them together; each module is
testable on its own (the transport even has an in-memory adapter).

## Why it's fast

- **Zero allocations in the tick loop.** Players live in preallocated
  struct-of-arrays slices. Workers reuse scratch for visible IDs and `LEAVE`
  IDs, and each player's 13-byte `STATE`
  record is prebuilt once per tick in grid order (the grid's `rec` array) and
  gathered straight into the zero-copy TX scratch. `BenchmarkEngineTick` reports
  `0 allocs/op`, asserted by `TestGameWiredTickDoesNotAllocate`, and workers diff
  visible sets through a generation-stamped slot array instead of allocating maps.
- **Encode once, fan out many.** Each player's 13-byte `STATE` record is encoded
  once per tick and `SendTickState` gathers it directly into outgoing datagrams.
  Active slots are partitioned by socket in spatial grid order. The AOI scan
  splits out the interior loop, where candidates need no distance check.
  Workers skip rewriting retention stamps for already-visible players on near-only ticks.
  The full cycle diffs the visible set. `INFO` precedes the first `STATE` and
  `LEAVE` uses the 151-unit retention radius.
- **Counting-sort spatial grid.** 400 × 400 cells, rebuilt each tick in O(players),
  so AOI queries touch only neighbouring cells. Near players get 20 Hz, far ones
  5 Hz, staggered by `(tick + id) % 4`.
- **Lock-free session lookup.** Each socket shard has 4,095 atomic session
  slots with generation-checked IDs and a locked overflow map.
- **Batched syscalls.** Each blocking UDP socket receives with
  `recvmmsg(MSG_WAITFORONE)` and a 25 ms receive timeout. All sends use
  `MSG_DONTWAIT`. Each fan-out worker shares one 1,024-entry `io_uring` ring
  across sockets and flushes at 512 queued messages once the current GSO
  train is complete. Rings use `COOP_TASKRUN | NO_SQARRAY` where supported.
  The parallel workers lock one OS thread each and upgrade to
  `SINGLE_ISSUER | DEFER_TASKRUN` where supported. Direct `IORING_OP_SEND` uses registered
  sockets and sticky `UDP_SEGMENT=1400` where supported. The transport builds
  `Msghdr` lazily for paths that need it. Startup logs report the initial ring
  and send modes. The post-bind log reports how many workers upgraded.
- **Staggered heatmaps.** The server samples density every 100 ticks and sends
  the same sample to four slot cohorts over four consecutive ticks.
- **Static and small.** `CGO_ENABLED=0`, `-ldflags="-s -w"`, and `GOGC=400` /
  `GOMEMLIMIT=12GiB` so the GC trades a little memory for steady 50 ms ticks.

## Run it locally with the challenge tools

From the repository root (needs Rust for the bots):

```bash
cargo build --release -p tide-bot -p tide-bridge

# terminal 1: the server
cd submissions/trash-panda-Benedikt-Frenzel && ./build.sh && PORT=7000 HOTSPOT_SEED=42 ./run.sh

# terminal 2: conformance check (200 bots, 120 s)
./target/release/tide-bot --port 7000 --seed 42 --transport udp \
  --terrain submissions/trash-panda-Benedikt-Frenzel/terrain.txt --mode check

# terminal 3: play it in a browser
TIDE_SERVER=127.0.0.1:7000 ./target/release/tide-bridge \
  --listen 127.0.0.1:8090 \
  --web submissions/trash-panda-Benedikt-Frenzel/web
```

Open <http://127.0.0.1:8090>. The server is Linux-only (`recvmmsg`, `io_uring` / `sendmmsg`); on
macOS, run it inside a Linux container or VM (for example Docker).

## Benchmarks

See [BENCHMARKS.md](./BENCHMARKS.md) for local `tide-bot --mode ramp`/`hold` numbers, `pprof` findings, and tuning progression.
