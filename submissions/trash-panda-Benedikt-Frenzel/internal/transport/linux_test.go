//go:build linux

package transport

import (
	"net"
	"testing"
	"time"

	"trash-panda/internal/protocol"
)

// waitEvent drains until an event of the wanted kind arrives.
func waitEvent(t *testing.T, a Transport, kind EventKind) InboundEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var dst []InboundEvent
	for time.Now().Before(deadline) {
		dst = a.DrainInbound(dst[:0])
		for _, ev := range dst {
			if ev.Kind == kind {
				return ev
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("no event kind %d within 5s", kind)
	return InboundEvent{}
}

func TestLinuxUDPIntegration(t *testing.T) {
	a := NewLinuxUDPAdapter(2)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(0)})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	// HELLO -> CHALLENGE
	nonce := uint64(0x123456789)
	if _, err := conn.Write(protocol.AppendHello(nil, nonce)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2048)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read CHALLENGE: %v", err)
	}
	gotNonce, cookie, err := protocol.DecodeChallenge(buf[:n])
	if err != nil || gotNonce != nonce {
		t.Fatalf("CHALLENGE nonce %#x, %v", gotNonce, err)
	}
	if n := a.sessionCount(); n != 0 {
		t.Fatalf("HELLO created %d sessions", n)
	}

	// CONNECT -> ACCEPT
	if _, err := conn.Write(protocol.AppendConnect(nil, nonce, cookie)); err != nil {
		t.Fatal(err)
	}
	n, err = conn.Read(buf)
	if err != nil {
		t.Fatalf("read ACCEPT: %v", err)
	}
	_, sid, err := protocol.DecodeAccept(buf[:n])
	if err != nil || sid == 0 {
		t.Fatalf("ACCEPT session %d, %v", sid, err)
	}
	waitEvent(t, a, EventConnect)

	// Client -> server DATA on the reliable lane.
	move := protocol.AppendMove(nil, 1, 0.5, -0.5)
	d, at := protocol.AppendDataHeader(nil, sid, 1, 0, 2, 0, 1)
	d = protocol.AppendRel(d, 1, move)
	protocol.SetNRel(d, at, 1)
	if _, err := conn.Write(d); err != nil {
		t.Fatal(err)
	}
	ev := waitEvent(t, a, EventMessage)
	if ev.Session != sid || ev.Opcode != protocol.OpMove {
		t.Fatalf("inbound message = %+v", ev)
	}

	// Server -> client DATA through the sendmmsg batch.
	welcome := protocol.AppendWelcome(nil, 1, 1, 0, 0, "bob")
	state := protocol.AppendState(nil, 1, protocol.AppendStateRecord(nil, 1, 1, 2, 0))
	tickEnd := protocol.AppendTickEnd(nil, 1, 1, 0, 0, 0, 0)
	a.SendTickBatch(0, sid, 1, [][]byte{welcome}, append(state, tickEnd...))
	a.FlushWorker(0)
	n, err = conn.Read(buf)
	if err != nil {
		t.Fatalf("read DATA: %v", err)
	}
	data := decodeData(t, buf[:n])
	if data.Session != sid || data.Tick != 1 || data.Seg != 0 || data.NSeg != 1 {
		t.Fatalf("DATA header = %+v", data)
	}
	if len(data.Rel) != 1 || data.Rel[0].Seq != 1 || string(data.Rel[0].Body) != string(welcome) {
		t.Fatalf("DATA rel = %+v", data.Rel)
	}
	if string(data.Unrel) != string(append(state, tickEnd...)) {
		t.Fatalf("DATA unrel = %x", data.Unrel)
	}

	// Ack it, then say goodbye.
	ack, _ := protocol.AppendDataHeader(nil, sid, 2, 0, 2, 0, 1)
	if _, err := conn.Write(ack); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(protocol.AppendBye(nil, sid)); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, a, EventDisconnect)
}

func TestLinuxStartOnceAndPorts(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	seen := make(map[int]bool, MaxPorts)
	for i := 0; i < MaxPorts; i++ {
		p := a.localPort(i)
		if p == 0 || seen[p] {
			t.Fatalf("port %d = %d (duplicate or unbound)", i, p)
		}
		seen[p] = true
	}
	if err := a.Start(0); err == nil {
		t.Fatal("second Start succeeded")
	}
}
