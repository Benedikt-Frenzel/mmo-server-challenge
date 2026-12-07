package transport

import (
	"reflect"
	"testing"
	"time"

	"trash-panda/internal/protocol"
)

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
	a.SendTickBatch(0, c.session, 1, [][]byte{welcome}, nil)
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

func TestBacklogDrop(t *testing.T) {
	a := NewInMemoryAdapter(1)
	c := newTestClient(a, addrA, 1)
	c.hello(t)
	c.connect(t)

	big := protocol.AppendFrame(nil, protocol.ExtShopBuy, make([]byte, 1290))
	var evs []InboundEvent
	dropped := false
	for i := 0; i < 450 && !dropped; i++ {
		a.SendTickBatch(0, c.session, uint32(i+1), [][]byte{big}, nil)
		evs = a.DrainInbound(evs[:0])
		dropped = hasEvent(evs, EventDisconnect)
	}
	if !dropped {
		t.Fatal("512 KB unacked backlog did not disconnect the session")
	}
	// Further sends are ignored.
	a.SendTickBatch(0, c.session, 999, [][]byte{big}, nil)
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
	a.SendTickBatch(0, c.session, 1, [][]byte{welcome}, append(state, tickEnd...))
	sent = append(sent, takeOwned(a)...)
	a.SendTickBatch(0, c.session, 6, nil, tickEnd)
	sent = append(sent, takeOwned(a)...)
	a.SendTickBatch(1, c.session, 7, [][]byte{protocol.AppendInfo(nil, 1, "bob")}, nil)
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
