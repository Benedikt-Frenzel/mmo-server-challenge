package transport

import (
	"bytes"
	"fmt"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"trash-panda/internal/protocol"
)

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

func hasEvent(evs []InboundEvent, kind EventKind) bool {
	for i := range evs {
		if evs[i].Kind == kind {
			return true
		}
	}
	return false
}

func TestHandshake(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 7)

	// HELLO is stateless: a CHALLENGE, no session.
	c.hello(t)
	if n := a.sessionCount(); n != 0 {
		t.Fatalf("HELLO created %d sessions, want 0", n)
	}

	// A tampered cookie is rejected silently.
	c.inject(protocol.AppendConnect(nil, c.nonce, c.cookie^1))
	if sent := a.TakeSent(nil); len(sent) != 0 {
		t.Fatalf("tampered CONNECT got %d replies", len(sent))
	}
	if n := a.sessionCount(); n != 0 {
		t.Fatalf("tampered CONNECT created %d sessions", n)
	}

	// The cookie is bound to the client address.
	a.Inject(0, addrB, protocol.AppendConnect(nil, c.nonce, c.cookie))
	if sent := a.TakeSent(nil); len(sent) != 0 {
		t.Fatalf("CONNECT from another address got %d replies", len(sent))
	}

	// The valid flow creates one session.
	c.connect(t)
	if n := a.sessionCount(); n != 1 {
		t.Fatalf("CONNECT created %d sessions, want 1", n)
	}

	// A duplicate CONNECT (lost ACCEPT) repeats ACCEPT for the same session.
	id := c.session
	c.connect(t)
	if c.session != id {
		t.Fatalf("duplicate CONNECT made session %d, want %d", c.session, id)
	}
	if n := a.sessionCount(); n != 1 {
		t.Fatalf("duplicate CONNECT made %d sessions, want 1", n)
	}
}

func TestHandshakeCookieEpoch(t *testing.T) {
	a := NewInMemoryAdapter(1)
	t0 := time.Unix(1_000_000, 0)
	a.Tick(t0)
	c := newTestClient(a, addrA, 1)
	c.hello(t)

	// One epoch later the previous epoch's cookie is still valid.
	a.Tick(t0.Add(11 * time.Second))
	c.connect(t)

	// Three epochs later it is not.
	c2 := newTestClient(a, addrB, 2)
	a.Tick(t0.Add(12 * time.Second))
	c2.hello(t)
	a.Tick(t0.Add(12*time.Second + 25*time.Second))
	a.TakeSent(nil) // drop the idle-timeout BYE of the first session
	c2.inject(protocol.AppendConnect(nil, c2.nonce, c2.cookie))
	if sent := a.TakeSent(nil); len(sent) != 0 {
		t.Fatalf("stale CONNECT got %d replies", len(sent))
	}
}

func TestReliableResendAndAck(t *testing.T) {
	a := NewInMemoryAdapter(1)
	t0 := time.Unix(1_000_000, 0)
	a.Tick(t0)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)

	welcome := protocol.AppendWelcome(nil, 1, 0, 0, 0, "bob")
	a.SendTickBatch(0, c.session, 1, welcome, nil)
	sent := takeOwned(a)
	if len(sent) != 1 {
		t.Fatalf("tick 1 sent %d datagrams, want 1", len(sent))
	}
	d := decodeData(t, sent[0])
	if d.Tick != 1 || d.Ack != 1 || d.RelNext != 2 || d.Seg != 0 || d.NSeg != 1 {
		t.Fatalf("tick 1 header = %+v", d)
	}
	if len(d.Rel) != 1 || d.Rel[0].Seq != 1 || string(d.Rel[0].Body) != string(welcome) {
		t.Fatalf("tick 1 rel = %+v", d.Rel)
	}

	// Not yet due after 4 ticks.
	a.SendTickBatch(0, c.session, 5, nil, nil)
	if sent := takeOwned(a); len(sent) != 0 {
		t.Fatalf("tick 5 sent %d datagrams before the resend deadline", len(sent))
	}
	// Due after 5 ticks: same seq.
	a.SendTickBatch(0, c.session, 6, nil, nil)
	sent = takeOwned(a)
	if len(sent) != 1 {
		t.Fatalf("tick 6 sent %d datagrams, want 1 resend", len(sent))
	}
	d = decodeData(t, sent[0])
	if len(d.Rel) != 1 || d.Rel[0].Seq != 1 {
		t.Fatalf("tick 6 rel = %+v", d.Rel)
	}

	// The client acks seq 1; the queue is empty and nothing is resent.
	c.recvNext = 2
	c.ack(t)
	a.SendTickBatch(0, c.session, 7, nil, nil)
	if sent := takeOwned(a); len(sent) != 0 {
		t.Fatalf("acked session sent %d datagrams", len(sent))
	}
}

func TestReliableOutOfOrder(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)

	frameA := protocol.AppendMove(nil, 1, 1, 0)
	frameB := protocol.AppendMove(nil, 2, 0, 1)
	a.DrainInbound(nil) // the CONNECT event
	// seq 2 arrives first: held back.
	c.sendData(t, 1, []uint32{2}, [][]byte{frameB}, nil)
	if evs := a.DrainInbound(nil); len(evs) != 0 {
		t.Fatalf("out-of-order message delivered %d events", len(evs))
	}
	// seq 1 arrives: both are delivered in order.
	c.sendData(t, 1, []uint32{1}, [][]byte{frameA}, nil)
	evs := a.DrainInbound(nil)
	if len(evs) != 2 {
		t.Fatalf("delivered %d events, want 2", len(evs))
	}
	for i, wantSeq := range []uint32{1, 2} {
		if evs[i].Kind != EventMessage || evs[i].Opcode != protocol.OpMove {
			t.Fatalf("event %d = %+v", i, evs[i])
		}
		if got := uint32(evs[i].Payload[0]) | uint32(evs[i].Payload[1])<<8; got != wantSeq {
			t.Fatalf("event %d seq = %d, want %d", i, got, wantSeq)
		}
	}
	// A duplicate is ignored.
	c.sendData(t, 1, []uint32{1}, [][]byte{frameA}, nil)
	if evs := a.DrainInbound(nil); len(evs) != 0 {
		t.Fatalf("duplicate delivered %d events", len(evs))
	}
}

// TestOutOfOrderBounded checks that a huge gap can neither grow the ooo
// buffer past maxOOO entries nor lose the in-order prefix once it closes.
func TestOutOfOrderBounded(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)
	a.DrainInbound(nil)

	frame := func(seq uint32) []byte { return protocol.AppendMove(nil, seq, 1, 0) }
	for seq := uint32(2); seq <= 101; seq++ { // 100 bodies ahead of the missing seq 1
		c.sendData(t, 1, []uint32{seq}, [][]byte{frame(seq)}, nil)
	}
	sh := &a.shards[sessionSock(c.session)]
	s := sh.lookup(c.session)
	s.mu.Lock()
	held, arena := len(s.ooo), cap(s.oooArena)
	s.mu.Unlock()
	if held != maxOOO {
		t.Fatalf("held %d out-of-order bodies, want the %d cap", held, maxOOO)
	}
	if arena > maxOOO*protocol.RelMax {
		t.Fatalf("ooo arena cap %d exceeds the %d bound", arena, maxOOO*protocol.RelMax)
	}

	// seq 1 closes the gap: it and the held run 2..maxOOO+1 arrive in order.
	c.sendData(t, 1, []uint32{1}, [][]byte{frame(1)}, nil)
	if evs := a.DrainInbound(nil); len(evs) != maxOOO+1 {
		t.Fatalf("delivered %d events after the gap closed, want %d", len(evs), maxOOO+1)
	}
}

// TestOutOfOrderArenaNotOverwritten: a body handed to pending by drainOOO must
// survive a later out-of-order body buffered from the same datagram.
func TestOutOfOrderArenaNotOverwritten(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)
	a.DrainInbound(nil)

	p2 := protocol.AppendMove(nil, 2, 1, 0)
	p1 := protocol.AppendMove(nil, 1, 1, 0)
	p4 := protocol.AppendMove(nil, 4, 1, 0)
	c.sendData(t, 1, []uint32{2}, [][]byte{p2}, nil)
	// One datagram: seq 1 closes the gap and hands seq 2 to pending, then
	// seq 4 is buffered. Its bytes must not land on seq 2's.
	c.sendData(t, 1, []uint32{1, 4}, [][]byte{p1, p4}, nil)

	evs := a.DrainInbound(nil)
	if len(evs) != 2 {
		t.Fatalf("delivered %d events, want 2", len(evs))
	}
	if !bytes.Equal(evs[1].Payload, p2[3:]) { // p2 without its u16 len + opcode
		t.Fatalf("seq 2 payload = %x, want %x (overwritten by seq 4)", evs[1].Payload, p2[3:])
	}
}

// TestOutOfOrderArenaCompacts keeps one far-future message buffered while many
// short gaps open and close: the arena must be reclaimed each time instead of
// wedging at its bound and silently refusing new bodies.
func TestOutOfOrderArenaCompacts(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)
	a.DrainInbound(nil)

	body := protocol.AppendMove(nil, 0, 1, 0)
	const future = uint32(40000)
	c.sendData(t, 1, []uint32{future}, [][]byte{body}, nil)

	sh := &a.shards[sessionSock(c.session)]
	s := sh.lookup(c.session)

	seq := uint32(1)
	// Enough closed gaps to cross maxOOO*RelMax bytes if nothing is reclaimed.
	for i := 0; i < maxOOO*protocol.RelMax/len(body)+10; i++ {
		c.sendData(t, 1, []uint32{seq + 1}, [][]byte{body}, nil)
		c.sendData(t, 1, []uint32{seq}, [][]byte{body}, nil)
		a.DrainInbound(nil)
		// The per-tick message budget resets on Tick, not on DrainInbound.
		a.Tick(time.Unix(0, 0))
		seq += 2
	}

	s.mu.Lock()
	held, arena, head := len(s.ooo), len(s.oooArena), s.ooo[0].seq
	s.mu.Unlock()
	if held != 1 || head != future {
		t.Fatalf("held %d bodies (first seq %d), want just the future seq %d", held, head, future)
	}
	if arena > 2*len(body) {
		t.Fatalf("ooo arena = %d bytes after %d closed gaps, want it compacted near %d", arena, seq/2, len(body))
	}
	// Still accepting bodies: the arena is not wedged.
	c.sendData(t, 1, []uint32{seq + 1}, [][]byte{body}, nil)
	s.mu.Lock()
	held = len(s.ooo)
	s.mu.Unlock()
	if held != 2 {
		t.Fatalf("held %d bodies after one more gap, want 2 (arena wedged)", held)
	}
}

func TestRelNextNeverDrops(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)
	a.DrainInbound(nil)

	frame := func(id uint32) []byte { return protocol.AppendWelcome(nil, id, 0, 0, 0, "bob") }
	send := func(tick uint32, frames ...[]byte) protocol.Data {
		t.Helper()
		var rel []byte
		for _, f := range frames {
			rel = append(rel, f...)
		}
		tickEnd := protocol.AppendTickEnd(nil, tick, 0, 0, 0, 0, 0)
		a.SendTickBatch(0, c.session, tick, rel, tickEnd)
		sent := takeOwned(a)
		if len(sent) == 0 {
			t.Fatalf("tick %d sent nothing", tick)
		}
		return decodeData(t, sent[0])
	}

	if got := send(1, frame(1)).RelNext; got != 2 {
		t.Fatalf("tick 1 rel_next = %d, want 2", got)
	}
	// A quiet tick with the message unacked must not move rel_next back.
	if got := send(2).RelNext; got != 2 {
		t.Fatalf("quiet tick rel_next = %d, want 2", got)
	}
	send(2, frame(2))
	send(3, frame(3))
	// Only seq 1 is due again: the partial resend must keep advertising 4.
	data := send(6)
	if data.RelNext != 4 {
		t.Fatalf("partial resend rel_next = %d, want 4", data.RelNext)
	}
	if len(data.Rel) != 1 || data.Rel[0].Seq != 1 {
		t.Fatalf("partial resend rel = %+v, want just seq 1", data.Rel)
	}
}

func TestBacklogDrop(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)

	big := protocol.AppendFrame(nil, protocol.ExtShopBuy, make([]byte, 1290))
	var evs []InboundEvent
	dropped := false
	for i := 0; i < 450 && !dropped; i++ {
		a.SendTickBatch(0, c.session, uint32(i+1), big, nil)
		evs = a.DrainInbound(evs[:0])
		dropped = hasEvent(evs, EventDisconnect)
	}
	if !dropped {
		t.Fatal("512 KB unacked backlog did not disconnect the session")
	}
	// Further sends are ignored.
	a.SendTickBatch(0, c.session, 999, big, nil)
}

func TestIdleTimeout(t *testing.T) {
	a := NewInMemoryAdapter(1)
	t0 := time.Unix(1_000_000, 0)
	a.Tick(t0)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)

	a.Tick(t0.Add(IdleTimeout))
	if evs := a.DrainInbound(nil); hasEvent(evs, EventDisconnect) {
		t.Fatalf("disconnected at exactly %v", IdleTimeout)
	}
	a.Tick(t0.Add(IdleTimeout + time.Nanosecond))
	evs := a.DrainInbound(nil)
	if !hasEvent(evs, EventDisconnect) {
		t.Fatal("no disconnect after the idle timeout")
	}
	if n := a.sessionCount(); n != 0 {
		t.Fatalf("%d sessions left after the timeout", n)
	}
	sent := takeOwned(a)
	if len(sent) != 1 {
		t.Fatalf("timeout sent %d datagrams, want 1 BYE", len(sent))
	}
	if _, err := protocol.DecodeBye(sent[0]); err != nil {
		t.Fatalf("timeout reply: %v", err)
	}
}

func TestBye(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)

	c.bye(t)
	evs := a.DrainInbound(nil)
	if !hasEvent(evs, EventDisconnect) {
		t.Fatal("BYE did not disconnect")
	}
	if sent := takeOwned(a); len(sent) != 0 {
		t.Fatalf("BYE got %d replies", len(sent))
	}
	a.Tick(time.Unix(1_000_000, 0))
	if n := a.sessionCount(); n != 0 {
		t.Fatalf("%d sessions left after BYE", n)
	}
}

func TestMalformedCoreFrameDrops(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)

	bad := []byte{1, 0, 0x05} // unknown core opcode
	c.sendData(t, 1, []uint32{1}, [][]byte{bad}, nil)
	evs := a.DrainInbound(nil)
	if !hasEvent(evs, EventDisconnect) {
		t.Fatal("malformed core frame did not disconnect")
	}
	sent := takeOwned(a)
	found := false
	for _, d := range sent {
		if _, err := protocol.DecodeBye(d); err == nil {
			found = true
		}
	}
	if !found {
		t.Fatal("malformed core frame: no BYE sent")
	}
}

func TestAdmissionCap(t *testing.T) {
	a := NewInMemoryAdapter(1)
	a.SetMaxSessions(1)
	t0 := time.Unix(1_000_000, 0)
	a.Tick(t0)

	c1 := newTestClient(a, addrA, 1)
	c1.hello(t)
	c1.connect(t)

	c2 := newTestClient(a, addrB, 2)
	c2.hello(t)
	c2.inject(protocol.AppendConnect(nil, c2.nonce, c2.cookie))
	if sent := a.TakeSent(nil); len(sent) != 0 {
		t.Fatalf("CONNECT over the cap got %d replies, want none", len(sent))
	}
	if n := a.sessionCount(); n != 1 {
		t.Fatalf("%d sessions over a cap of 1", n)
	}

	// A slot freed by a disconnect admits the waiting client.
	c1.bye(t)
	a.Tick(t0.Add(50 * time.Millisecond)) // sweeps the killed session
	c2.connect(t)
	if n := a.sessionCount(); n != 1 {
		t.Fatalf("%d sessions after the slot was freed, want 1", n)
	}
}

func TestInboundShardOverflowDropsWithoutAck(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)
	a.DrainInbound(nil)

	body := protocol.AppendFrame(nil, protocol.ExtChat, make([]byte, 100))
	a.core.inBytesMax = 64
	c.sendData(t, 1, []uint32{1}, [][]byte{body}, nil)
	if evs := a.DrainInbound(nil); len(evs) != 0 {
		t.Fatalf("overflowing datagram delivered %d events", len(evs))
	}

	// The reliable seq was not acked: with room again the resend is still
	// fresh and is delivered.
	a.core.inBytesMax = inBytesMax
	c.sendData(t, 1, []uint32{1}, [][]byte{body}, nil)
	evs := a.DrainInbound(nil)
	if len(evs) != 1 || evs[0].Kind != EventMessage || evs[0].Opcode != protocol.ExtChat {
		t.Fatalf("resend after overflow = %+v, want the CHAT message", evs)
	}
}

func TestClientDataUnrelTailValidation(t *testing.T) {
	bad := map[string][]byte{
		"core frame":          protocol.AppendMove(nil, 1, 1, 0),
		"incomplete":          {0x20, 0x00, protocol.ExtChat},
		"garbage after frame": append(protocol.AppendEmote(nil, 1), 1, 2),
	}
	for name, tail := range bad {
		t.Run(name, func(t *testing.T) {
			a := NewInMemoryAdapter(1)
			c := newTestClient(a, addrA, 1)
			c.hello(t)
			c.connect(t)
			a.DrainInbound(nil)
			c.sendData(t, 1, nil, nil, tail)
			if evs := a.DrainInbound(nil); !hasEvent(evs, EventDisconnect) {
				t.Fatalf("bad unreliable tail did not disconnect: %+v", evs)
			}
		})
	}
	t.Run("extension with padding", func(t *testing.T) {
		a := NewInMemoryAdapter(1)
		c := newTestClient(a, addrA, 1)
		c.hello(t)
		c.connect(t)
		a.DrainInbound(nil)
		c.sendData(t, 1, nil, nil, append(protocol.AppendEmote(nil, 1), 0, 0, 0))
		evs := a.DrainInbound(nil)
		if len(evs) != 1 || evs[0].Kind != EventMessage || evs[0].Opcode != protocol.ExtEmote {
			t.Fatalf("padded extension tail = %+v, want the EMOTE message", evs)
		}
	})
}

func TestMalformedReliableBodyDrops(t *testing.T) {
	cases := map[string][]byte{
		"truncated frame": {10, 0, protocol.OpMove, 1},
		"trailing bytes":  append(protocol.AppendMove(nil, 1, 1, 0), 0xFF, 0),
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			a := NewInMemoryAdapter(1)
			c := newTestClient(a, addrA, 1)
			c.hello(t)
			c.connect(t)
			a.DrainInbound(nil)
			// seq 2 arrives out of order: it must be validated before buffering.
			c.sendData(t, 1, []uint32{2}, [][]byte{bad}, nil)
			if evs := a.DrainInbound(nil); !hasEvent(evs, EventDisconnect) {
				t.Fatalf("malformed reliable body did not disconnect: %+v", evs)
			}
		})
	}
}

func TestZeroPadding(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)

	ext := protocol.AppendSplatThrow(nil, 1, 2, 3)
	a.DrainInbound(nil) // the CONNECT event
	c.sendData(t, 1, nil, nil, append(ext, 0, 0, 0, 0))
	evs := a.DrainInbound(nil)
	if len(evs) != 1 || evs[0].Kind != EventMessage || evs[0].Opcode != protocol.ExtSplatThrow {
		t.Fatalf("events = %+v", evs)
	}
	if len(evs[0].Payload) != 3 {
		t.Fatalf("payload = %x, want 3 bytes (padding stripped)", evs[0].Payload)
	}
}

type evSummary struct {
	Kind    EventKind
	Session uint32
	Opcode  uint8
	Payload string
}

// scriptedRun replays a fixed multi-tick scenario and returns everything an
// observer could see.
func scriptedRun(t *testing.T) ([]evSummary, [][]byte) {
	t.Helper()
	a := NewInMemoryAdapter(2)
	t0 := time.Unix(1_000_000, 0)
	a.Tick(t0)
	c := newTestClient(a, addrA, 42)
	c.hello(t)
	c.connect(t)

	c.send(t, protocol.AppendMove(nil, 1, 0.5, -0.5), protocol.AppendUse(nil, 1))
	var evs []InboundEvent
	evs = a.DrainInbound(evs)

	var sent [][]byte
	welcome := protocol.AppendWelcome(nil, 1, 0, 0, 0, "bob")
	state := protocol.AppendState(nil, 1, protocol.AppendStateRecord(nil, 1, 1, 2, 0))
	tickEnd := protocol.AppendTickEnd(nil, 1, 1, 1, 2, 0, 0)
	a.SendTickBatch(0, c.session, 1, welcome, append(state, tickEnd...))
	sent = append(sent, takeOwned(a)...)
	a.SendTickBatch(0, c.session, 6, nil, tickEnd)
	sent = append(sent, takeOwned(a)...)
	a.SendTickBatch(1, c.session, 7, protocol.AppendInfo(nil, 1, "bob"), nil)
	sent = append(sent, takeOwned(a)...)
	evs = a.DrainInbound(evs)

	out := make([]evSummary, len(evs))
	for i, e := range evs {
		out[i] = evSummary{Kind: e.Kind, Session: e.Session, Opcode: e.Opcode, Payload: string(e.Payload)}
	}
	return out, sent
}

func TestInMemoryDeterministic(t *testing.T) {
	ev1, sent1 := scriptedRun(t)
	ev2, sent2 := scriptedRun(t)
	if !reflect.DeepEqual(ev1, ev2) {
		t.Fatalf("events differ between runs:\n%+v\n%+v", ev1, ev2)
	}
	if !reflect.DeepEqual(sent1, sent2) {
		t.Fatalf("datagrams differ between runs (%d vs %d)", len(sent1), len(sent2))
	}
}

func TestDrainInboundResetsDst(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)

	evs := a.DrainInbound(nil)
	if len(evs) == 0 {
		t.Fatal("no connect event to drain")
	}
	a.Tick(time.Unix(0, 0)) // idle tick: nothing new arrives
	if evs = a.DrainInbound(evs); len(evs) != 0 {
		t.Fatalf("idle drain kept %d stale events", len(evs))
	}
}

// TestGSOSegmentPadding checks the equal-size segments UDP_SEGMENT needs: with
// GSO every non-final datagram of a multi-datagram tick is exactly DGramMax,
// while InMemory keeps the natural (unpadded) sizes.
func TestGSOSegmentPadding(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)
	a.DrainInbound(nil)

	var recs []byte
	for i := 0; i < 250; i++ {
		recs = protocol.AppendStateRecord(recs, uint32(i+1), float32(i), float32(i), 0)
	}
	unrel := protocol.AppendState(nil, 5, recs)
	unrel = protocol.AppendTickEnd(unrel, 5, 0, 0, 0, 0, 0)

	a.SendTickBatch(0, c.session, 5, nil, unrel)
	sent := takeOwned(a)
	if len(sent) < 3 {
		t.Fatalf("snapshot took %d datagrams, want at least 3", len(sent))
	}
	for i := 0; i < len(sent)-1; i++ {
		if len(sent[i]) >= protocol.DGramMax {
			t.Fatalf("datagram %d is %d bytes without GSO, want no padding", i, len(sent[i]))
		}
	}

	a.core.padSegs.Store(true)
	a.SendTickBatch(0, c.session, 6, nil, unrel)
	sent = takeOwned(a)
	if len(sent) < 3 {
		t.Fatalf("padded snapshot took %d datagrams, want at least 3", len(sent))
	}
	var got []byte
	for i, dg := range sent {
		if i < len(sent)-1 && len(dg) != protocol.DGramMax {
			t.Fatalf("datagram %d is %d bytes, want %d with GSO", i, len(dg), protocol.DGramMax)
		}
		if len(dg) > protocol.DGramMax {
			t.Fatalf("datagram %d is %d bytes, past DGramMax", i, len(dg))
		}
		data := decodeData(t, dg)
		for p := 0; p < len(data.Unrel); {
			f, n, err := protocol.DecodeFrame(data.Unrel[p:])
			if err != nil {
				t.Fatalf("datagram %d frame: %v", i, err)
			}
			if f.Opcode == protocol.OpState {
				got = append(got, f.Payload[6:]...)
			}
			p += n
		}
	}
	if !bytes.Equal(got, recs) {
		t.Fatalf("reassembled %d record bytes, want %d", len(got), len(recs))
	}
}

func TestMultiDatagramSnapshot(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)
	a.DrainInbound(nil)

	// 250 records need three datagrams (105 records fit in one).
	var recs []byte
	for i := 0; i < 250; i++ {
		recs = protocol.AppendStateRecord(recs, uint32(i+1), float32(i), float32(i), 0)
	}
	state := protocol.AppendState(nil, 5, recs)
	tickEnd := protocol.AppendTickEnd(nil, 5, 1, 0, 0, 0, 0)
	a.SendTickBatch(0, c.session, 5, nil, append(state, tickEnd...))
	sent := takeOwned(a)
	if len(sent) < 3 {
		t.Fatalf("snapshot took %d datagrams, want at least 3", len(sent))
	}

	var got []byte
	var lastFrame uint8
	seenTickEnd := 0
	for i, dg := range sent {
		data := decodeData(t, dg)
		if data.Tick != 5 {
			t.Fatalf("datagram %d tick = %d", i, data.Tick)
		}
		if int(data.NSeg) != len(sent) || int(data.Seg) != i {
			t.Fatalf("datagram %d seg/nseg = %d/%d, want %d/%d", i, data.Seg, data.NSeg, i, len(sent))
		}
		for p := 0; p < len(data.Unrel); {
			f, n, err := protocol.DecodeFrame(data.Unrel[p:])
			if err != nil {
				t.Fatalf("datagram %d frame: %v", i, err)
			}
			switch f.Opcode {
			case protocol.OpState:
				got = append(got, f.Payload[6:]...)
			case protocol.OpTickEnd:
				seenTickEnd++
			}
			lastFrame = f.Opcode
			p += n
		}
	}
	if !bytes.Equal(got, recs) {
		t.Fatalf("reassembled %d record bytes, want %d", len(got), len(recs))
	}
	if seenTickEnd != 1 || lastFrame != protocol.OpTickEnd {
		t.Fatalf("TICK_END seen %d times, last frame %#x", seenTickEnd, lastFrame)
	}
}

// TestPackedStateFillsSegment pins the whole-record split rule with GSO
// padding on: STATE is always splittable, so INFO + a 105-record STATE +
// TICK_END packs into 2 datagrams — the first 103 records fill the bytes INFO
// leaves in segment 0 instead of opening a near-empty padded datagram of their
// own. A STATE-only tick still ships each fitting STATE frame unsplit in one
// datagram.
func TestPackedStateFillsSegment(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)
	a.DrainInbound(nil)
	a.core.padSegs.Store(true)

	var recs []byte
	for i := 0; i < 105; i++ {
		recs = protocol.AppendStateRecord(recs, uint32(i+1), float32(i), float32(i), 0)
	}
	state := protocol.AppendState(nil, 7, recs)
	if len(state) > protocol.DGramMax-protocol.DataHdr {
		t.Fatalf("STATE is %d bytes, want it to fit one datagram", len(state))
	}
	info := protocol.AppendInfo(nil, 99, "panda")
	tickEnd := protocol.AppendTickEnd(nil, 7, 0, 0, 0, 0, 0)

	unrel := append(append([]byte(nil), state...), tickEnd...)
	a.SendTickBatch(0, c.session, 7, info, unrel)
	sent := takeOwned(a)
	if len(sent) != 2 {
		t.Fatalf("tick took %d datagrams, want 2 (INFO+103 records, then 2 records+TICK_END)", len(sent))
	}

	first := decodeData(t, sent[0])
	if len(first.Rel) != 1 {
		t.Fatalf("first datagram rel = %d, want 1 (INFO)", len(first.Rel))
	}
	f, n, err := protocol.DecodeFrame(first.Rel[0].Body)
	if err != nil || n != len(first.Rel[0].Body) || f.Opcode != protocol.OpInfo {
		t.Fatalf("first datagram rel body: op %#x n %d err %v, want INFO", f.Opcode, n, err)
	}
	f, n, err = protocol.DecodeFrame(first.Unrel)
	if err != nil || n != len(first.Unrel) || f.Opcode != protocol.OpState {
		t.Fatalf("first datagram unrel: op %#x n %d of %d err %v, want one STATE", f.Opcode, n, len(first.Unrel), err)
	}
	if got := len(f.Payload[6:]) / protocol.StateRecordSize; got != 103 {
		t.Fatalf("first datagram STATE records = %d, want 103", got)
	}

	second := decodeData(t, sent[1])
	if len(second.Rel) != 0 {
		t.Fatalf("second datagram rel = %d, want 0", len(second.Rel))
	}
	f, n, err = protocol.DecodeFrame(second.Unrel)
	if err != nil || f.Opcode != protocol.OpState {
		t.Fatalf("second datagram frame: op %#x err %v, want STATE", f.Opcode, err)
	}
	if got := len(f.Payload[6:]) / protocol.StateRecordSize; got != 2 {
		t.Fatalf("second datagram STATE records = %d, want 2", got)
	}
	tail := second.Unrel[n:]
	f, n, err = protocol.DecodeFrame(tail)
	if err != nil || n != len(tail) || f.Opcode != protocol.OpTickEnd {
		t.Fatalf("second datagram tail: op %#x err %v, want TICK_END last", f.Opcode, err)
	}

	// Without reliable frames a fitting STATE frame stays whole: two 105-record
	// STATE frames take one datagram each and TICK_END closes the third.
	two := append(append(append([]byte(nil), state...), state...), tickEnd...)
	a.SendTickBatch(0, c.session, 8, nil, two)
	sent = takeOwned(a)
	if len(sent) != 3 {
		t.Fatalf("STATE-only tick took %d datagrams, want 3 (STATE, STATE, TICK_END)", len(sent))
	}
	for i, dg := range sent[:2] {
		data := decodeData(t, dg)
		f, n, err := protocol.DecodeFrame(data.Unrel)
		if err != nil || n != len(data.Unrel) || f.Opcode != protocol.OpState {
			t.Fatalf("datagram %d: op %#x n %d of %d err %v, want one whole STATE", i, f.Opcode, n, len(data.Unrel), err)
		}
		if got := len(f.Payload[6:]) / protocol.StateRecordSize; got != 105 {
			t.Fatalf("datagram %d STATE records = %d, want 105 (unsplit)", i, got)
		}
	}
	last := decodeData(t, sent[2])
	f, n, err = protocol.DecodeFrame(last.Unrel)
	if err != nil || n != len(last.Unrel) || f.Opcode != protocol.OpTickEnd {
		t.Fatalf("last datagram: op %#x err %v, want TICK_END alone", f.Opcode, err)
	}
}

// TestSnapshotCapFallsBackToSplit pins the cap edge: 253 reliable segments
// plus six INFO frames leave the 254th segment, so a 105-record STATE that
// fits a datagram cannot get a final segment with TICK_END room. It must fall
// back to the record splitter instead of dropping every STATE record.
func TestSnapshotCapFallsBackToSplit(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)
	a.DrainInbound(nil)

	const infoCount = 6
	big := protocol.AppendFrame(nil, protocol.ExtShopBuy, make([]byte, 1290))
	rel := make([]byte, 0, 253*len(big)+infoCount*16)
	for i := 0; i < 253; i++ {
		rel = append(rel, big...)
	}
	for i := 0; i < infoCount; i++ {
		rel = append(rel, protocol.AppendInfo(nil, uint32(100+i), "panda")...)
	}
	var recs []byte
	for i := 0; i < 105; i++ {
		recs = protocol.AppendStateRecord(recs, uint32(i+1), float32(i), float32(i), 0)
	}
	state := protocol.AppendState(nil, 7, recs)
	tickEnd := protocol.AppendTickEnd(nil, 7, 0, 1, 2, 0, 0)

	a.SendTickBatch(0, c.session, 7, rel, append(state, tickEnd...))
	sent := takeOwned(a)
	if len(sent) != maxSegs {
		t.Fatalf("tick took %d datagrams, want %d", len(sent), maxSegs)
	}
	infos, stateRecs, tickEnds := 0, 0, 0
	var lastOp uint8
	for i, dg := range sent {
		data := decodeData(t, dg)
		if data.Seg != uint8(i) || data.NSeg != uint8(len(sent)) {
			t.Fatalf("datagram %d seg/nseg = %d/%d, want %d/%d", i, data.Seg, data.NSeg, i, len(sent))
		}
		for _, r := range data.Rel {
			for p := 0; p+2 <= len(r.Body); {
				f, n, err := protocol.DecodeFrame(r.Body[p:])
				if err != nil {
					t.Fatalf("datagram %d rel: %v", i, err)
				}
				if f.Opcode == protocol.OpInfo {
					infos++
				}
				p += n
			}
		}
		for p := 0; p < len(data.Unrel); {
			f, n, err := protocol.DecodeFrame(data.Unrel[p:])
			if err != nil {
				t.Fatalf("datagram %d unrel frame: %v", i, err)
			}
			switch f.Opcode {
			case protocol.OpState:
				stateRecs += len(f.Payload[6:]) / protocol.StateRecordSize
			case protocol.OpTickEnd:
				tickEnds++
			}
			lastOp = f.Opcode
			p += n
		}
	}
	if infos != infoCount {
		t.Fatalf("INFO frames = %d, want %d", infos, infoCount)
	}
	if stateRecs != len(recs)/protocol.StateRecordSize {
		t.Fatalf("STATE records = %d, want %d", stateRecs, len(recs)/protocol.StateRecordSize)
	}
	if tickEnds != 1 || lastOp != protocol.OpTickEnd {
		t.Fatalf("TICK_END seen %d times, last frame %#x", tickEnds, lastOp)
	}
}

func TestSnapshotSegmentCap(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)
	a.DrainInbound(nil)

	recs := make([]byte, 1024*protocol.StateRecordSize)
	snapshot := func(tick uint32) []byte {
		var d []byte
		for range 30 {
			d = protocol.AppendState(d, tick, recs)
		}
		return protocol.AppendTickEnd(d, tick, 0, 0, 0, 0, 0)
	}

	a.SendTickBatch(0, c.session, 1, nil, snapshot(1))
	sent := takeOwned(a)
	if len(sent) != maxSegs {
		t.Fatalf("snapshot took %d datagrams, want %d", len(sent), maxSegs)
	}
	last := decodeData(t, sent[maxSegs-1])
	if last.NSeg != maxSegs || last.Seg != maxSegs-1 || !bytes.HasSuffix(last.Unrel, protocol.AppendTickEnd(nil, 1, 0, 0, 0, 0, 0)) {
		t.Fatal("capped snapshot did not end with TICK_END")
	}

	// INFO lands behind more reliable messages than the tick can carry.
	big := protocol.AppendFrame(nil, protocol.ExtShopBuy, make([]byte, 1290))
	rel := protocol.AppendInfo(bytes.Repeat(big, maxSegs), 10, "panda")
	a.SendTickBatch(0, c.session, 2, rel, snapshot(2))
	sent = takeOwned(a)
	if len(sent) != maxSegs-1 {
		t.Fatalf("reliable burst took %d datagrams, want %d", len(sent), maxSegs-1)
	}
	for i, dg := range sent {
		var want []byte
		if i == len(sent)-1 {
			want = protocol.AppendTickEnd(nil, 2, 0, 0, 0, 0, 0)
		}
		if !bytes.Equal(decodeData(t, dg).Unrel, want) {
			t.Fatal("snapshot with deferred INFO must send TICK_END without STATE")
		}
	}
	state := protocol.AppendState(nil, 3, protocol.AppendStateRecord(nil, 10, 0, 0, 0))
	a.SendTickBatch(0, c.session, 3, nil, state)
	gotInfo, gotState := false, false
	for _, dg := range takeOwned(a) {
		d := decodeData(t, dg)
		for _, r := range d.Rel {
			if r.Body[2] == protocol.OpInfo {
				gotInfo = true
			}
		}
		if len(d.Unrel) > 0 {
			gotState = true
			if !gotInfo {
				t.Fatal("STATE was sent before the deferred INFO")
			}
		}
	}
	if !gotState {
		t.Fatal("STATE was not resumed with the next snapshot")
	}
}

// TestLargeReliableBurstKeepsTickEnd floods the reliable lane with more due
// chunks than the datagram budget can carry next to a large snapshot: the
// snapshot (TICK_END included) must still go out whole, and the excess chunks
// must wait for the next tick.
func TestLargeReliableBurstKeepsTickEnd(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)
	a.DrainInbound(nil)

	big := protocol.AppendFrame(nil, protocol.ExtShopBuy, make([]byte, 1290))
	rel := make([]byte, 0, 254*len(big))
	for i := 0; i < 254; i++ {
		rel = append(rel, big...)
	}
	var recs []byte
	for i := 0; i < 300; i++ {
		recs = protocol.AppendStateRecord(recs, uint32(i+1), float32(i), float32(i), 0)
	}
	state := protocol.AppendState(nil, 7, recs)
	tickEnd := protocol.AppendTickEnd(nil, 7, 0, 1, 2, 0, 0)

	a.SendTickBatch(0, c.session, 7, rel, append(state, tickEnd...))
	sent := takeOwned(a)
	if len(sent) != maxSegs {
		t.Fatalf("snapshot took %d datagrams, want %d", len(sent), maxSegs)
	}
	var relSeqs []uint32
	stateRecs, tickEnds := 0, 0
	var lastOp uint8
	for i, dg := range sent {
		data := decodeData(t, dg)
		if data.Seg != uint8(i) || data.NSeg != uint8(len(sent)) {
			t.Fatalf("datagram %d seg/nseg = %d/%d, want %d/%d", i, data.Seg, data.NSeg, i, len(sent))
		}
		if data.RelNext != 253 {
			t.Fatalf("datagram %d rel_next = %d, want 253 (last sent + 1)", i, data.RelNext)
		}
		for _, r := range data.Rel {
			relSeqs = append(relSeqs, r.Seq)
		}
		for p := 0; p < len(data.Unrel); {
			f, n, err := protocol.DecodeFrame(data.Unrel[p:])
			if err != nil {
				t.Fatalf("datagram %d unrel frame: %v", i, err)
			}
			switch f.Opcode {
			case protocol.OpState:
				stateRecs += len(f.Payload[6:]) / protocol.StateRecordSize
			case protocol.OpTickEnd:
				tickEnds++
			}
			lastOp = f.Opcode
			p += n
		}
	}
	if tickEnds != 1 || lastOp != protocol.OpTickEnd {
		t.Fatalf("TICK_END seen %d times, last frame %#x", tickEnds, lastOp)
	}
	if stateRecs != 300 {
		t.Fatalf("STATE records = %d, want 300", stateRecs)
	}
	if len(relSeqs) != 252 || relSeqs[len(relSeqs)-1] != 252 {
		t.Fatalf("sent %d reliable chunks, want the first 252", len(relSeqs))
	}

	// The carried chunks are next tick's first reliable messages.
	a.SendTickBatch(0, c.session, 8, nil, tickEnd)
	sent = takeOwned(a)
	var next []uint32
	for _, dg := range sent {
		for _, r := range decodeData(t, dg).Rel {
			next = append(next, r.Seq)
		}
	}
	if len(next) != 2 || next[0] != 253 || next[1] != 254 {
		t.Fatalf("next tick reliable seqs = %v, want [253 254]", next)
	}
}

// stateGridEquiv runs one tick through the reference (AppendStateGrid +
// SendTickBatch) and the fused path (SendTickState) on identical fresh
// adapters and compares every datagram byte for byte. It returns the fused
// datagrams.
func stateGridEquiv(t *testing.T, pad bool, rel []byte, gridRec []byte, idx []uint32, tickEnd []byte, tick uint32) [][]byte {
	t.Helper()
	build := func() (*InMemoryAdapter, *testClient) {
		a := NewInMemoryAdapter(1)
		a.core.padSegs.Store(pad)
		c := newTestClient(a, addrA, 1)
		c.hello(t)
		c.connect(t)
		a.DrainInbound(nil)
		return a, c
	}
	ra, rc := build()
	var unrel []byte
	if len(idx) != 0 {
		unrel = protocol.AppendStateGrid(unrel, tick, gridRec, idx)
	}
	unrel = append(unrel, tickEnd...)
	ra.SendTickBatch(0, rc.session, tick, rel, unrel)
	want := takeOwned(ra)

	fa, fc := build()
	fa.SendTickState(0, fc.session, tick, rel, StateView{GridRec: gridRec, Idx: idx, TickEnd: tickEnd})
	got := takeOwned(fa)

	if len(got) != len(want) {
		t.Fatalf("fused path sent %d datagrams, reference %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("datagram %d differs\n got %x\nwant %x", i, got[i], want[i])
		}
	}
	return got
}

func gridRecords(n int) []byte {
	recs := make([]byte, 0, n*protocol.StateRecordSize)
	for i := 0; i < n; i++ {
		recs = protocol.AppendStateRecord(recs, uint32(i+1), float32(i), float32(i), 0)
	}
	return recs
}

func gridIdx(n int) []uint32 {
	idx := make([]uint32, n)
	for i := range idx {
		idx[i] = uint32(i)
	}
	return idx
}

// TestSendTickStateByteIdentical pins the fused path to the reference: gathering
// grid STATE records straight into the packed datagrams must emit exactly the
// bytes AppendStateGrid + SendTickBatch do.
func TestSendTickStateByteIdentical(t *testing.T) {
	const tick = uint32(7)
	tickEnd := protocol.AppendTickEnd(nil, tick, 1, 2, 3, 0xA5, 2)
	for _, n := range []int{0, 1, 105, 210, 500} {
		for _, pad := range []bool{false, true} {
			t.Run(fmt.Sprintf("state/%d/pad=%v", n, pad), func(t *testing.T) {
				stateGridEquiv(t, pad, nil, gridRecords(n), gridIdx(n), tickEnd, tick)
			})
		}
	}
	t.Run("mixed/105", func(t *testing.T) {
		got := stateGridEquiv(t, true, protocol.AppendInfo(nil, 99, "panda"),
			gridRecords(105), gridIdx(105), tickEnd, tick)
		if len(got) != 2 { // INFO + 103 records, then 2 records + TICK_END
			t.Fatalf("fused mixed tick took %d datagrams, want 2", len(got))
		}
	})
	info := protocol.AppendInfo(nil, 99, "panda")
	// Two reliable bodies and their headers leave exactly 42 bytes for STATE.
	rel := protocol.AppendFrame(nil, protocol.ExtShopBuy, make([]byte, 1290))
	rel = protocol.AppendFrame(rel, protocol.ExtShopBuy, make([]byte, 29))
	for _, tc := range []struct {
		name string
		n    int
		rel  []byte
	}{
		{"info/106", 106, info},
		{"info/210", 210, info},
		{"room42/210", 210, rel},
	} {
		for _, pad := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pad=%v", tc.name, pad), func(t *testing.T) {
				stateGridEquiv(t, pad, tc.rel, gridRecords(tc.n), gridIdx(tc.n), tickEnd, tick)
			})
		}
	}
	t.Run("unsorted", func(t *testing.T) {
		stateGridEquiv(t, false, nil, gridRecords(4), []uint32{0, 2, 1, 3}, tickEnd, tick)
	})
	t.Run("cap", func(t *testing.T) {
		big := protocol.AppendFrame(nil, protocol.ExtShopBuy, make([]byte, 1290))
		rel := make([]byte, 0, 253*len(big)+6*16)
		for i := 0; i < 253; i++ {
			rel = append(rel, big...)
		}
		for i := 0; i < 6; i++ {
			rel = append(rel, protocol.AppendInfo(nil, uint32(100+i), "panda")...)
		}
		got := stateGridEquiv(t, false, rel, gridRecords(105), gridIdx(105), tickEnd, tick)
		if len(got) != maxSegs {
			t.Fatalf("fused capped tick took %d datagrams, want %d", len(got), maxSegs)
		}
	})
}

func TestDropSession(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)
	a.DrainInbound(nil)

	a.DropSession(c.session)
	if n := a.sessionCount(); n != 0 {
		t.Fatalf("%d sessions left after DropSession", n)
	}
	sent := takeOwned(a)
	if len(sent) != 1 {
		t.Fatalf("DropSession sent %d datagrams, want one BYE", len(sent))
	}
	if _, err := protocol.DecodeBye(sent[0]); err != nil {
		t.Fatalf("DropSession reply: %v", err)
	}
	if evs := a.DrainInbound(nil); len(evs) != 0 {
		t.Fatalf("DropSession reported %d events to the engine that asked", len(evs))
	}
	// The dropped session is gone for good.
	a.SendTickBatch(0, c.session, 1, protocol.AppendMove(nil, 1, 1, 0), nil)
	if sent := takeOwned(a); len(sent) != 0 {
		t.Fatalf("dropped session still sent %d datagrams", len(sent))
	}
}

func TestReconnectNewNonce(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c1 := newTestClient(a, addrA, 1)
	c1.hello(t)
	c1.connect(t)
	a.DrainInbound(nil)

	c2 := newTestClient(a, addrA, 2)
	c2.hello(t)
	c2.connect(t)
	if c2.session == c1.session {
		t.Fatalf("reconnect reused session %d", c1.session)
	}
	if n := a.sessionCount(); n != 1 {
		t.Fatalf("%d sessions after reconnect, want 1", n)
	}
	evs := a.DrainInbound(nil)
	oldGone, newHere := false, false
	for _, ev := range evs {
		if ev.Kind == EventDisconnect && ev.Session == c1.session {
			oldGone = true
		}
		if ev.Kind == EventConnect && ev.Session == c2.session {
			newHere = true
		}
	}
	if !oldGone || !newHere {
		t.Fatalf("reconnect events = %+v (oldGone %v, newHere %v)", evs, oldGone, newHere)
	}
}

func TestAckCompaction(t *testing.T) {
	s := &session{nextSeq: 1}
	for i := 0; i < 40; i++ {
		s.queue([]byte{byte(i), 1, 2, 3})
	}
	s.ack(40) // drops seq 1..39, triggers the arena compaction
	if s.outHead != 0 || len(s.out) != 1 {
		t.Fatalf("after compaction outHead/len = %d/%d", s.outHead, len(s.out))
	}
	if s.out[0].off != 0 || len(s.arena) != 4 {
		t.Fatalf("arena not compacted: off %d, len %d", s.out[0].off, len(s.arena))
	}
	if s.outBytes != 4 {
		t.Fatalf("outBytes = %d, want 4", s.outBytes)
	}
	s.ack(41)
	if len(s.out) != 0 || len(s.arena) != 0 || s.outBytes != 0 {
		t.Fatalf("acked session still holds out %d arena %d bytes %d", len(s.out), len(s.arena), s.outBytes)
	}
}

func TestInboundRateLimits(t *testing.T) {
	t.Run("messages", func(t *testing.T) {
		a := NewInMemoryAdapter(1)
		c := newTestClient(a, addrA, 1)
		c.hello(t)
		c.connect(t)
		a.DrainInbound(nil)

		var body []byte
		for i := 0; i < maxMsgsPerTick+1; i++ {
			body = protocol.AppendEmote(body, 1)
		}
		c.sendData(t, 1, []uint32{1}, [][]byte{body}, nil)
		if evs := a.DrainInbound(nil); !hasEvent(evs, EventDisconnect) {
			t.Fatalf("%d frames did not disconnect", maxMsgsPerTick+1)
		}
	})
	t.Run("bytes", func(t *testing.T) {
		a := NewInMemoryAdapter(1)
		c := newTestClient(a, addrA, 1)
		c.hello(t)
		c.connect(t)
		a.DrainInbound(nil)

		big := protocol.AppendFrame(nil, protocol.ExtChat, make([]byte, 1360))
		dropped := false
		for i := 0; i < 400 && !dropped; i++ {
			c.sendData(t, 1, nil, nil, big)
			dropped = hasEvent(a.DrainInbound(nil), EventDisconnect)
		}
		if !dropped {
			t.Fatalf("more than %d bytes in a tick did not disconnect", maxBytesPerTick)
		}
	})
}

// checkShardList asserts that the shard's dense session list agrees with its
// fast slots and overflow map.
func checkShardList(t *testing.T, sh *shard) {
	t.Helper()
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	fast := shardFastSlots - 1 - len(sh.free)
	if len(sh.list) != fast+len(sh.sessions) {
		t.Fatalf("dense list has %d sessions, fast+map has %d+%d", len(sh.list), fast, len(sh.sessions))
	}
	for i, s := range sh.list {
		if s == nil || s.listIdx != i || sh.underLookup(s.id) != s {
			t.Fatalf("dense list slot %d is inconsistent", i)
		}
	}
}

// TestLazyRateLimitReset checks that the rate window rolls over at tick() and
// that the counter still trips inside a single window.
func TestLazyRateLimitReset(t *testing.T) {
	a := NewInMemoryAdapter(1)
	t0 := time.Unix(1_000_000, 0)
	a.Tick(t0)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)
	a.DrainInbound(nil)

	frame := protocol.AppendEmote(nil, 1)
	for i := 0; i < maxMsgsPerTick; i++ {
		c.send(t, frame)
	}
	if evs := a.DrainInbound(nil); hasEvent(evs, EventDisconnect) {
		t.Fatalf("exactly %d frames disconnected", maxMsgsPerTick)
	}

	// A tick starts a new window: the full cap fits again.
	a.Tick(t0.Add(time.Millisecond))
	for i := 0; i < maxMsgsPerTick; i++ {
		c.send(t, frame)
	}
	if evs := a.DrainInbound(nil); hasEvent(evs, EventDisconnect) {
		t.Fatal("a new tick did not reset the per-tick rate window")
	}

	// The counter still trips inside the current window.
	c.send(t, frame)
	if evs := a.DrainInbound(nil); !hasEvent(evs, EventDisconnect) {
		t.Fatalf("%d frames in one tick did not disconnect", maxMsgsPerTick+1)
	}
}

// TestSessionListSwapRemoveAndSweep checks the dense session list stays
// consistent across drop, reconnect-style add and the idle sweep.
func TestSessionListSwapRemoveAndSweep(t *testing.T) {
	a := NewInMemoryAdapter(1)
	t0 := time.Unix(1_000_000, 0)
	a.Tick(t0)

	const n = 5
	clients := make([]*testClient, n)
	for i := range clients {
		c := newTestClient(a, Addr{IP: [4]byte{127, 0, 0, 1}, Port: uint16(41000 + i)}, uint64(i+1))
		c.hello(t)
		c.connect(t)
		clients[i] = c
	}
	a.DrainInbound(nil)
	sh := &a.shards[0]
	checkShardList(t, sh)

	// Dropping a middle session swap-removes the last one into its slot.
	a.DropSession(clients[2].session)
	checkShardList(t, sh)
	if got := a.sessionCount(); got != n-1 {
		t.Fatalf("%d sessions after DropSession, want %d", got, n-1)
	}
	for i, c := range clients {
		if i == 2 {
			continue
		}
		if sh.lookup(c.session) == nil {
			t.Fatalf("session %d was lost by the swap-remove", i)
		}
	}

	// One session keeps talking while the clock crosses the idle timeout. At
	// exactly IdleTimeout since that datagram it must survive (the sweep only
	// drops sessions strictly older).
	a.Tick(t0.Add(2 * time.Second))
	clients[1].send(t, protocol.AppendEmote(nil, 1))
	a.DrainInbound(nil)
	a.Tick(t0.Add(2*time.Second + IdleTimeout))

	evs := a.DrainInbound(nil)
	if len(evs) != n-2 {
		t.Fatalf("%d disconnect events, want %d", len(evs), n-2)
	}
	for _, ev := range evs {
		if ev.Kind != EventDisconnect || ev.Session == clients[1].session {
			t.Fatalf("unexpected sweep event %+v", ev)
		}
	}
	checkShardList(t, sh)
	if got := a.sessionCount(); got != 1 {
		t.Fatalf("%d sessions after the sweep, want 1", got)
	}
	alive := sh.lookup(clients[1].session) != nil
	if !alive {
		t.Fatal("the recently active session was swept")
	}
}

func TestSessionListConcurrentJoinLeaveAndSweep(t *testing.T) {
	a := NewInMemoryAdapter(1)
	sweepTime := a.clock().Add(IdleTimeout + time.Second)
	sh := &a.shards[0]
	start, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		<-start
		for range 256 {
			a.core.tick(sweepTime)
		}
	}()
	close(start)
	for nonce := uint64(0); nonce < 256; nonce++ {
		addr := [2]Addr{addrA, addrB}[nonce%2]
		a.onDatagram(0, addr, protocol.AppendConnect(nil, nonce, a.cookie(addr, nonce, a.epoch())))
		if nonce%3 == 0 {
			sh.mu.RLock()
			id := sh.peers[addr]
			sh.mu.RUnlock()
			a.DropSession(id)
		}
	}
	<-done
	checkShardList(t, sh)
	a.core.tick(sweepTime)
	checkShardList(t, sh)
	if n := a.admitted.Load(); n != 0 {
		t.Fatalf("%d admissions remain after sweep", n)
	}
}

// TestFastSlotReuseGeneration checks that a closed session's slot is reused
// under a new generation: the stale ID neither resolves nor sends, and the new
// session is unaffected.
func TestFastSlotReuseGeneration(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 7)
	c.hello(t)
	c.connect(t)
	idA := c.session
	if slot, ok := fastSlot(idA); !ok || slot != 0 {
		t.Fatalf("first session id %#x has slot %d (fast %v), want fast slot 0", idA, slot, ok)
	}

	c.bye(t)
	a.DrainInbound(nil)
	if s := a.shards[0].lookup(idA); s != nil {
		t.Fatalf("closed session %#x still resolves", idA)
	}

	c2 := newTestClient(a, addrA, 8)
	c2.hello(t)
	c2.connect(t)
	idB := c2.session
	if idB == idA {
		t.Fatalf("slot reuse repeated id %#x", idA)
	}
	if sessionSock(idA) != sessionSock(idB) {
		t.Fatalf("sock changed across reuse: %d -> %d", sessionSock(idA), sessionSock(idB))
	}
	if slot, _ := fastSlot(idB); slot != 0 {
		t.Fatalf("reused session id %#x took slot %d, want 0", idB, slot)
	}
	a.DrainInbound(nil)

	// A datagram carrying the stale ID is dropped.
	d, at := protocol.AppendDataHeader(nil, idA, 0, 0, 1, 0, 1)
	d = protocol.AppendRel(d, 1, protocol.AppendMove(nil, 1, 0, 0))
	protocol.SetNRel(d, at, 1)
	a.Inject(0, addrA, d)
	if evs := a.DrainInbound(nil); len(evs) != 0 {
		t.Fatalf("stale session delivered %d events", len(evs))
	}

	// A stale SendTickBatch is a no-op.
	a.SendTickBatch(0, idA, 1, protocol.AppendMove(nil, 1, 0, 0), nil)
	if sent := a.TakeSent(nil); len(sent) != 0 {
		t.Fatalf("stale SendTickBatch sent %d datagrams", len(sent))
	}

	// The live session still works on both lanes.
	c2.sendData(t, 1, []uint32{1}, [][]byte{protocol.AppendMove(nil, 1, 0, 0)}, nil)
	if evs := a.DrainInbound(nil); !hasEvent(evs, EventMessage) {
		t.Fatalf("live session %#x delivered no message", idB)
	}
	a.SendTickBatch(0, idB, 1, protocol.AppendMove(nil, 1, 0, 0), nil)
	if sent := a.TakeSent(nil); len(sent) == 0 {
		t.Fatalf("live session %#x sent nothing", idB)
	}
}

// TestShardOverflowSessions admits more sessions on one socket than the shard
// has fast slots and checks they all work and sweep away cleanly.
func TestShardOverflowSessions(t *testing.T) {
	a := NewInMemoryAdapter(1)
	sh := &a.shards[0]
	const n = shardFastSlots + 4 // 4,100: five overflow the fast slots
	addrs := make([]Addr, n)
	ids := make([]uint32, n)
	for i := range addrs {
		addr := Addr{IP: [4]byte{127, 0, 0, 1}, Port: uint16(1024 + i)}
		addrs[i] = addr
		nonce := uint64(i + 1)
		a.Inject(0, addr, protocol.AppendConnect(nil, nonce, a.cookie(addr, nonce, a.epoch())))
	}
	a.TakeSent(nil)

	sh.mu.RLock()
	for i := range ids {
		ids[i] = sh.peers[addrs[i]]
	}
	sh.mu.RUnlock()
	a.DrainInbound(nil) // the CONNECT events

	if got := a.sessionCount(); got != n {
		t.Fatalf("admitted %d sessions, want %d", got, n)
	}
	overflow := 0
	for i, id := range ids {
		if id == 0 {
			t.Fatalf("session %d got no ID", i)
		}
		if _, ok := fastSlot(id); !ok {
			overflow++
		}
	}
	if overflow != n-(shardFastSlots-1) {
		t.Fatalf("%d overflow sessions, want %d", overflow, n-(shardFastSlots-1))
	}

	// Every session, fast or overflow, accepts a datagram.
	for i := range ids {
		d, at := protocol.AppendDataHeader(nil, ids[i], 0, 0, 1, 0, 1)
		d = protocol.AppendRel(d, 1, protocol.AppendEmote(nil, 1))
		protocol.SetNRel(d, at, 1)
		a.Inject(0, addrs[i], d)
	}
	if evs := a.DrainInbound(nil); len(evs) != n {
		t.Fatalf("delivered %d events, want %d", len(evs), n)
	}

	// Idle expiry closes them all and returns every slot.
	a.Tick(a.clock().Add(IdleTimeout + time.Second))
	a.DrainInbound(nil)
	if got := a.sessionCount(); got != 0 {
		t.Fatalf("%d sessions after sweep, want 0", got)
	}
	if got := a.admitted.Load(); got != 0 {
		t.Fatalf("%d admissions after sweep, want 0", got)
	}
	if got := len(sh.free); got != shardFastSlots-1 {
		t.Fatalf("%d free fast slots after sweep, want %d", got, shardFastSlots-1)
	}
	if len(sh.sessions) != 0 || len(sh.peers) != 0 || len(sh.list) != 0 {
		t.Fatalf("sweep left %d map, %d peers, %d list entries", len(sh.sessions), len(sh.peers), len(sh.list))
	}
	for i := range sh.fast {
		if s := sh.fast[i].Load(); s != nil {
			t.Fatalf("fast slot %d still holds %#x", i, s.id)
		}
	}
}

// TestSessionTableConcurrentSteadyAndChurn runs the lock-free RX/TX lookups
// against join, BYE, drop and the sweep at the same time (run with -race).
func TestSessionTableConcurrentSteadyAndChurn(t *testing.T) {
	a := NewInMemoryAdapter(2)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)
	sid := c.session
	a.DrainInbound(nil)

	gridRec := protocol.AppendStateRecord(nil, sid, 0, 0, 0)
	idx := []uint32{0}
	ack, _ := protocol.AppendDataHeader(nil, sid, 0, 0, 1, 0, 0)
	now := a.clock()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(3)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			a.SendTickState(0, sid, 1, nil, StateView{GridRec: gridRec, Idx: idx})
			a.TakeSent(nil)
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			a.Inject(0, addrA, ack)
		}
	}()
	go func() {
		defer wg.Done()
		sh := &a.shards[1]
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			addr := Addr{IP: [4]byte{127, 0, 0, 1}, Port: uint16(50000 + i%1000)}
			nonce := uint64(i + 1)
			a.Inject(1, addr, protocol.AppendConnect(nil, nonce, a.cookie(addr, nonce, a.epoch())))
			a.TakeSent(nil)
			a.core.tick(now)
			sh.mu.RLock()
			id := sh.peers[addr]
			sh.mu.RUnlock()
			if i%2 == 0 {
				a.DropSession(id)
			} else {
				a.Inject(1, addr, protocol.AppendBye(nil, id))
			}
		}
	}()
	for i := 0; i < 2000; i++ {
		runtime.Gosched()
	}
	close(stop)
	wg.Wait()
	a.DrainInbound(nil)
	if a.shards[sessionSock(sid)].lookup(sid) == nil {
		t.Fatalf("steady session %#x was lost", sid)
	}
}

// TestOverflowGenerationSkipsLiveID proves an overflow generation wrap skips a
// still-live ID instead of splicing two players, and that a shard with every
// overflow generation live refuses the join instead of overwriting one.
func TestOverflowGenerationSkipsLiveID(t *testing.T) {
	c := newCore(1, MaxPorts, time.Now, func(int, Addr, []byte) {}, func(int, int, Addr, []byte) {})
	sh := &c.shards[0]
	sh.mu.Lock()
	for i := 0; i < shardFastSlots-1; i++ {
		if !sh.admit(&session{sock: 0}) {
			t.Fatalf("fast admit %d refused", i)
		}
	}
	live := &session{sock: 0}
	if !sh.admit(live) {
		t.Fatal("first overflow admit refused")
	}
	if gen := live.id >> 16; gen != 1 {
		t.Fatalf("first overflow gen = %d, want 1", gen)
	}

	// Pretend 65,534 overflow joins have happened: the next step wraps to 1.
	sh.ogen = 1<<16 - 1
	wrapped := &session{sock: 0}
	if !sh.admit(wrapped) {
		t.Fatal("wrapped overflow admit refused")
	}
	if wrapped.id == live.id {
		t.Fatalf("wrap reused live id %#x", live.id)
	}
	if gen := wrapped.id >> 16; gen != 2 {
		t.Fatalf("wrapped gen = %d, want 2", gen)
	}
	if sh.sessions[live.id] != live {
		t.Fatal("live overflow session was spliced")
	}
	if sh.sessions[wrapped.id] != wrapped {
		t.Fatal("wrapped overflow session is not in the map")
	}
	listLen := len(sh.list)
	sh.mu.Unlock()

	if sh.lookup(live.id) != live || sh.lookup(wrapped.id) != wrapped {
		t.Fatal("overflow lookups lost a session")
	}

	// Every overflow generation live: admit must refuse, not overwrite.
	sh.mu.Lock()
	for g := uint32(1); g < 1<<16; g++ {
		id := g<<16 | overflowSlot<<4
		if sh.sessions[id] == nil {
			sh.sessions[id] = &session{id: id}
		}
	}
	refused := &session{sock: 0}
	if sh.admit(refused) {
		t.Fatal("admit succeeded with every overflow generation live")
	}
	if len(sh.list) != listLen {
		t.Fatal("refused admit still linked into the list")
	}
	sh.mu.Unlock()
}
