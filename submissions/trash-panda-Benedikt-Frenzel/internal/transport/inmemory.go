package transport

import (
	"sync"
	"sync/atomic"
	"time"
)

// SentDatagram is one datagram an InMemoryAdapter handed to the "network".
// Data is valid until the next datagram is sent, so copy it if you keep it.
type SentDatagram struct {
	Sock int
	Addr Addr
	Data []byte
}

// InMemoryAdapter runs the real session layer in process, with no sockets.
// It is deterministic: time only moves through Tick, and every datagram is
// delivered synchronously, so engine tests can script multi-tick scenarios.
type InMemoryAdapter struct {
	*core
	now       atomic.Int64 // unix nanos
	mu        sync.Mutex
	sent      []SentDatagram
	sentArena []byte
	closed    atomic.Bool
}

var _ Transport = (*InMemoryAdapter)(nil)

// The promoted core.SendTickState lets engine tests drive the fused path.
var _ DirectStateSender = (*InMemoryAdapter)(nil)

// NewInMemoryAdapter builds an adapter with one send batch per worker. The
// clock starts at the Unix epoch and only Tick moves it.
func NewInMemoryAdapter(workers int) *InMemoryAdapter {
	if workers < 1 {
		workers = 1
	}
	a := &InMemoryAdapter{}
	a.now.Store(time.Unix(0, 0).UnixNano())
	a.core = newCore(workers, MaxPorts, a.clock, a.send, a.emit)
	return a
}

func (a *InMemoryAdapter) clock() time.Time { return time.Unix(0, a.now.Load()) }

// Start is a no-op: there are no sockets to bind.
func (a *InMemoryAdapter) Start(basePort int) error { return nil }

// Close stops the adapter.
func (a *InMemoryAdapter) Close() error {
	a.closed.Store(true)
	return nil
}

// Tick advances the fake clock and runs the idle sweep.
func (a *InMemoryAdapter) Tick(now time.Time) {
	a.now.Store(now.UnixNano())
	a.core.tick(now)
}

// FlushWorker drops the pack scratch: emit already copied every datagram.
func (a *InMemoryAdapter) FlushWorker(workerID int) { a.resetScratch(workerID) }

// Inject feeds one client datagram in, as if it arrived on socket sock.
func (a *InMemoryAdapter) Inject(sock int, from Addr, d []byte) {
	if a.closed.Load() {
		return
	}
	a.onDatagram(sock, from, d)
}

func (a *InMemoryAdapter) send(sock int, to Addr, d []byte) { a.queueSent(sock, to, d) }

func (a *InMemoryAdapter) emit(_ int, sock int, to Addr, d []byte) { a.queueSent(sock, to, d) }

func (a *InMemoryAdapter) queueSent(sock int, to Addr, d []byte) {
	a.mu.Lock()
	off := len(a.sentArena)
	a.sentArena = append(a.sentArena, d...)
	a.sent = append(a.sent, SentDatagram{Sock: sock, Addr: to, Data: a.sentArena[off : off+len(d)]})
	a.mu.Unlock()
}

// TakeSent moves the datagrams sent since the last call into dst. Their Data
// is only valid until the next send.
func (a *InMemoryAdapter) TakeSent(dst []SentDatagram) []SentDatagram {
	a.mu.Lock()
	dst = append(dst[:0], a.sent...)
	a.sent = a.sent[:0]
	a.sentArena = a.sentArena[:0]
	a.mu.Unlock()
	return dst
}
