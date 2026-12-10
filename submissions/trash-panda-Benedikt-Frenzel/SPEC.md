# Trash Panda Tycoon — Technical & Game Specification

> Self-contained MMO Server Challenge v1 submission in `submissions/trash-panda-Benedikt-Frenzel/`.
> See [GLOSSARY.md](./GLOSSARY.md) for canonical domain terms and [docs/adr/](./docs/adr/) for key architectural decisions.

---

## 1. Goals & Constraints

- **Performance target:** Top-5 competitive server (>15,000 concurrent players on AWS `c6in.2xlarge`, 8 vCPU / 16 GiB RAM / 12.5 Gbps NIC, Ubuntu 24.04) with tick jitter p95 < 50 ms, p99 < 100 ms, and 0 protocol/odds violations.
- **Fun target:** Immediately hilarious browser MMO for the community fun round — raccoon scavenging chaos around a moving **Pizza Truck**, Gold Dumpster prying minigame, unlockable Sewer & Rooftop layers, visible Hats, trash Splats, and Screeches.
- **Challenge contract:** Strictly conforms to MMO Server Challenge v1 (`docs/CORE.md`, `docs/PROTOCOL.md`, `data/core.json`).
  - **No special-casing bots:** Bots and humans share the exact same server code path, build, and automatic broadcasts.
  - **Self-contained folder:** All source code, scripts (`install.sh`, `build.sh`, `run.sh`, `setup.sh`), `terrain.txt`, and `web/` live exclusively inside `submissions/trash-panda-Benedikt-Frenzel/`.
  - **Normal kernel networking only:** `recvmmsg`, per-worker `io_uring` TX (`sendmmsg` fallback), and `UDP_SEGMENT` GSO via `golang.org/x/sys/unix`. No kernel bypass.
  - **Sysctl-only setup:** `setup.sh` applies best-effort kernel settings for socket buffers, receive backlog and budget, and `io_uring` availability.

---

## 2. Architecture: Deep Modules & Seams

The server is structured into **five deep modules** separated by clean **seams**. Each module hides its internal complexity behind a small **interface** that serves as both caller surface and test surface.

```
┌─────────────────────────────────────────────────────────────────────────┐
│                           cmd/trash-panda                               │
│                  (CLI flags, env vars, lifecycle)                       │
└───────────────────────────────┬─────────────────────────────────────────┘
                                │
        ┌───────────────────────┼───────────────────────┐
        ▼                       ▼                       ▼
┌───────────────┐       ┌───────────────┐       ┌───────────────┐
│   transport   │◀─────▶│    engine     │◀─────▶│     game      │
│  UDP 16-port  │ seam  │ 20 Hz SoA sim │ seam  │ Trash Panda   │
│  Cookie/2-Lane│       │ Grid + FanOut │       │ Rules/Ext Ops │
│ io_uring/GSO  │       │ Core Contract │       │ Minigame/Shop │
└───────────────┘       └───────┬───────┘       └───────────────┘
                                │
                                ▼
                        ┌───────────────┐
                        │    terrain    │
                        │ 400x400 Map   │
                        │ Step/Validate │
                        └───────────────┘
```

### Module 1: `terrain` (`internal/terrain`)
- **Responsibility:** Loads, generates, and validates the 400×400 4-layer terrain map (`terrain.txt`), and implements exact f32 `Step(x, y, dx, dy, layer)` sliding movement + `HotspotPath` (`splitmix64` with `snap_hotspot` fallback).
- **Interface:**
  - `Load(path string) (*Map, error)` / `Generate(seed uint64) *Map`
  - `Validate() error` (enforces ≤ 20% blocked, full `(cell, layer)` connectivity, 10×10 window non-blocked invariant, free-layer reachability)
  - `Step(x, y, dx, dy float32, layer uint8) (nx, ny float32)` (exact f32 match with `core::step_terrain`)
  - `Allows(x, y float32, layer uint8) bool` / `IsFree(layer uint8) bool`
  - `HotspotAt(seed uint64, period uint32) (x, y float32)`
  - `RandomSpawn(rng *SplitMix64) (x, y float32)` (uniformly distributed across open Layer 0 cells across all districts)
- **Seam:** Pure, deterministic value module with zero I/O in hot methods. Tested directly against `crates/common` reference vectors.

### Module 2: `protocol` (`internal/protocol`)
- **Responsibility:** Little-endian binary encoding/decoding for all v1 core frames (`< 0xA0`), Trash Panda extension frames (`0xA1–0xA7`), and UDP datagram framing (`HELLO`/`CHALLENGE`/`CONNECT`/`ACCEPT`/`DATA`/`BYE`, `DGRAM_MAX = 1400`, `REL_MAX = 1300`).
- **Interface:**
  - `DecodeFrame(buf []byte) (Frame, int, error)` (returns strict validation error on malformed core frames so caller disconnects client)
  - Zero-alloc `Append*` encoders writing directly into caller-owned `[]byte` scratch buffers.
  - `PackFlags(layer, hat, emote uint8) uint8` / `UnpackFlags(flags uint8) (layer, hat, emote uint8)`
- **Seam:** Stateless byte codec; 100% unit-testable with golden byte fixtures and fuzz tests.

### Module 3: `transport` (`internal/transport`)
- **Responsibility:** Owns the 16 UDP sockets (`PORT..PORT+15`), stateless cookie handshake (`HELLO` → `CHALLENGE` → `CONNECT` → `ACCEPT`), per-session reliable lane (ordering, ack tracking, 5-tick resend, 512 KB backlog drop), and a dense session list per socket for the 5-second idle sweep.
- **Session lookup:** Each socket shard has 4,095 atomic slots for lock-free lookups. Lookups compare the full ID, including its generation, against the loaded session. A locked map handles overflow.
- **Linux I/O:** Receives with blocking `recvmmsg(MSG_WAITFORONE)` and a 25 ms socket timeout, and sends with `MSG_DONTWAIT`.
  Each worker has a 1,024-entry `io_uring` ring with fixed-file sockets when registration succeeds. A worker flushes all its socket batches at 512 queued messages once the current GSO train is complete.
  Rings use `COOP_TASKRUN | NO_SQARRAY` where supported. Each parallel fan-out worker locks its OS thread before attempting the upgrade to `SINGLE_ISSUER | DEFER_TASKRUN` and submits from that thread thereafter.
  Direct `IORING_OP_SEND` supplies the destination in `addr2` and uses sticky `UDP_SEGMENT=1400` to split datagram trains. This addressed SEND requires Linux 6.2 or newer. Paths that need a `Msghdr`, including `IORING_OP_SENDMSG` and `sendmmsg`, build it lazily.
  Startup reports the ring count, fixed-file count, and send mode. The post-bind log reports how many workers upgraded.
- **Interface (Seam):**
  - `Start(basePort int) error` / `Close() error`
  - `Tick(now time.Time)` / `DrainInbound(dst []InboundEvent) []InboundEvent` (sharded inbound queue drain)
  - `SendTickState(workerID int, sessionID, tick uint32, rel []byte, state StateView)` on both shipped adapters via `DirectStateSender`, followed by `FlushWorker(workerID int)`. The transport gathers grid records directly into DATA datagrams.
  - `DropSession(sessionID uint32)`
- **Adapters at this seam:**
  1. `LinuxUDPAdapter` (`recvmmsg` + per-worker `io_uring` TX with `sendmmsg` fallback on 16 sockets, production)
  2. `InMemoryAdapter` (in-process test harness for deterministic multi-tick simulation tests without sockets)

### Module 4: `engine` (`internal/engine`)
- **Responsibility:** Owns the single-writer 20 Hz simulation loop, Struct-of-Arrays (SoA) player state, counting-sort 400×400 spatial grid, parallel worker-pool AOI fan-out (`0–50` @ 20 Hz, `50–151` @ 5 Hz staggered by `(tick + id) % 4 == 0`), generation-stamped slot-array visible-set diff (`INFO` before first `STATE`, `LEAVE` beyond `aoiKeep = 151`), `USE` odds roller (`data/core.json`), and `HOTSPOT` announcements.
- **Interface:**
  - `New(cfg Config, m *terrain.Map, tx transport.Transport, rules game.Rules) *Engine`
  - `StepTick(now time.Time)` (callable directly in unit/bench tests, or driven by the 50 ms wall-clock loop in `Run(ctx)`)
- **Performance invariants:**
  - **0 heap allocations per tick** in steady state (`AllocsPerRun == 0` verified by Go benchmark).
  - Preallocated flat SoA arrays sized up to `MaxPlayers` (e.g. 65,536 slots, ~20 MB total).
  - Partition active slots by socket in spatial grid order once per tick. Split the AOI scan into an interior loop without distance checks and a fringe that tests each candidate. Reuse per-worker scratch for the visible set, grid indexes, and `LEAVE` IDs.
  - Encode each active player's 13-byte `STATE` record **once per tick** in grid order before parallel fan-out. Near-only ticks skip rewriting the retention stamps for already-visible players. The full-cycle leave pass uses those stamps.

### Module 5: `game` (`internal/game`)
- **Responsibility:** Trash Panda Tycoon domain rules on top of the core contract: Caps currency, Layer Pass unlocks (`Sewer Pass`, `Trash Glider`), 7 collectible Hats, deterministic Gold Dumpster lid-prying minigame replay/verification, Splat projectile broadcasts, local Chat rate limiting, and 16×16 density heatmap generation.
- **Interface:**
  - `OnPlayerJoin(ctx TickContext, p *PlayerExt)`
  - `OnUseReward(ctx TickContext, p *PlayerExt, outcome uint16, reward uint64)` (credits Caps 1:1 alongside Core Balance)
  - `HandleExtension(ctx TickContext, p *PlayerExt, opcode uint8, payload []byte)`
  - `OnTick(ctx TickContext)` (emote auto-expiry, then `BuildHeatmap(players []PlayerExt, dst *[256]byte)` every 100 ticks / 5 s and delivery to four slot cohorts over four consecutive ticks)
  - `TickContext.Host` (`ExtHost`: `Send`, `Broadcast`, `BroadcastAll`) queues extension frames on the reliable lane.

---

## 3. World & 4-Layer Terrain Map (`terrain.txt`)

- **Dimensions:** 10,000 × 10,000 world units = 400 × 400 cells (25 × 25 units each).
- **Header:**
  ```
  free 3
  hotspot 1
  ```
- **Bitmask semantics:**
  - **Bit 0 (`1`) — Layer 0 (Street, free):** Roads, sidewalks, parks, plazas, alleys (~97% of map). All new players spawn uniformly across open Layer 0 cells. The **Pizza Truck** (`hotspot 1`) always lands here.
  - **Bit 1 (`2`) — Layer 1 (Hedge, free):** Park hedges and bushes overlapping Layer 0 across every park (mask `3`), with mask `2` only in small dense clumps.
  - **Bit 2 (`4`) — Layer 2 (Sewer, locked — `Sewer Pass`):** Underground shortcut tunnels connecting districts, entered via **Manholes** (mask `5` = Layer 0+2) distributed across every district (ensuring bots easily reach a locked-layer cell for the `REJECT(0x04, 17)` check).
  - **Bit 3 (`8`) — Layer 3 (Rooftop, locked — `Trash Glider`):** Compact 4×4 building rooftops (~2.5% of map, blocked on Layers 0–2, walkable on Layer 3!) connected to streets via **Launch Ramps** (mask `9` = Layer 0+3).
- **Validity guarantees (checked by `terrain.Validate()` and `tide-bot --terrain`):**
  1. Blocked (`0`) cells ≤ 12% (the generated city has none).
  2. Every allowed `(cell, layer)` pair is mutually reachable.
  3. Every aligned 10×10-cell window has open Layer 0 ground.
  4. Every free `(cell, layer)` pair is reachable using free layers (`0` and `1`) only.
  5. Street-level parks and compact buildings keep every hotspot-eligible cell at ≥ 85% standable Layer 0 ground within 300 units; wide avenues ensure ≥ 95% of hotspot-chasing bots arrive before each 60 s jump (limit is 50%).
- **Static Landmarks (deterministic from map seed, shared by server & browser client):**
  - **10 Trash King Hideouts** (spread across districts, interaction radius 80 units) for shopping.
  - **40 Gold Dumpsters** (20 in Parks/Alleys on Layer 0/1, 10 in Sewers on Layer 2, 10 on Rooftops on Layer 3).

---

## 4. Gameplay Loop, Economy & Extension Protocol

### 4.1 Core `flags` Byte Layout (0 Extra Bandwidth)

Used in `STATE` (`0x82`) and `TICK_END` (`0x87`):

```
Bit:   7  6  5 | 4  3  2 | 1  0
      [ Emote ] [  Hat  ] [Layer]
```

- **Bits `0..1` (Layer visual):** `0` Foot, `1` Hedge Sneak, `2` Sewer Skateboard, `3` Trash Glider.
- **Bits `2..4` (Equipped Hat):**
  - `0`: None
  - `1`: Pizza Box Crown (50 Caps)
  - `2`: Trash Lid Helmet (100 Caps)
  - `3`: Tin Foil Hat (150 Caps)
  - `4`: Chef Toque (250 Caps)
  - `5`: Banana Peel Wig (400 Caps)
  - `6`: Cool Shades (600 Caps)
  - `7`: Golden Trash Crown (1,500 Caps — or rare Gold Dumpster drop)
- **Bits `5..7` (Activity / Emote, auto-expires after 15–30 ticks):**
  - `0`: Idle / Walking
  - `1`: Scavenging (`USE`)
  - `2`: Prying Gold Dumpster
  - `3`: Screech (Hiss shockwave)
  - `4`: Throwing Splat
  - `5`: Victory Cheer (Epic/Legendary/Mythic find or Dumpster win)

### 4.2 Core `USE` → Scavenge Mapping

Odds and rewards are strictly locked to `data/core.json`:

| Outcome | Weight | Reward (`Balance` & `Caps`) | Trash Panda Flavor |
|---|---:|---:|---|
| 0 (`common`) | 600 | 1 | Half-Eaten Apple Core |
| 1 (`uncommon`) | 250 | 5 | Soggy French Fries |
| 2 (`rare`) | 100 | 25 | Warm Garlic Knots |
| 3 (`epic`) | 40 | 100 | Whole Pepperoni Pizza |
| 4 (`legendary`) | 9 | 1,000 | Shiny Chrome Toaster |
| 5 (`mythic`) | 1 | 10,000 | Golden Truffle Pizza |

*Invariant:* `Core Balance` is strictly `sum(USE rewards)` and is **never** decremented. `Caps` starts at 0, receives `+reward` on every `USE` (plus Gold Dumpster bonuses), and is spent at Trash King Hideouts.

### 4.3 Extension Opcodes (`0xA1–0xA7`)

All extension frames use the standard `u16 len, u8 opcode, payload` format on the reliable lane.

#### Client → Server

| Op | Name | Payload | Rules |
|---|---|---|---|
| `0xA1` | `DUMPSTER_START` | `u8 dumpsterId` | Must be within 80 units of `dumpsterId` on a matching layer, off 15 s personal cooldown. Server replies with `DUMPSTER_SEED`. |
| `0xA2` | `DUMPSTER_FINISH` | `u8 dumpsterId, u16 n, n × u16 pressTick` | Client sends 60 Hz press ticks (≤ 300 ticks / 5 s) for the 3-stage lid-prying timing wheel. Server replays deterministically and awards Caps (50–300, higher in Sewer/Rooftop) + 10% Hat drop chance. |
| `0xA3` | `SHOP_BUY` | `u8 itemType, u8 itemId` | Within 100 units of any Trash King Hideout. `itemType=0`: Layer Pass (`itemId=2` Sewer 150 Caps, `itemId=3` Rooftop 600 Caps). `itemType=1`: Hat (`itemId=1..7`). `itemType=2`: Equip owned Hat (`itemId=0..7`). |
| `0xA4` | `SPLAT_THROW` | `i8 dx, i8 dy, u8 trashKind` | Cooldown 1.5 s (30 ticks). `trashKind`: `0` Banana, `1` Fishbone, `2` Pizza Box. Broadcast to players within 150 units. |
| `0xA5` | `EMOTE` | `u8 emoteKind` | Cooldown 1 s (20 ticks). Sets `flags` bits 5–7 (`3` Screech, `5` Cheer) for 20 ticks. |
| `0xA6` | `CHAT` | `str text` | 1–120 UTF-8 bytes, no control chars, cooldown 2 s (40 ticks). Broadcast to players within 150 units. |

#### Server → Client

| Op | Name | Payload | Delivery |
|---|---|---|---|
| `0xA1` | `PROFILE` | `u64 caps, u8 unlockedLayerMask, u8 ownedHatMask, u8 equippedHat` | To self on join & after any Caps/unlock/hat change. |
| `0xA2` | `DUMPSTER_RES` | `u8 kind, u8 dumpsterId, u32 seedOrReward, u8 bonusHat` | `kind=0`: start (`seed`), `kind=1`: success (`rewardCaps`, `bonusHat`), `kind=2`: woke watchdog (fail). |
| `0xA4` | `SPLAT_EVT` | `u32 fromId, f32 x, f32 y, i8 dx, i8 dy, u8 trashKind` | To players within 150 units of thrower (only when thrown). |
| `0xA6` | `CHAT_EVT` | `u32 fromId, str text` | To players within 150 units of speaker (only when spoken). |
| `0xA7` | `HEATMAP` | `u32 tick, 256 × u8 density` | Samples 16×16 world crowd density every 100 ticks (5 s). Four slot cohorts receive the sample over four ticks starting at the sample tick (~50 B/s per player). |

---

## 5. Browser Client (`web/`)

- **Stack:** Vanilla HTML/CSS/JS + HTML5 Canvas 2D + Web Audio API (zero npm/bundler dependency in `build.sh`).
- **Connection:** Connects via `ws(s)://<host>/ws` (served by `crates/bridge`), decodes framed binary stream (`u16 len, u8 opcode, payload`).
- **Visuals & Juice:**
  - Procedural Cartoon Trash Pandas: bobbing walk cycle, ringed tail wag, distinct visuals per Layer (sneaking bush overlay, sewer skateboard, cardboard trash glider), all 7 Hats drawn on head.
  - Pizza Truck Hotspot: flashing hazard lights, floating pizza slices, pulsing minimap beacon, distance arrow when off-screen.
  - Gold Dumpster Minigame overlay: crisp 60 fps timing ring ("Hold & Release in the green zone — don't wake the watchdog!").
  - Social Chaos: flying Splat arcs with impact decals, Screech radial sound-rings, floating chat bubbles, and synthesized Web Audio sound effects (raccoon chirps, trash rummage, splat, gong on Mythic).
  - HUD: Caps counter, Core Scavenge total, Layer switcher (`1–4` / `E` on Manhole or Ramp), Trash King Shop modal, 16×16 live crowd heatmap minimap.

---

## 6. Performance & Verification Plan

1. **Unit & Zero-Alloc Tests (`go test ./...`):**
   - Exact terrain `Step` parity against `crates/common`.
   - `HotspotPath` parity against `splitmix64` reference vectors.
   - Protocol frame & UDP datagram round-trip + malformed-frame rejection tests.
   - `BenchmarkEngineTick` verifying **0 allocs/op** in steady-state simulation and fan-out.
2. **Conformance Gate:**
   - `./target/release/tide-bot --port 7000 --seed 42 --transport udp --terrain submissions/trash-panda-Benedikt-Frenzel/terrain.txt --mode check`
   - Must exit `0` (`CONFORMANT`) with every check `PASS`.
3. **Browser Playtest:**
   - Run `tide-bridge` against local Go server + 150 background bots and verify full gameplay loop in browser.
4. **Local & Gibson Load Benchmarks:**
   - Run `tide-bot --mode ramp` and `--mode hold` locally and on Gibson VMs / synteq, profile with `pprof` (CPU, heap, escape analysis), and optimize (`sendmmsg` batching, UDP GSO `UDP_SEGMENT`, worker pinning, GC tuning).
5. **Submission Scripts & Clean Ubuntu CI Check:**
   - Verify `install.sh`, `build.sh`, `run.sh`, `setup.sh` in a clean `ubuntu:24.04` container.
