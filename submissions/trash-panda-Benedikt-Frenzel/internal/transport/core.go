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
)

// inbound is the receive arena: the receive goroutines copy frame payloads
// here once, DrainInbound hands them to the engine, and the arena is reused
// two ticks later. Two arenas alternate so the events just returned stay
// intact until the engine has consumed them.
type inbound struct {
	mu     sync.Mutex
	events []InboundEvent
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

func (in *inbound) drain(dst []InboundEvent) []InboundEvent {
	in.mu.Lock()
	dst = append(dst[:0], in.events...)
	in.events = in.events[:0]
	in.write ^= 1
	in.arenas[in.write] = in.arenas[in.write][:0]
	in.mu.Unlock()
	return dst
}

// relOut is one reliable message waiting for its ack. body is
// arena[off:off+n] so the queue is a handful of small headers.
type relOut struct {
	seq      uint32
	sentTick uint32
	off      int32
	n        int32
}

type session struct {
	id    uint32
	addr  Addr
	sock  int
	nonce uint64

	lastRx atomic.Int64
	kill   atomic.Bool

	mu       sync.Mutex
	recvNext uint32
	ooo      map[uint32][]byte
	nextSeq  uint32
	out      []relOut
	outHead  int
	outBytes int
	arena    []byte
}

// core is the transport-independent session layer: handshake, lanes,
// reassembly, resend and timeout. Adapters supply the clock, the immediate
// send path (handshake replies, BYE) and the batched tick send path.
type core struct {
	mu       sync.RWMutex
	sessions map[uint32]*session
	peers    map[Addr]uint32
	nextID   atomic.Uint32
	secret   [32]byte
	now      func() time.Time
	send     func(sock int, to Addr, d []byte)
	emit     func(worker, sock int, to Addr, d []byte)
	in       inbound

	// Per fan-out worker packing scratch; a worker is one goroutine at a time.
	scratch  [][]byte
	segStart [][]int32

	// Per socket decode scratch; a socket has one receive goroutine.
	relScratch [][]protocol.Rel

	dropBuf []*session
}

func newCore(workers, sockets int, now func() time.Time, send func(int, Addr, []byte), emit func(int, int, Addr, []byte)) *core {
	c := &core{
		sessions: make(map[uint32]*session),
		peers:    make(map[Addr]uint32),
		secret:   newSecret(),
		now:      now,
		send:     send,
		emit:     emit,
	}
	c.scratch = make([][]byte, workers)
	c.segStart = make([][]int32, workers)
	for i := range c.scratch {
		c.scratch[i] = make([]byte, 0, 8*protocol.DGramMax)
		c.segStart[i] = make([]int32, 0, 16)
	}
	c.relScratch = make([][]protocol.Rel, sockets)
	for i := range c.relScratch {
		c.relScratch[i] = make([]protocol.Rel, 0, 32)
	}
	c.dropBuf = make([]*session, 0, 64)
	c.in.arenas[0] = make([]byte, 0, arenaCap)
	c.in.arenas[1] = make([]byte, 0, arenaCap)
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
	c.mu.RLock()
	n := len(c.sessions)
	c.mu.RUnlock()
	return n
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
		var out [17]byte
		out[0] = protocol.KindChallenge
		binary.LittleEndian.PutUint64(out[1:], nonce)
		binary.LittleEndian.PutUint64(out[9:], c.cookie(from, nonce, c.epoch()))
		c.send(sock, from, out[:])
	case protocol.KindConnect:
		c.onConnect(sock, from, d)
	case protocol.KindData:
		c.onData(sock, from, d)
	case protocol.KindBye:
		id, err := protocol.DecodeBye(d)
		if err != nil {
			return
		}
		c.mu.RLock()
		s := c.sessions[id]
		c.mu.RUnlock()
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

	c.mu.Lock()
	var old *session
	if id, ok := c.peers[from]; ok {
		if s := c.sessions[id]; s != nil && !s.kill.Load() && s.nonce == nonce {
			c.mu.Unlock()
			c.sendAccept(s) // our ACCEPT was lost: say it again
			return
		}
		old = c.sessions[id]
		delete(c.sessions, id)
		delete(c.peers, from)
	}
	id := c.nextID.Add(1)
	s := &session{id: id, addr: from, sock: sock, nonce: nonce, nextSeq: 1, recvNext: 1}
	s.lastRx.Store(c.now().UnixNano())
	c.sessions[id] = s
	c.peers[from] = id
	c.mu.Unlock()

	if old != nil {
		c.closeSession(old, false) // a new connection from the same address
	}
	c.in.push(EventConnect, id, 0, nil)
	c.sendAccept(s)
}

func (c *core) sendAccept(s *session) {
	var out [13]byte
	out[0] = protocol.KindAccept
	binary.LittleEndian.PutUint64(out[1:], s.nonce)
	binary.LittleEndian.PutUint32(out[9:], s.id)
	c.send(s.sock, s.addr, out[:])
}

func (c *core) sendBye(s *session) {
	var out [5]byte
	out[0] = protocol.KindBye
	binary.LittleEndian.PutUint32(out[1:], s.id)
	c.send(s.sock, s.addr, out[:])
}

// closeSession ends a session exactly once (the CAS decides who reports it)
// and tells the engine.
func (c *core) closeSession(s *session, bye bool) {
	if !s.kill.CompareAndSwap(false, true) {
		return
	}
	if bye {
		c.sendBye(s)
	}
	c.in.push(EventDisconnect, s.id, 0, nil)
}

func (c *core) onData(sock int, from Addr, d []byte) {
	data, err := protocol.DecodeData(d, c.relScratch[sock])
	if err != nil {
		return
	}
	c.mu.RLock()
	s := c.sessions[data.Session]
	c.mu.RUnlock()
	if s == nil || s.addr != from || s.kill.Load() {
		return
	}
	s.lastRx.Store(c.now().UnixNano())

	drop := false
	s.mu.Lock()
	s.ack(data.Ack)
	for _, m := range data.Rel {
		switch {
		case m.Seq < s.recvNext:
			// a resend we already delivered
		case m.Seq == s.recvNext:
			drop = c.deliver(s, m.Body) || drop
			s.recvNext++
			drop = c.drainOOO(s) || drop
		default:
			if s.ooo == nil {
				s.ooo = make(map[uint32][]byte)
			}
			if len(s.ooo) < maxOOO {
				if _, ok := s.ooo[m.Seq]; !ok {
					s.ooo[m.Seq] = append([]byte(nil), m.Body...)
				}
			}
		}
	}
	s.mu.Unlock()
	if !drop && len(data.Unrel) > 0 {
		drop = c.deliver(s, data.Unrel)
	}
	if drop {
		c.closeSession(s, true)
	}
}

// deliver decodes a reliable message body and pushes its frames to the
// engine. It reports true when a frame is malformed and the client must go.
func (c *core) deliver(s *session, body []byte) bool {
	for p := 0; p < len(body); {
		f, n, err := protocol.DecodeClientFrame(body[p:])
		if err != nil {
			return true
		}
		c.in.push(EventMessage, s.id, f.Opcode, f.Payload)
		p += n
	}
	return false
}

func (c *core) drainOOO(s *session) bool {
	drop := false
	for {
		b, ok := s.ooo[s.recvNext]
		if !ok {
			if len(s.ooo) == 0 {
				s.ooo = nil
			}
			return drop
		}
		delete(s.ooo, s.recvNext)
		drop = c.deliver(s, b) || drop
		s.recvNext++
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

// queueFrames splits a run of whole frames at REL_MAX boundaries and queues
// each chunk. It mirrors protocol.SplitFrames but without its callback, which
// would allocate on the hot path.
func (s *session) queueFrames(buf []byte) {
	start, p := 0, 0
	for p+2 <= len(buf) {
		n := 2 + int(binary.LittleEndian.Uint16(buf[p:]))
		if p+n > len(buf) {
			break
		}
		if p+n-start > protocol.RelMax && p > start {
			s.queue(buf[start:p])
			start = p
		}
		p += n
	}
	if p > start {
		s.queue(buf[start:p])
	}
}

// SendTickBatch queues a session's reliable frames, then packs this tick's
// snapshot into datagrams and emits them through the worker's send batch.
func (c *core) SendTickBatch(workerID int, sessionID uint32, tick uint32, relFrames [][]byte, unreliable []byte) {
	if workerID < 0 || workerID >= len(c.scratch) {
		return
	}
	c.mu.RLock()
	s := c.sessions[sessionID]
	c.mu.RUnlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.kill.Load() {
		s.mu.Unlock()
		return
	}
	for _, f := range relFrames {
		s.queueFrames(f)
	}
	if s.outBytes > MaxBacklog {
		s.mu.Unlock()
		c.closeSession(s, true) // the client stopped acking
		return
	}
	c.pack(workerID, s, tick, unreliable)
	s.mu.Unlock()
}

// pack writes one session's tick into datagrams. Every datagram of the tick
// shares seg/nseg, with reliable messages first and the unreliable snapshot
// last, exactly as docs/PROTOCOL.md describes.
func (c *core) pack(w int, s *session, tick uint32, unrel []byte) {
	d := c.scratch[w][:0]
	starts := c.segStart[w][:0]
	ack := s.recvNext
	relNext := s.nextSeq
	var nrel uint16
	nrelAt := 0

	open := func() {
		if len(starts) > 0 {
			protocol.SetNRel(d, nrelAt, nrel)
		}
		seg := len(starts)
		starts = append(starts, int32(len(d)))
		d, nrelAt = protocol.AppendDataHeader(d, s.id, ack, tick, relNext, uint8(seg), 0)
		nrel = 0
	}

	for i := s.outHead; i < len(s.out); i++ {
		m := &s.out[i]
		if m.sentTick != neverTick && tick-m.sentTick < ResendTicks {
			continue
		}
		body := s.arena[int(m.off):int(m.off+m.n)]
		if len(body) > protocol.DGramMax-protocol.DataHdr-protocol.RelHdr {
			m.sentTick = tick // cannot fit any datagram; try again later
			continue
		}
		if len(starts) == 0 {
			open()
		} else if nrel > 0 && len(d)+protocol.RelHdr+len(body) > protocol.DGramMax {
			open()
		}
		d = protocol.AppendRel(d, m.seq, body)
		nrel++
		m.sentTick = tick
	}

	for p := 0; p+2 <= len(unrel); {
		n := int(binary.LittleEndian.Uint16(unrel[p:]))
		if n == 0 || p+2+n > len(unrel) {
			break
		}
		f := unrel[p : p+2+n]
		p += 2 + n
		if len(starts) == 0 {
			open()
		}
		if len(f) <= protocol.DGramMax-len(d) {
			d = append(d, f...)
			continue
		}
		if f[2] == protocol.OpState && len(f) >= 9 && (len(f)-9)%protocol.StateRecordSize == 0 {
			// Split a STATE frame by records so it fills every datagram.
			recs := f[9:]
			for len(recs) >= protocol.StateRecordSize {
				if protocol.DGramMax-len(d) < 9+protocol.StateRecordSize {
					open()
				}
				k := (protocol.DGramMax - len(d) - 9) / protocol.StateRecordSize
				if k > len(recs)/protocol.StateRecordSize {
					k = len(recs) / protocol.StateRecordSize
				}
				body := 1 + 4 + 2 + k*protocol.StateRecordSize
				d = append(d, byte(body), byte(body>>8), protocol.OpState)
				d = append(d, f[3:7]...)
				d = append(d, byte(k), byte(k>>8))
				d = append(d, recs[:k*protocol.StateRecordSize]...)
				recs = recs[k*protocol.StateRecordSize:]
			}
			continue
		}
		if len(d) > int(starts[len(starts)-1])+protocol.DataHdr {
			open()
		}
		if len(f) <= protocol.DGramMax-len(d) {
			d = append(d, f...)
		}
	}

	if len(starts) > 0 {
		protocol.SetNRel(d, nrelAt, nrel)
		nseg := uint8(len(starts))
		for _, st := range starts {
			d[st+protocol.NsegAt] = nseg
		}
		for i := range starts {
			end := len(d)
			if i+1 < len(starts) {
				end = int(starts[i+1])
			}
			c.emit(w, s.sock, s.addr, d[starts[i]:end])
		}
	}
	c.scratch[w] = d
	c.segStart[w] = starts
}

// tick sweeps killed and silent sessions. Silent ones get a BYE.
func (c *core) tick(now time.Time) {
	nowN := now.UnixNano()
	drop := c.dropBuf[:0]
	c.mu.RLock()
	for _, s := range c.sessions {
		if s.kill.Load() || nowN-s.lastRx.Load() > int64(IdleTimeout) {
			drop = append(drop, s)
		}
	}
	c.mu.RUnlock()

	for _, s := range drop {
		c.mu.Lock()
		if c.sessions[s.id] == s {
			delete(c.sessions, s.id)
			if c.peers[s.addr] == s.id {
				delete(c.peers, s.addr)
			}
		}
		c.mu.Unlock()
		if nowN-s.lastRx.Load() > int64(IdleTimeout) {
			c.closeSession(s, true)
		}
	}
	c.dropBuf = drop[:0]
}

// DropSession removes a session the engine asked to drop and says BYE.
func (c *core) DropSession(sessionID uint32) {
	c.mu.RLock()
	s := c.sessions[sessionID]
	c.mu.RUnlock()
	if s == nil {
		return
	}
	s.kill.Store(true)
	c.mu.Lock()
	if c.sessions[sessionID] == s {
		delete(c.sessions, sessionID)
		if c.peers[s.addr] == sessionID {
			delete(c.peers, s.addr)
		}
	}
	c.mu.Unlock()
	c.sendBye(s)
}

// DrainInbound moves events to dst. The events are valid until the next call.
func (c *core) DrainInbound(dst []InboundEvent) []InboundEvent {
	return c.in.drain(dst)
}
