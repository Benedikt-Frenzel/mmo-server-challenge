# ADR 0001: Go Server with Zero-Allocation Hot Path

We implement the Trash Panda Tycoon server in Go rather than forking the reference Rust server (`crates/server`). Go gives fast iteration and clean concurrency for our custom server, and Linux `golang.org/x/sys/unix` exposes `recvmmsg`, `sendmmsg`, and `UDP_SEGMENT` (GSO) directly without CGo.

## Considered Options

- **Fork Tidepool (Rust):** Zero GC pauses and ready-made `crates/common` UDP/core implementation, but less interesting as an engineering experiment and slower to iterate on from scratch.
- **Go with Zero-Alloc Hot Path (chosen):** Requires writing the v1 UDP transport and core contract in Go and enforcing strict allocation discipline in the 20 Hz simulation and fan-out loops, verified by `go test -benchmem` and `tide-bot`.

## Consequences

- Every per-tick data structure (player state SoA, spatial counting-sort grid, AOI merge buffers, datagram encoders, `mmsghdr` batches) must be preallocated and reused so GC never triggers tick-jitter spikes above the 50 ms p95 / 100 ms p99 limits.
- `install.sh` installs a pinned Go toolchain onto `/usr/local/go/bin` (symlinked into `/usr/local/bin`) on a clean Ubuntu 24.04 box.
