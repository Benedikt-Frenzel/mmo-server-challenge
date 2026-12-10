package transport

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"trash-panda/internal/protocol"
)

const (
	neverTick = math.MaxUint32
	maxOOO    = 64
	arenaCap  = 64 << 10

	// Per-tick client limits from docs/PROTOCOL.md.
	maxMsgsPerTick  = 256
	maxBytesPerTick = 256 << 10

	// seg and nseg are u8: 255 datagrams is the most a snapshot can name.
	maxSegs = 255

	// tickScratchCap is one worker's packed-tick scratch: 8 MiB holds ~6,000
	// full 1,400-byte datagrams, so under target 12k+ load the early flush
	// runs 1-2x per worker per tick (which is why FlushWorker must always
	// precede resetScratch).
	tickScratchCap = 8 << 20

	// maxPackBytes bounds one session's packed tick (255 datagrams x 1,400 B =
	// 357,000 B). SendTickBatch flushes the worker early when less room than
	// this remains, so pack never reallocates the scratch under live iovecs.
	maxPackBytes = maxSegs * protocol.DGramMax

	// Admission and per-shard inbound bounds: a flood can never grow the
	// session table or the receive arena without limit.
	maxSessionsDefault = 65536
	inEventsMax        = 8192
	inBytesMax         = 1 << 20

	// shardFastSlots is the session-ID slot space of one shard. Slots
	// 0..shardFastSlots-2 index shard.fast directly; the last slot is the
	// sentinel that routes a shard's overflow sessions to the locked map.
	// 16 shards x 4,095 fast slots = 65,520 lock-free sessions.
	shardFastSlots = 4096
	overflowSlot   = shardFastSlots - 1
)

// inbound is the receive arena: the receive goroutines copy frame payloads
// here once, DrainInbound hands them to the engine, and the arena is reused
// two ticks later. Two arenas alternate so the events just returned stay
// intact until the engine has consumed them.
type inbound struct {
	mu     sync.Mutex
	events []InboundEvent
	spare  []InboundEvent
	arenas [2][]byte
	write  int
}

func (in *inbound) push(kind EventKind, session uint32, opcode uint8, payload []byte) {
	in.mu.Lock()
	a := in.arenas[in.write]
	off := len(a)
	a = append(a, payload...)
	in.arenas[in.write] = a
	var p []byte
	if len(payload) > 0 {
		p = a[off : off+len(payload)]
	}
	in.events = append(in.events, InboundEvent{Kind: kind, Session: session, Opcode: opcode, Payload: p})
	in.mu.Unlock()
}

// drain swaps the queued events out under the lock, then copies them into dst
// outside it, so the receive goroutine never waits on the consumer.
func (in *inbound) drain(dst []InboundEvent) []InboundEvent {
	in.mu.Lock()
	evs := in.events
	in.events = in.spare[:0]
	in.spare = evs
	in.write ^= 1
	in.arenas[in.write] = in.arenas[in.write][:0]
	in.mu.Unlock()
	return append(dst, evs...)
}

// shard is one socket's slice of the session table. Session IDs carry the
// socket index in their low 4 bits, so every lookup touches one shard and one
// inbound arena.
//
// A session ID is gen<<16 | slot<<4 | sock. A fast-slot ID has a non-zero
// 16-bit generation and slot < overflowSlot, so RX and TX resolve it with one
// atomic load and no lock: the generation makes a recycled slot's stale ID
// miss. Sessions admitted when all fast slots are busy get the overflowSlot
// sentinel and live in the map, which stays locked. ogen is the overflow
// generations' counter; admit picks the next free one.
type shard struct {
	mu       sync.RWMutex
	sessions map[uint32]*session
	fast     [shardFastSlots - 1]atomic.Pointer[session]
	// free holds the unused fast slot indexes; gen carries each slot's last
	// generation so a reused slot never repeats an ID. Admit and close mutate
	// both under mu, never on the steady-state RX/TX path.
	free []uint32
	gen  [shardFastSlots - 1]uint16
	// ogen is the last overflow generation handed out; like free and gen it is
	// only touched on admit, under mu.
	ogen uint16
	// list mirrors the sessions as a dense slice so the per-tick sweep
	// iterates contiguous pointers instead of hashing every map key. Removal
	// is O(1) swap-remove via session.listIdx; all of this is guarded by mu.
	list  []*session
	peers map[Addr]uint32
	in    inbound
}

// fastSlot returns id's fast slot and whether the ID takes the lock-free path.
func fastSlot(id uint32) (int, bool) {
	slot := int((id >> 4) & (shardFastSlots - 1))
	return slot, id>>16 != 0 && slot != overflowSlot
}

// lookup resolves a session ID. A fast-slot ID touches no lock and no map.
func (sh *shard) lookup(id uint32) *session {
	if _, ok := fastSlot(id); !ok {
		sh.mu.RLock()
		s := sh.sessions[id]
		sh.mu.RUnlock()
		return s
	}
	return sh.underLookup(id)
}

// underLookup is lookup for a caller that already holds sh.mu.
func (sh *shard) underLookup(id uint32) *session {
	if slot, ok := fastSlot(id); ok {
		if s := sh.fast[slot].Load(); s != nil && s.id == id {
			return s
		}
		return nil
	}
	return sh.sessions[id]
}

// admit assigns s a fast slot, or the overflow map when the shard's slots are
// all in use, and links it into the shard. It reports false when every
// overflow generation is live. The caller holds sh.mu.
func (sh *shard) admit(s *session) bool {
	if n := len(sh.free); n > 0 {
		slot := sh.free[n-1]
		sh.free = sh.free[:n-1]
		g := sh.gen[slot] + 1
		if g == 0 {
			g = 1 // gen 0 marks the overflow fallback
		}
		sh.gen[slot] = g
		s.id = uint32(g)<<16 | slot<<4 | uint32(s.sock)
		sh.fast[slot].Store(s)
	} else {
		// Overflow IDs carry the sentinel slot, so lookups take the map. Step
		// the generation past gen 0 and any ID still live: a wrap must skip a
		// session, never splice two players under one ID.
		for tried := 0; tried < 1<<16-1; tried++ {
			sh.ogen++
			if sh.ogen == 0 {
				sh.ogen = 1
			}
			id := uint32(sh.ogen)<<16 | overflowSlot<<4 | uint32(s.sock)
			if sh.sessions[id] == nil {
				s.id = id
				sh.sessions[id] = s
				sh.addSession(s)
				return true
			}
		}
		return false // every overflow generation is live
	}
	sh.addSession(s)
	return true
}

// detach unlinks s from its fast slot or the overflow map and from the dense
// list. The caller holds sh.mu.
func (sh *shard) detach(s *session) {
	if slot, ok := fastSlot(s.id); ok {
		sh.fast[slot].Store(nil)
		sh.free = append(sh.free, uint32(slot))
	} else {
		delete(sh.sessions, s.id)
	}
	sh.removeSession(s)
}

// addSession appends s to the shard's dense list. The caller holds sh.mu.
func (sh *shard) addSession(s *session) {
	s.listIdx = len(sh.list)
	sh.list = append(sh.list, s)
}

// removeSession swap-removes s from the shard's dense list. The caller holds
// sh.mu and has already checked that s is present.
func (sh *shard) removeSession(s *session) {
	i := s.listIdx
	last := len(sh.list) - 1
	if i != last {
		sh.list[i] = sh.list[last]
		sh.list[i].listIdx = i
	}
	sh.list[last] = nil
	sh.list = sh.list[:last]
}

// relOut is one reliable message waiting for its ack. body is
// arena[off:off+n] so the queue is a handful of small headers.
type relOut struct {
	seq      uint32
	sentTick uint32
	off      int32
	n        int32
}

// oooMsg is one out-of-order reliable body buffered until the gap in front of
// it fills. The body lives in session.oooArena, so a loss gap reuses the same
// storage instead of allocating a map and a slice per message.
type oooMsg struct {
	seq uint32
	off int32
	n   int32
}

type session struct {
	id    uint32
	addr  Addr
	sock  int
	nonce uint64
	// listIdx is this session's slot in shard.list, for O(1) swap-remove.
	// Guarded by the owning shard's mu.
	listIdx int

	lastRx atomic.Int64
	kill   atomic.Bool

	mu       sync.Mutex
	recvNext uint32
	// ooo buffers reliable bodies that arrived ahead of a gap; oooArena holds
	// their bytes. Both are bounded and reused for the session's lifetime.
	ooo      []oooMsg
	oooArena []byte
	nextSeq  uint32
	sentNext uint32 // next reliable seq advertised to the client; never drops
	out      []relOut
	outHead  int
	outBytes int
	arena    []byte
	// rateEpoch is the tick window the counters belong to. tick() bumps the
	// core-wide epoch, and the first inbound datagram of a window clears the
	// counters, so the sweep no longer writes every session every tick.
	// Guarded by mu, like rxMsgs and rxBytes.
	rateEpoch uint64
	rxMsgs    uint32
	rxBytes   uint32
}

// pendingFrame is a decoded client frame waiting to be copied into the
// shard's inbound arena. Frames are collected under s.mu and pushed after it
// is released, so the two locks never nest.
type pendingFrame struct {
	session uint32
	opcode  uint8
	payload []byte
}

// core is the transport-independent session layer: handshake, lanes,
// reassembly, resend and timeout. Adapters supply the clock, the immediate
// send path (handshake replies, BYE) and the batched tick send path.
type core struct {
	shards   [MaxPorts]shard
	admitted atomic.Int32
	secret   [32]byte
	now      func() time.Time
	send     func(sock int, to Addr, d []byte)
	emit     func(worker, sock int, to Addr, d []byte)
	// flush sends a worker's queued batches and then resets its pack scratch;
	// the adapter overrides the reset-only default once its sockets exist.
	flush func(worker int)

	maxSessions int
	inEventsMax int
	inBytesMax  int

	// padSegs zero-pads every non-final datagram of a multi-datagram tick to
	// DGramMax, so the Linux adapter can send the tick as one UDP GSO message.
	padSegs atomic.Bool

	// tickEpoch identifies the current rate-limit window. The serial engine
	// bumps it in tick(); inbound handlers compare their session's rateEpoch
	// against it under s.mu and reset lazily.
	tickEpoch atomic.Uint64

	// Per fan-out worker packing scratch; a worker is one goroutine at a time.
	scratch  [][]byte
	segStart [][]int32

	// Per socket decode scratch; a socket has one receive goroutine.
	relScratch [][]protocol.Rel
	pending    [MaxPorts][]pendingFrame

	dropBuf []*session
}

func newCore(workers, sockets int, now func() time.Time, send func(int, Addr, []byte), emit func(int, int, Addr, []byte)) *core {
	c := &core{
		secret:      newSecret(),
		now:         now,
		send:        send,
		emit:        emit,
		maxSessions: maxSessionsDefault,
		inEventsMax: inEventsMax,
		inBytesMax:  inBytesMax,
	}
	for i := 0; i < sockets; i++ {
		sh := &c.shards[i]
		sh.sessions = make(map[uint32]*session)
		sh.peers = make(map[Addr]uint32)
		for j := shardFastSlots - 2; j >= 0; j-- {
			sh.free = append(sh.free, uint32(j))
		}
		sh.in.arenas[0] = make([]byte, 0, arenaCap)
		sh.in.arenas[1] = make([]byte, 0, arenaCap)
	}
	c.scratch = make([][]byte, workers)
	c.segStart = make([][]int32, workers)
	for i := range c.scratch {
		c.scratch[i] = make([]byte, 0, tickScratchCap)
		c.segStart[i] = make([]int32, 0, maxSegs)
	}
	c.flush = c.resetScratch
	c.relScratch = make([][]protocol.Rel, sockets)
	for i := range c.relScratch {
		// The most reliable messages one admitted datagram can carry; sizing
		// for the wire limit means DecodeData never grows this scratch.
		c.relScratch[i] = make([]protocol.Rel, 0, protocol.DGramMax/protocol.RelHdr)
	}
	c.dropBuf = make([]*session, 0, 64)
	return c
}

func newSecret() [32]byte {
	var s [32]byte
	if _, err := rand.Read(s[:]); err != nil {
		// No entropy source is fatal for cookies, but a clock still beats zero.
		binary.LittleEndian.PutUint64(s[:], uint64(time.Now().UnixNano()))
	}
	return s
}

// sessionSock is the socket index encoded in a session ID.
func sessionSock(id uint32) int { return int(id & (MaxPorts - 1)) }

func (c *core) epoch() uint64 { return uint64(c.now().Unix()) / 10 }

// cookie is a keyed MAC over the client address, the HELLO nonce and the
// current 10 s epoch. Nothing is stored per client, so a spoofed HELLO can
// neither allocate state nor amplify traffic.
func (c *core) cookie(a Addr, nonce, epoch uint64) uint64 {
	var msg [6 + 8 + 8]byte
	copy(msg[:4], a.IP[:])
	msg[4] = byte(a.Port)
	msg[5] = byte(a.Port >> 8)
	binary.LittleEndian.PutUint64(msg[6:], nonce)
	binary.LittleEndian.PutUint64(msg[14:], epoch)
	h := hmac.New(sha256.New, c.secret[:])
	h.Write(msg[:])
	var sum [sha256.Size]byte
	return binary.LittleEndian.Uint64(h.Sum(sum[:0]))
}

func (c *core) sessionCount() int {
	n := 0
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.RLock()
		n += len(sh.list)
		sh.mu.RUnlock()
	}
	return n
}

// SetMaxSessions caps how many sessions the transport admits across all
// sockets. It must be called before traffic arrives.
func (c *core) SetMaxSessions(n int) {
	if n < 1 {
		n = maxSessionsDefault
	}
	c.maxSessions = n
}

// tryAdmit reserves one admission slot, or reports that the shared budget is
// full.
func (c *core) tryAdmit() bool {
	for {
		n := c.admitted.Load()
		if int(n) >= c.maxSessions {
			return false
		}
		if c.admitted.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

func (c *core) releaseAdmission() { c.admitted.Add(-1) }

// inboundFull reports whether a datagram of n bytes would cross the shard's
// inbound bounds. Such a datagram is dropped whole, before its reliable
// messages are acked or delivered.
func (c *core) inboundFull(sh *shard, n int) bool {
	in := &sh.in
	in.mu.Lock()
	full := len(in.events)+n/3+1 > c.inEventsMax || len(in.arenas[in.write])+n > c.inBytesMax
	in.mu.Unlock()
	return full
}

// onDatagram handles one received datagram. sock identifies the socket it
// arrived on; one goroutine owns each socket.
func (c *core) onDatagram(sock int, from Addr, d []byte) {
	if len(d) == 0 || sock < 0 || sock >= len(c.relScratch) {
		return
	}
	switch d[0] {
	case protocol.KindHello:
		nonce, err := protocol.DecodeHello(d)
		if err != nil {
			return
		}
		var out [32]byte
		c.send(sock, from, protocol.AppendChallenge(out[:0], nonce, c.cookie(from, nonce, c.epoch())))
	case protocol.KindConnect:
		c.onConnect(sock, from, d)
	case protocol.KindData:
		c.onData(sock, from, d)
	case protocol.KindBye:
		id, err := protocol.DecodeBye(d)
		if err != nil {
			return
		}
		sh := &c.shards[sessionSock(id)]
		s := sh.lookup(id)
		if s == nil || s.addr != from {
			return
		}
		c.closeSession(s, false)
	}
}

func (c *core) onConnect(sock int, from Addr, d []byte) {
	nonce, cookie, err := protocol.DecodeConnect(d)
	if err != nil {
		return
	}
	e := c.epoch()
	if cookie != c.cookie(from, nonce, e) && cookie != c.cookie(from, nonce, e-1) {
		return
	}

	sh := &c.shards[sock]
	sh.mu.Lock()
	var old *session
	if id, ok := sh.peers[from]; ok {
		s := sh.underLookup(id)
		if s != nil && !s.kill.Load() && s.nonce == nonce {
			sh.mu.Unlock()
			c.sendAccept(s) // our ACCEPT was lost: say it again
			return
		}
		old = s
		delete(sh.peers, from)
		if old != nil {
			sh.detach(old)
		}
	}
	if old == nil && !c.tryAdmit() {
		sh.mu.Unlock()
		return // over the shared session budget
	}
	s := &session{addr: from, sock: sock, nonce: nonce, nextSeq: 1, sentNext: 1, recvNext: 1, rateEpoch: c.tickEpoch.Load()}
	s.lastRx.Store(c.now().UnixNano())
	if !sh.admit(s) {
		sh.mu.Unlock()
		c.releaseAdmission()
		if old != nil {
			c.closeSession(old, false)
		}
		return // every overflow generation is live
	}
	sh.peers[from] = s.id
	sh.mu.Unlock()

	if old != nil {
		c.closeSession(old, false) // a new connection from the same address
	}
	sh.in.push(EventConnect, s.id, 0, nil)
	c.sendAccept(s)
}

func (c *core) sendAccept(s *session) {
	var out [16]byte
	c.send(s.sock, s.addr, protocol.AppendAccept(out[:0], s.nonce, s.id))
}

func (c *core) sendBye(s *session) {
	var out [8]byte
	c.send(s.sock, s.addr, protocol.AppendBye(out[:0], s.id))
}

// closeSession ends a session exactly once (the CAS decides who reports it)
// and tells the engine. It unlinks the session at once, so sendTick and onData
// stop finding it; a goroutine that already loaded it still sees kill under
// s.mu (send) or drops on the kill check (receive).
func (c *core) closeSession(s *session, bye bool) {
	if !s.kill.CompareAndSwap(false, true) {
		return
	}
	if bye {
		c.sendBye(s)
	}
	sh := &c.shards[sessionSock(s.id)]
	sh.mu.Lock()
	if sh.underLookup(s.id) == s {
		sh.detach(s)
		if sh.peers[s.addr] == s.id {
			delete(sh.peers, s.addr)
		}
		c.releaseAdmission()
	}
	sh.mu.Unlock()
	sh.in.push(EventDisconnect, s.id, 0, nil)
}

func (c *core) onData(sock int, from Addr, d []byte) {
	data, err := protocol.DecodeData(d, c.relScratch[sock])
	if err != nil {
		return
	}
	sh := &c.shards[sock]
	s := sh.lookup(data.Session)
	if s == nil || s.addr != from || s.kill.Load() {
		return
	}
	s.lastRx.Store(c.now().UnixNano())
	if (len(data.Rel) > 0 || len(data.Unrel) > 0) && c.inboundFull(sh, len(d)) {
		return // shard full: drop whole, so nothing is acked or delivered
	}

	// The unreliable tail may carry extension frames only and must end in zero
	// padding: core frames belong on the reliable lane, and a truncated or
	// nonzero remainder is a malformed envelope, not something to strip.
	p := protocol.DataHdr
	for _, m := range data.Rel {
		p += protocol.RelHdr + len(m.Body)
	}
	for q := 0; q < len(data.Unrel); {
		f, n, err := protocol.DecodeFrame(data.Unrel[q:])
		if err != nil || f.Opcode < protocol.ExtFirst {
			c.closeSession(s, true)
			return
		}
		q += n
	}
	for _, b := range d[p+len(data.Unrel):] {
		if b != 0 {
			c.closeSession(s, true)
			return
		}
	}
	// Validate whole frames before an out-of-order body is buffered or an
	// in-order one is handed to the engine.
	for _, m := range data.Rel {
		if !validClientBody(m.Body) {
			c.closeSession(s, true)
			return
		}
	}

	pending := c.pending[sock][:0]
	drop, oooTook := false, false
	ep := c.tickEpoch.Load()
	s.mu.Lock()
	if s.rateEpoch != ep {
		s.rateEpoch = ep
		s.rxMsgs, s.rxBytes = 0, 0
	}
	s.rxBytes += uint32(len(d))
	s.ack(data.Ack)
	for _, m := range data.Rel {
		switch {
		case m.Seq < s.recvNext:
			// a resend we already delivered
		case m.Seq == s.recvNext:
			if c.deliver(s, m.Body, &pending) {
				drop = true
			}
			s.recvNext++
			if !drop {
				var took bool
				if drop, took = c.drainOOO(s, &pending); took {
					oooTook = true
				}
			}
		default:
			s.bufferOOO(m.Seq, m.Body)
		}
		if drop {
			break
		}
	}
	if !drop && len(data.Unrel) > 0 {
		drop = c.deliver(s, data.Unrel, &pending)
	}
	if s.rxMsgs > maxMsgsPerTick || s.rxBytes > maxBytesPerTick {
		drop = true
	}
	s.mu.Unlock()

	if !drop {
		for _, f := range pending {
			sh.in.push(EventMessage, f.session, f.opcode, f.payload)
		}
	}
	clear(pending)
	c.pending[sock] = pending[:0]
	if drop {
		c.closeSession(s, true)
		return
	}
	// pending has been copied out, so nothing references oooArena any more:
	// reclaim the bytes of drained bodies now (appending to the arena earlier
	// could not overwrite them, but never compacting would wedge it).
	if oooTook {
		s.mu.Lock()
		s.compactOOO()
		s.mu.Unlock()
	}
}

// validClientBody reports whether body is a run of whole client frames with
// no trailing bytes.
func validClientBody(body []byte) bool {
	for p := 0; p < len(body); {
		_, n, err := protocol.DecodeClientFrame(body[p:])
		if err != nil {
			return false
		}
		p += n
	}
	return true
}

// deliver decodes a message body and records its frames for the inbound arena.
// It reports true when a frame is malformed and the client must go.
func (c *core) deliver(s *session, body []byte, pending *[]pendingFrame) bool {
	for p := 0; p < len(body); {
		f, n, err := protocol.DecodeClientFrame(body[p:])
		if err != nil {
			return true
		}
		*pending = append(*pending, pendingFrame{session: s.id, opcode: f.Opcode, payload: f.Payload})
		s.rxMsgs++
		p += n
	}
	return false
}

// bufferOOO stores a body that arrived ahead of a gap. It is a no-op when the
// seq is already buffered or the fixed bounds are reached, so a hostile or
// badly reordered client can never grow the buffer.
func (s *session) bufferOOO(seq uint32, body []byte) {
	if len(s.ooo) >= maxOOO || len(s.oooArena)+len(body) > maxOOO*protocol.RelMax {
		return
	}
	for i := range s.ooo {
		if s.ooo[i].seq == seq {
			return
		}
	}
	s.ooo = append(s.ooo, oooMsg{seq: seq, off: int32(len(s.oooArena)), n: int32(len(body))})
	s.oooArena = append(s.oooArena, body...)
}

// takeOOO removes the buffered body for seq, shifting the rest left so the
// entries stay in arena-offset order for compactOOO. The returned body still
// points into oooArena; the caller must not compact until it is done with it.
func (s *session) takeOOO(seq uint32) ([]byte, bool) {
	for i := range s.ooo {
		if s.ooo[i].seq != seq {
			continue
		}
		m := s.ooo[i]
		copy(s.ooo[i:], s.ooo[i+1:])
		s.ooo = s.ooo[:len(s.ooo)-1]
		return s.oooArena[m.off : m.off+m.n], true
	}
	return nil, false
}

// compactOOO moves the remaining bodies down to offset 0 and trims the arena.
// Entries are in offset order, so one forward pass is enough. It must only run
// once no pending payload points into the arena any more.
func (s *session) compactOOO() {
	if len(s.ooo) == 0 {
		s.oooArena = s.oooArena[:0]
		return
	}
	live := int32(0)
	for i := range s.ooo {
		m := &s.ooo[i]
		if m.off != live {
			copy(s.oooArena[live:], s.oooArena[m.off:m.off+m.n])
			m.off = live
		}
		live += m.n
	}
	s.oooArena = s.oooArena[:live]
}

// drainOOO delivers every contiguous body after the gap just filled. It
// reports whether the client must be dropped and whether anything was taken
// from the arena.
func (c *core) drainOOO(s *session, pending *[]pendingFrame) (drop, took bool) {
	for {
		b, ok := s.takeOOO(s.recvNext)
		if !ok {
			return drop, took
		}
		took = true
		drop = c.deliver(s, b, pending) || drop
		s.recvNext++
		if drop {
			return drop, took
		}
	}
}

// ack drops every reliable message below upTo and recycles their arena space.
func (s *session) ack(upTo uint32) {
	for s.outHead < len(s.out) && s.out[s.outHead].seq < upTo {
		s.outBytes -= int(s.out[s.outHead].n)
		s.outHead++
	}
	if s.outHead == len(s.out) {
		s.out = s.out[:0]
		s.outHead = 0
		s.arena = s.arena[:0]
		return
	}
	if s.outHead >= 32 && s.outHead*2 >= len(s.out) {
		n := copy(s.out, s.out[s.outHead:])
		s.out = s.out[:n]
		head := int(s.out[0].off)
		copy(s.arena, s.arena[head:])
		s.arena = s.arena[:len(s.arena)-head]
		for i := range s.out {
			s.out[i].off -= int32(head)
		}
		s.outHead = 0
	}
}

func (s *session) queue(body []byte) {
	off := len(s.arena)
	s.arena = append(s.arena, body...)
	s.out = append(s.out, relOut{seq: s.nextSeq, sentTick: neverTick, off: int32(off), n: int32(len(body))})
	s.nextSeq++
	s.outBytes += len(body)
}

// resetScratch drops the packed datagrams once every batch that points into
// them has been sent.
func (c *core) resetScratch(w int) {
	if w >= 0 && w < len(c.scratch) {
		c.scratch[w] = c.scratch[w][:0]
	}
}

// SendTickBatch queues a session's reliable frames, then packs this tick's
// snapshot into datagrams and emits them through the worker's send batch.
func (c *core) SendTickBatch(workerID int, sessionID uint32, tick uint32, rel []byte, unreliable []byte) {
	c.sendTick(workerID, sessionID, tick, rel, unreliable, nil)
}

// SendTickState is SendTickBatch for a pre-packed grid view: the STATE records
// are gathered straight into the packed datagrams, with no intermediate
// snapshot buffer and no second copy.
func (c *core) SendTickState(workerID int, sessionID uint32, tick uint32, rel []byte, state StateView) {
	c.sendTick(workerID, sessionID, tick, rel, nil, &state)
}

func (c *core) sendTick(workerID int, sessionID uint32, tick uint32, rel, unreliable []byte, state *StateView) {
	if workerID < 0 || workerID >= len(c.scratch) {
		return
	}
	// The scratch is kept until FlushWorker so the send iovecs can point into
	// it. If this tick would no longer fit one session, flush the worker's
	// batches now (which also resets the scratch) and keep packing.
	if cap(c.scratch[workerID])-len(c.scratch[workerID]) < maxPackBytes {
		c.flush(workerID)
	}
	s := c.shards[sessionSock(sessionID)].lookup(sessionID)
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.kill.Load() {
		s.mu.Unlock()
		return
	}
	protocol.SplitFrames(rel, s.queue)
	if s.outBytes > MaxBacklog {
		s.mu.Unlock()
		c.closeSession(s, true) // the client stopped acking
		return
	}
	d, starts := c.pack(workerID, s, tick, unreliable, state)
	s.mu.Unlock()

	// The socket path runs without s.mu: a slow sendmmsg must not stall the
	// receive side or the timeout sweep.
	for i := range starts {
		end := len(d)
		if i+1 < len(starts) {
			end = int(starts[i+1])
		}
		c.emit(workerID, s.sock, s.addr, d[starts[i]:end])
	}
}

// zeroPad pads the non-final segments of a tick to DGramMax. It lives at
// package level because it is only ever read; a local copy would clear 1400
// stack bytes on every pack call.
var zeroPad [protocol.DGramMax]byte

// pack writes one session's tick into datagrams. Every datagram of the tick
// shares seg/nseg, with reliable messages first and the unreliable snapshot
// last, exactly as docs/PROTOCOL.md describes. A non-nil state gathers the
// STATE records directly instead of walking an encoded snapshot. It runs under
// s.mu; the caller emits the segments after unlocking.
func (c *core) pack(w int, s *session, tick uint32, unrel []byte, state *StateView) ([]byte, []int32) {
	// Keep the scratch across the tick: emit points its iovecs into it, so it
	// is only reset once the worker flushes (or SendTickBatch reserves room).
	d := c.scratch[w]
	starts := c.segStart[w][:0]
	ack := s.recvNext
	var nrel uint16
	nrelAt := 0
	pad := c.padSegs.Load()

	// Reserve room for the snapshot while leaving room for reliable progress.
	relLimit := maxSegs
	if s.outHead < len(s.out) {
		n := 0
		if state != nil {
			n = packSnapshotState(*state, tick, 0, 0, false, nil, nil)
		} else {
			n = packSnapshot(unrel, 0, 0, false, nil, nil)
		}
		relLimit = max(1, maxSegs-n)
	}

	// room is the free space in the datagram being built, not in the whole
	// scratch buffer, which holds every datagram of the tick.
	room := func() int {
		return protocol.DGramMax - (len(d) - int(starts[len(starts)-1]))
	}
	open := func() {
		if len(starts) > 0 {
			protocol.SetNRel(d, nrelAt, nrel)
			if pad {
				// Equal-size segments: only the final datagram may be short,
				// which is what gso_size = DGramMax needs.
				d = append(d, zeroPad[:protocol.DGramMax-(len(d)-int(starts[len(starts)-1]))]...)
			}
		}
		seg := len(starts)
		starts = append(starts, int32(len(d)))
		d, nrelAt = protocol.AppendDataHeader(d, s.id, ack, tick, s.nextSeq, uint8(seg), 0)
		nrel = 0
	}

	i := s.outHead
	for ; i < len(s.out); i++ {
		m := &s.out[i]
		if m.sentTick != neverTick && tick-m.sentTick < ResendTicks {
			continue
		}
		body := s.arena[int(m.off):int(m.off+m.n)]
		if len(body) > protocol.DGramMax-protocol.DataHdr-protocol.RelHdr {
			m.sentTick = tick // cannot fit any datagram; try again later
			continue
		}
		if len(starts) == 0 || protocol.RelHdr+len(body) > room() {
			if len(starts) == relLimit {
				if relLimit >= maxSegs-1 || !s.hasUnsentInfo(i) {
					break
				}
				// Send introductions ahead of STATE when both lanes cannot fit.
				relLimit = maxSegs - 1
			}
			open()
		}
		d = protocol.AppendRel(d, m.seq, body)
		nrel++
		m.sentTick = tick
		if m.seq+1 > s.sentNext {
			s.sentNext = m.seq + 1
		}
	}

	// STATE must wait if introductions still could not fit.
	deferState := s.hasUnsentInfo(i)

	free := 0
	if len(starts) != 0 {
		free = room()
	}
	if state != nil {
		packSnapshotState(*state, tick, len(starts), free, deferState, open, &d)
	} else {
		packSnapshot(unrel, len(starts), free, deferState, open, func(frame, records []byte) {
			if records == nil {
				d = append(d, frame...)
			} else {
				d = protocol.AppendState(d, binary.LittleEndian.Uint32(frame[3:]), records)
			}
		})
	}

	if len(starts) > 0 {
		protocol.SetNRel(d, nrelAt, nrel)
		nseg := uint8(len(starts))
		for _, st := range starts {
			binary.LittleEndian.PutUint32(d[st+13:], s.sentNext)
			d[st+protocol.NsegAt] = nseg
		}
	}
	c.scratch[w] = d
	c.segStart[w] = starts
	return d, starts
}

func (s *session) hasUnsentInfo(i int) bool {
	for ; i < len(s.out); i++ {
		m := &s.out[i]
		if m.sentTick != neverTick {
			continue
		}
		for p := int(m.off); p+2 < int(m.off+m.n); {
			if s.arena[p+2] == protocol.OpInfo {
				return true
			}
			p += 2 + int(binary.LittleEndian.Uint16(s.arena[p:]))
		}
	}
	return false
}

// packSnapshot uses the same splitting rules for sizing and writing.
func packSnapshot(unrel []byte, segs, room int, deferState bool, open func(), emit func(frame, records []byte)) int {
	const payloadMax = protocol.DGramMax - protocol.DataHdr
	const stateHdr = 9
	const tickEndSize = 21
	for p := 0; p+2 <= len(unrel); {
		n := int(binary.LittleEndian.Uint16(unrel[p:]))
		if n == 0 || p+2+n > len(unrel) {
			break
		}
		f := unrel[p : p+2+n]
		p += 2 + n
		op := f[2]
		if op == protocol.OpState && deferState {
			continue
		}
		// A STATE frame made of whole records is always splittable, so the
		// first one fills the bytes reliable frames leave in the current
		// segment instead of opening a near-empty datagram of its own.
		splittable := op == protocol.OpState &&
			len(f) >= stateHdr && (len(f)-stateHdr)%protocol.StateRecordSize == 0
		recs := f[min(stateHdr, len(f)):]
		need := len(f)
		if splittable {
			need = stateHdr + protocol.StateRecordSize
		}
		for {
			free := room
			if segs == maxSegs && op != protocol.OpTickEnd {
				free -= tickEndSize
			}
			if need > free {
				if segs == maxSegs || need > payloadMax {
					break
				}
				segs++
				room = payloadMax
				if open != nil {
					open()
				}
				continue
			}
			if !splittable {
				if emit != nil {
					emit(f, nil)
				}
				room -= len(f)
				break
			}
			n := min((free-stateHdr)/protocol.StateRecordSize*protocol.StateRecordSize, len(recs))
			if emit != nil {
				emit(f, recs[:n])
			}
			room -= stateHdr + n
			recs = recs[n:]
			if len(recs) == 0 {
				break
			}
		}
	}
	return segs
}

// packSnapshotState is packSnapshot for a pre-packed grid view: with a nil d it
// returns the snapshot's segment count, otherwise it gathers the STATE records
// straight into the packed datagrams. It mirrors packSnapshot's splitting rules
// so both paths emit identical bytes.
func packSnapshotState(st StateView, tick uint32, segs, room int, deferState bool, open func(), d *[]byte) int {
	const payloadMax = protocol.DGramMax - protocol.DataHdr
	const stateHdr = 9
	const tickEndSize = 21

	idx := st.Idx
	if !deferState && len(idx) > 0 {
		// Whole-record STATE frames are splittable: the first fills whatever
		// room reliable frames leave in the current segment.
		for {
			free := room
			if segs == maxSegs {
				free -= tickEndSize
			}
			if stateHdr+protocol.StateRecordSize > free {
				if segs == maxSegs || stateHdr+protocol.StateRecordSize > payloadMax {
					break
				}
				segs++
				room = payloadMax
				if open != nil {
					open()
				}
				continue
			}
			n := min((free-stateHdr)/protocol.StateRecordSize, len(idx))
			if d != nil {
				*d = protocol.AppendStateGrid(*d, tick, st.GridRec, idx[:n])
			}
			room -= stateHdr + n*protocol.StateRecordSize
			idx = idx[n:]
			if len(idx) == 0 {
				break
			}
		}
	}
	if len(st.TickEnd) > 0 {
		for {
			free := room
			if len(st.TickEnd) > free {
				if segs == maxSegs || len(st.TickEnd) > payloadMax {
					break
				}
				segs++
				room = payloadMax
				if open != nil {
					open()
				}
				continue
			}
			if d != nil {
				*d = append(*d, st.TickEnd...)
			}
			break
		}
	}
	return segs
}

// tick sweeps killed and silent sessions and starts a new rate-limit window.
func (c *core) tick(now time.Time) {
	nowN := now.UnixNano()
	// Start a new window; each session clears its counters lazily on the first
	// datagram of the window instead of every session being written here.
	c.tickEpoch.Add(1)
	drop := c.dropBuf[:0]
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		for j := 0; j < len(sh.list); {
			s := sh.list[j]
			killed := s.kill.Load()
			if !killed && nowN-s.lastRx.Load() <= int64(IdleTimeout) {
				j++
				continue
			}
			sh.detach(s) // swap-removes the last entry into j; do not advance
			if sh.peers[s.addr] == s.id {
				delete(sh.peers, s.addr)
			}
			c.releaseAdmission()
			if !killed {
				drop = append(drop, s)
			}
		}
		sh.mu.Unlock()
	}
	for _, s := range drop {
		c.closeSession(s, true)
	}
	clear(drop)
	c.dropBuf = drop[:0]
}

// DropSession removes a session the engine asked to drop and says BYE.
func (c *core) DropSession(sessionID uint32) {
	sh := &c.shards[sessionSock(sessionID)]
	s := sh.lookup(sessionID)
	if s == nil {
		return
	}
	s.kill.Store(true)
	sh.mu.Lock()
	if sh.underLookup(sessionID) == s {
		sh.detach(s)
		if sh.peers[s.addr] == sessionID {
			delete(sh.peers, s.addr)
		}
		c.releaseAdmission()
	}
	sh.mu.Unlock()
	c.sendBye(s)
}

// DrainInbound moves events to dst, shard by shard. The events are valid until
// the next call.
func (c *core) DrainInbound(dst []InboundEvent) []InboundEvent {
	dst = dst[:0]
	for i := range c.shards {
		dst = c.shards[i].in.drain(dst)
	}
	return dst
}
