// Package transport owns the UDP sockets and the session layer between them
// and the engine: the stateless cookie handshake, the reliable and unreliable
// lanes, and batched recvmmsg/sendmmsg I/O on Linux.
//
// The seam is Transport. The engine drains inbound events once per tick, sends
// one batch per player through a fan-out worker, and flushes that worker's
// sendmmsg batch. LinuxUDPAdapter is the production implementation;
// InMemoryAdapter is the deterministic in-process harness for engine tests.
package transport

import "time"

const (
	// MaxPorts is the number of UDP sockets the server binds: PORT..PORT+15.
	MaxPorts = 16
	// ResendTicks is how many ticks an unacked reliable message waits before
	// it is sent again (the reference server's RESEND_TICKS).
	ResendTicks = 5
	// MaxBacklog drops a session whose unacked reliable backlog is larger.
	MaxBacklog = 512 << 10
	// IdleTimeout drops a session that has been silent for this long.
	IdleTimeout = 5 * time.Second
)

// EventKind says what an InboundEvent is.
type EventKind uint8

const (
	// EventConnect: a CONNECT with a valid cookie created a session.
	EventConnect EventKind = iota + 1
	// EventMessage: one client frame arrived on a session.
	EventMessage
	// EventDisconnect: a session ended (BYE, timeout, backlog, bad frame).
	EventDisconnect
)

// InboundEvent is one thing the engine must react to.
//
// Payload points into the transport's receive arena and stays valid until the
// next DrainInbound call, so the engine must copy anything it keeps past the
// tick.
type InboundEvent struct {
	Kind    EventKind
	Session uint32
	Opcode  uint8
	Payload []byte
}

// Addr is an IPv4 UDP endpoint. It is comparable, so it doubles as a map key.
type Addr struct {
	IP   [4]byte
	Port uint16
}

// Transport is the seam between the engine and the network.
//
// Lifecycle: Start once, then Tick/DrainInbound/SendTickBatch/FlushWorker every
// tick, then Close. SendTickBatch for one session and FlushWorker for one
// worker must not run concurrently with themselves; different workers may run
// in parallel.
// After BindWorkerThread(w) upgrades a worker to SINGLE_ISSUER, SendTickBatch,
// SendTickState and FlushWorker for w must stay on the OS thread locked by
// Engine.fanLoop.
type Transport interface {
	// Start binds the UDP ports and starts the receive loops.
	Start(basePort int) error
	// Close stops the receive loops and closes the sockets.
	Close() error
	// DrainInbound moves the events received since the last call into dst,
	// reusing its capacity. It is called once per tick.
	DrainInbound(dst []InboundEvent) []InboundEvent
	// SendTickBatch queues one session's reliable frames and this tick's
	// unreliable snapshot for delivery. rel is a run of whole frames; the
	// transport splits it into reliable messages itself. workerID selects the
	// caller's preallocated send batch.
	SendTickBatch(workerID int, sessionID uint32, tick uint32, rel []byte, unreliable []byte)
	// FlushWorker hands the worker's queued datagrams to the kernel.
	FlushWorker(workerID int)
	// DropSession disconnects a session the engine no longer wants.
	DropSession(sessionID uint32)
	// Tick runs the periodic work (idle timeouts) at the given time.
	Tick(now time.Time)
}

// StateView describes pre-packed 13-byte grid STATE records to gather directly
// into outbound DATA datagrams without an intermediate snapshot buffer.
type StateView struct {
	GridRec []byte   // concatenated 13-byte STATE records in grid order
	Idx     []uint32 // grid indexes visible to this viewer
	TickEnd []byte   // already-encoded TICK_END frame (must be appended last)
}

// DirectStateSender is optionally implemented by a Transport that can gather
// StateView records straight into its packed datagrams. fanPlayer uses it when
// available and falls back to SendTickBatch otherwise.
type DirectStateSender interface {
	SendTickState(workerID int, sessionID, tick uint32, rel []byte, state StateView)
}
