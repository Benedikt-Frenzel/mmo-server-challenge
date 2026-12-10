//go:build linux

package transport

import (
	"bytes"
	"net"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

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

// handshakeLinux runs HELLO -> CHALLENGE -> CONNECT -> ACCEPT on a real socket.
func handshakeLinux(t *testing.T, conn *net.UDPConn) uint32 {
	t.Helper()
	nonce := uint64(time.Now().UnixNano())
	buf := make([]byte, 2048)

	if _, err := conn.Write(protocol.AppendHello(nil, nonce)); err != nil {
		t.Fatalf("write HELLO: %v", err)
	}
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read CHALLENGE: %v", err)
	}
	gotNonce, cookie, err := protocol.DecodeChallenge(buf[:n])
	if err != nil || gotNonce != nonce {
		t.Fatalf("CHALLENGE nonce %#x, %v", gotNonce, err)
	}
	if _, err := conn.Write(protocol.AppendConnect(nil, nonce, cookie)); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	n, err = conn.Read(buf)
	if err != nil {
		t.Fatalf("read ACCEPT: %v", err)
	}
	_, sid, err := protocol.DecodeAccept(buf[:n])
	if err != nil || sid == 0 {
		t.Fatalf("ACCEPT session %d, %v", sid, err)
	}
	return sid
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
	a.SendTickBatch(0, sid, 1, welcome, append(state, tickEnd...))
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
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats after a normal send = (%d, %d), want (0, 0)", dropped, errs)
	}
	if waits, nanos := a.SendWaitStats(); waits != 0 || nanos != 0 {
		t.Fatalf("SendWaitStats after a normal send = (%d, %d), want (0, 0)", waits, nanos)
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

// TestLinuxSendStatsDropped flushes a queued batch while the adapter has no
// socket: the kernel can take none of it, so the counters must say so.
func TestLinuxSendStatsDropped(t *testing.T) {
	a := NewLinuxUDPAdapter(1) // not started: every fd is -1
	a.emit(0, 0, addrA, protocol.AppendTickEnd(nil, 1, 0, 0, 0, 0, 0))
	a.FlushWorker(0)
	dropped, errs := a.SendStats()
	if dropped != 1 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (1, 0)", dropped, errs)
	}
}

func TestLinuxSendBatchBackpressure(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		name := "resume"
		if shutdown {
			name = "shutdown"
		}
		t.Run(name, func(t *testing.T) {
			fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
			if err != nil {
				t.Fatal(err)
			}
			a := NewLinuxUDPAdapter(1)
			a.fds[0] = fds[0]
			defer a.Close()
			defer unix.Close(fds[1])

			var buf [1]byte
			fillers := 0
			for ; ; fillers++ {
				if err := unix.Sendto(fds[0], buf[:], unix.MSG_DONTWAIT, nil); err == unix.EAGAIN {
					break
				} else if err != nil {
					t.Fatal(err)
				}
			}
			// Immediate handshake and BYE sends must also return on a full socket.
			if err := sendDatagram(fds[0], buf[:], nil); err != unix.EAGAIN {
				t.Fatalf("immediate send on full socket = %v, want EAGAIN", err)
			}
			read := func(want byte) {
				t.Helper()
				if _, _, err := unix.Recvfrom(fds[1], buf[:], unix.MSG_DONTWAIT); err != nil || buf[0] != want {
					t.Fatalf("read (%d, %v), want %d", buf[0], err, want)
				}
			}
			if !shutdown {
				read(0) // leave room for only the first queued datagram
				fillers--
			}
			for _, value := range []byte{1, 2} {
				a.emit(0, 0, addrA, []byte{value})
				msg := &a.workers[0].batches[0].msgs[value-1]
				msg.Hdr.Name, msg.Hdr.Namelen = nil, 0 // connected socketpair
			}
			flushed := make(chan struct{})
			go func() {
				a.FlushWorker(0)
				close(flushed)
			}()
			defer func() {
				a.Stop()
				<-flushed
			}()
			select {
			case <-flushed:
				t.Fatal("a full socket discarded the batch")
			case <-time.After(pollMillis * 2 * time.Millisecond):
			}

			if shutdown {
				a.Stop()
			} else {
				for range fillers {
					read(0)
				}
			}
			select {
			case <-flushed:
			case <-time.After(time.Second):
				t.Fatal("batch did not unblock")
			}
			wantDropped := uint64(0)
			if shutdown {
				wantDropped = 2
			} else {
				read(1)
				read(2)
			}
			if dropped, errs := a.SendStats(); dropped != wantDropped || errs != 0 {
				t.Fatalf("SendStats = (%d, %d), want (%d, 0)", dropped, errs, wantDropped)
			}
			// The full socket forced at least one POLLOUT wait that really
			// slept (otherwise the counters would be useless).
			waits, nanos := a.SendWaitStats()
			if waits == 0 || nanos == 0 {
				t.Fatalf("SendWaitStats = (%d, %d), want at least one timed wait", waits, nanos)
			}
		})
	}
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

// TestLinuxUDPGSO sends one multi-datagram tick through a real socket and
// checks the receiver gets every individual <= DGramMax datagram with a valid
// seg/nseg, the whole snapshot and exactly one TICK_END.
func TestLinuxUDPGSO(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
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
	sid := handshakeLinux(t, conn)
	waitEvent(t, a, EventConnect)

	// 700 records need seven datagrams (105 records each).
	var recs []byte
	for i := 0; i < 700; i++ {
		recs = protocol.AppendStateRecord(recs, uint32(i+1), float32(i), float32(i), 0)
	}
	snapshot := protocol.AppendState(nil, 7, recs)
	snapshot = protocol.AppendTickEnd(snapshot, 7, 1, 0, 0, 0, 0)
	a.SendTickBatch(0, sid, 7, nil, snapshot)
	a.FlushWorker(0)
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats after GSO send = (%d, %d), want (0, 0)", dropped, errs)
	}
	if !a.gso.Load() {
		t.Fatal("loopback rejected UDP_SEGMENT; the snapshot went out plain")
	}

	const wantSegs = 7
	buf := make([]byte, protocol.DGramMax+1)
	seen := make([]bool, wantSegs)
	lens := make([]int, wantSegs)
	var got []byte
	tickEnds, lastOp := 0, uint8(0)
	for n := 0; n < wantSegs; n++ {
		nr, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("read datagram %d/%d: %v", n, wantSegs, err)
		}
		if nr > protocol.DGramMax {
			t.Fatalf("datagram %d is %d bytes, past DGramMax", n, nr)
		}
		data := decodeData(t, buf[:nr])
		if data.Tick != 7 || data.NSeg != wantSegs || int(data.Seg) >= wantSegs || seen[data.Seg] {
			t.Fatalf("datagram %d header = %+v", n, data)
		}
		seen[data.Seg], lens[data.Seg] = true, nr
		for p := 0; p < len(data.Unrel); {
			f, fLen, err := protocol.DecodeFrame(data.Unrel[p:])
			if err != nil {
				t.Fatalf("datagram %d frame: %v", n, err)
			}
			if f.Opcode == protocol.OpState {
				got = append(got, f.Payload[6:]...)
			}
			if f.Opcode == protocol.OpTickEnd {
				tickEnds++
			}
			lastOp = f.Opcode
			p += fLen
		}
	}
	for i := 0; i < wantSegs-1; i++ {
		if lens[i] != protocol.DGramMax {
			t.Fatalf("segment %d is %d bytes, want a padded %d", i, lens[i], protocol.DGramMax)
		}
	}
	if !bytes.Equal(got, recs) {
		t.Fatalf("reassembled %d record bytes, want %d", len(got), len(recs))
	}
	if tickEnds != 1 || lastOp != protocol.OpTickEnd {
		t.Fatalf("TICK_END seen %d times, last frame %#x", tickEnds, lastOp)
	}

	// A single-datagram tick stays unpadded: only train segments are padded.
	small := protocol.AppendState(nil, 8, protocol.AppendStateRecord(nil, 1, 1, 2, 0))
	small = protocol.AppendTickEnd(small, 8, 1, 0, 0, 0, 0)
	a.SendTickBatch(0, sid, 8, nil, small)
	a.FlushWorker(0)
	nr, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read single-datagram tick: %v", err)
	}
	if nr >= protocol.DGramMax {
		t.Fatalf("single-datagram tick is %d bytes, want it left short", nr)
	}
	data := decodeData(t, buf[:nr])
	if data.Tick != 8 || data.NSeg != 1 {
		t.Fatalf("single-datagram tick header = %+v", data)
	}
}

func TestLinuxGSOTrainSplit(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	a.gso.Store(true)
	const segments = 41
	// One contiguous buffer, like the pack scratch: every segment is a full
	// DGramMax datagram.
	buf := make([]byte, segments*protocol.DGramMax)
	for seg := uint8(0); seg < segments; seg++ {
		base := buf[int(seg)*protocol.DGramMax : (int(seg)+1)*protocol.DGramMax]
		protocol.AppendDataHeader(base[:0], 16, 0, 1, 1, seg, segments)
		a.emit(0, 0, addrA, base)
	}

	b := &a.workers[0].batches[0]
	if b.n != 2 {
		t.Fatalf("queued %d messages, want 2", b.n)
	}
	first, last := b.msgs[0].Hdr, b.msgs[1].Hdr
	if b.segs[0] != 40 || first.Iov.Len != 56000 {
		t.Fatalf("first message has %d segments and %d bytes, want 40 and 56000", b.segs[0], first.Iov.Len)
	}
	if first.Control == nil || first.Controllen != uint64(cmsgSpace) {
		t.Fatalf("first message control pointer %p and length %d, want UDP_SEGMENT", first.Control, first.Controllen)
	}
	cmsg := (*unix.Cmsghdr)(unsafe.Pointer(first.Control))
	if cmsg.Level != unix.SOL_UDP || cmsg.Type != unix.UDP_SEGMENT {
		t.Fatalf("first control message has level %d and type %d, want UDP_SEGMENT", cmsg.Level, cmsg.Type)
	}
	if b.segs[1] != 1 || last.Iov.Len != 1400 || last.Control != nil || last.Controllen != 0 {
		t.Fatalf("last message has %d segments, %d bytes and %d control bytes, want 1, 1400 and 0",
			b.segs[1], last.Iov.Len, last.Controllen)
	}
}

// TestLinuxGSOFallbackTwoSockets queues a UDP_SEGMENT train on each of two
// socketpairs. The first rejection turns GSO off for the whole adapter, and
// the second batch is still tagged: it must fall back just the same instead
// of erroring out, so every datagram still goes out.
func TestLinuxGSOFallbackTwoSockets(t *testing.T) {
	var pairs [2][2]int
	for i := range pairs {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		pairs[i][0], pairs[i][1] = fds[0], fds[1]
	}
	a := NewLinuxUDPAdapter(2)
	a.fds[0], a.fds[1] = pairs[0][0], pairs[1][0]
	a.gso.Store(true)
	a.core.padSegs.Store(true)
	defer a.Close()
	for i := range pairs {
		defer unix.Close(pairs[i][1])
	}

	// One three-segment tick per (worker, sock), queued before any flush. The
	// two full segments and the short final one are adjacent in one buffer,
	// like the pack scratch, so the plain fallback resends them one by one.
	const segments = 3
	const lastLen = 137
	var ticks [2][]byte
	for i := range pairs {
		buf := make([]byte, (segments-1)*protocol.DGramMax+lastLen)
		for seg := uint8(0); seg < segments; seg++ {
			start := int(seg) * protocol.DGramMax
			end := start + protocol.DGramMax
			if seg == segments-1 {
				end = start + lastLen
			}
			base := buf[start:end]
			for k := protocol.DataHdr; k < len(base); k++ {
				base[k] = seg + 1 // payload identifies its segment in the fallback
			}
			protocol.AppendDataHeader(base[:0], uint32(i+1), 0, 1, 1, seg, segments)
			a.emit(i, i, addrA, base)
		}
		ticks[i] = buf
		b := &a.workers[i].batches[i]
		if b.n != 1 || !b.gso {
			t.Fatalf("socket %d queued %d messages, gso=%t, want one train", i, b.n, b.gso)
		}
		if want := (segments-1)*protocol.DGramMax + lastLen; b.iovs[0].Len != uint64(want) {
			t.Fatalf("socket %d train iovec is %d bytes, want %d", i, b.iovs[0].Len, want)
		}
		b.msgs[0].Hdr.Name, b.msgs[0].Hdr.Namelen = nil, 0 // connected socketpair
		// Break the control message the way a kernel without UDP_SEGMENT
		// answers one: the tagged message is refused with EINVAL while plain
		// datagrams still go through.
		(*unix.Cmsghdr)(unsafe.Pointer(&b.cmsg[0])).Len = 1
	}
	for i := range pairs {
		a.FlushWorker(i)
	}

	buf := make([]byte, protocol.DGramMax+1)
	for i := range pairs {
		for seg := 0; seg < segments; seg++ {
			wantLen := protocol.DGramMax
			if seg == segments-1 {
				wantLen = lastLen
			}
			n, err := unix.Read(pairs[i][1], buf)
			if err != nil {
				t.Fatalf("socket %d read segment %d: %v", i, seg, err)
			}
			if n != wantLen ||
				buf[protocol.NsegAt-1] != byte(seg) || buf[protocol.NsegAt] != segments {
				t.Fatalf("socket %d segment %d: %d bytes, seg %d nseg %d; want %d bytes",
					i, seg, n, buf[protocol.NsegAt-1], buf[protocol.NsegAt], wantLen)
			}
			off := seg * protocol.DGramMax
			if !bytes.Equal(buf[:n], ticks[i][off:off+wantLen]) {
				t.Fatalf("socket %d segment %d: fallback bytes differ from the queued scratch", i, seg)
			}
		}
		if n, err := unix.Read(pairs[i][1], buf); err != unix.EAGAIN {
			t.Fatalf("socket %d has an extra datagram (%d, %v)", i, n, err)
		}
	}
	if a.gso.Load() {
		t.Fatal("GSO still enabled after a rejection")
	}
	if a.core.padSegs.Load() {
		t.Fatal("padSegs still enabled after a rejection")
	}
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
	}
}

// TestLinuxTwoTrainsOneBatch checks that a finished tick closes its train
// instead of flushing it away: a second client's multi-datagram tick queues a
// second message in the same batch.
func TestLinuxTwoTrainsOneBatch(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	a.gso.Store(true)
	const segments = 3
	for sid := uint32(1); sid <= 2; sid++ {
		// Each train is one contiguous buffer of full-size segments, like the
		// pack scratch.
		buf := make([]byte, segments*protocol.DGramMax)
		for seg := uint8(0); seg < segments; seg++ {
			base := buf[int(seg)*protocol.DGramMax : (int(seg)+1)*protocol.DGramMax]
			protocol.AppendDataHeader(base[:0], sid, 0, 1, 1, seg, segments)
			a.emit(0, 0, addrA, base)
		}
	}
	b := &a.workers[0].batches[0]
	if b.n != 2 {
		t.Fatalf("b.n = %d, want 2 (one train per client)", b.n)
	}
	if b.segs[0] != segments || b.segs[1] != segments {
		t.Fatalf("segs = %d, want two %d-segment trains", b.segs[:2], segments)
	}
	if b.iovs[0].Len != segments*protocol.DGramMax || b.iovs[1].Len != segments*protocol.DGramMax {
		t.Fatalf("train iovecs are %d and %d bytes, want %d",
			b.iovs[0].Len, b.iovs[1].Len, segments*protocol.DGramMax)
	}
	if b.open {
		t.Fatal("batch left a train open")
	}
}

// queuedWire copies the datagrams a batch will hand the kernel, split at
// DGramMax exactly like GSO does for a multi-segment iovec.
func queuedWire(b *txBatch) [][]byte {
	var out [][]byte
	for i := 0; i < b.n; i++ {
		p := unsafe.Slice(b.iovs[i].Base, int(b.iovs[i].Len))
		for q := 0; q < len(p); q += protocol.DGramMax {
			out = append(out, append([]byte(nil), p[q:min(q+protocol.DGramMax, len(p))]...))
		}
	}
	return out
}

// readWire reads n datagrams from a loopback client, preserving boundaries.
func readWire(t *testing.T, conn *net.UDPConn, n int) [][]byte {
	t.Helper()
	out := make([][]byte, n)
	buf := make([]byte, protocol.DGramMax+1)
	for i := range out {
		nr, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("read datagram %d/%d: %v", i, n, err)
		}
		if nr > protocol.DGramMax {
			t.Fatalf("datagram %d is %d bytes, past DGramMax", i, nr)
		}
		out[i] = append([]byte(nil), buf[:nr]...)
	}
	return out
}

// TestLinuxScratchOverflowTwoSockets runs the overflow path on real sockets:
// two clients' multi-datagram ticks are queued on one worker, then a third
// send flushes and resets the scratch before packing. Both queued ticks must
// arrive byte for byte and the post-reset tick must follow intact.
func TestLinuxScratchOverflowTwoSockets(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()

	conns := [2]*net.UDPConn{}
	sids := [2]uint32{}
	for i := range conns {
		conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(i)})
		if err != nil {
			t.Fatalf("DialUDP %d: %v", i, err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		conns[i] = conn
		sids[i] = handshakeLinux(t, conn)
	}
	a.DrainInbound(nil)

	snapshot := func(tick uint32, fill byte) []byte {
		const records = 250 // three datagrams: the last one is short
		recs := make([]byte, records*protocol.StateRecordSize)
		for i := range recs {
			recs[i] = fill
		}
		d := protocol.AppendState(nil, tick, recs)
		return protocol.AppendTickEnd(d, tick, 1, 0, 0, 0, 0)
	}
	snapA, snapB, snapC := snapshot(1, 0xA0), snapshot(1, 0xB0), snapshot(2, 0xC0)

	// Queue one multi-datagram tick on each socket, both on worker 0.
	a.SendTickBatch(0, sids[0], 1, nil, snapA)
	a.SendTickBatch(0, sids[1], 1, nil, snapB)
	wantA := queuedWire(&a.workers[0].batches[0])
	wantB := queuedWire(&a.workers[0].batches[1])
	if len(wantA) < 2 || len(wantB) < 2 {
		t.Fatalf("queued %d and %d datagrams, want multi-datagram ticks", len(wantA), len(wantB))
	}

	// Leave less than one session's worth of room: the next send must flush
	// both sockets' batches and reset the scratch before it packs.
	live := a.scratch[0]
	a.scratch[0] = live[: len(live) : len(live)+maxPackBytes-1]
	a.SendTickBatch(0, sids[0], 2, nil, snapC)

	gotA := readWire(t, conns[0], len(wantA))
	gotB := readWire(t, conns[1], len(wantB))
	for i := range wantA {
		if !bytes.Equal(gotA[i], wantA[i]) {
			t.Fatalf("socket 0 datagram %d: pre-reset bytes differ", i)
		}
	}
	for i := range wantB {
		if !bytes.Equal(gotB[i], wantB[i]) {
			t.Fatalf("socket 1 datagram %d: pre-reset bytes differ", i)
		}
	}

	wantC := queuedWire(&a.workers[0].batches[0])
	if len(wantC) < 2 {
		t.Fatalf("post-reset tick queued %d datagrams, want multi-datagram", len(wantC))
	}
	a.FlushWorker(0)
	gotC := readWire(t, conns[0], len(wantC))
	for i := range wantC {
		if !bytes.Equal(gotC[i], wantC[i]) {
			t.Fatalf("post-reset datagram %d differs", i)
		}
		data := decodeData(t, gotC[i])
		if data.Session != sids[0] || data.Tick != 2 {
			t.Fatalf("post-reset datagram %d header = session %d tick %d", i, data.Session, data.Tick)
		}
	}
	if len(a.scratch[0]) != 0 {
		t.Fatalf("scratch holds %d bytes after FlushWorker", len(a.scratch[0]))
	}
}

// TestLinuxOversizedDatagramIgnored sends a datagram larger than DGramMax: the
// truncated prefix must never be parsed, and the socket must stay usable.
func TestLinuxOversizedDatagramIgnored(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(0)})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer conn.Close()

	nonce := uint64(0xFEEDFACE)
	oversized := protocol.AppendHello(nil, nonce)
	oversized = append(oversized, make([]byte, protocol.DGramMax+1-len(oversized))...)
	if _, err := conn.Write(oversized); err != nil {
		t.Fatalf("write oversized HELLO: %v", err)
	}
	if evs := a.DrainInbound(nil); len(evs) != 0 {
		t.Fatalf("oversized datagram produced %d events", len(evs))
	}
	// A truncated prefix would still parse as a valid HELLO and be answered.
	time.Sleep(50 * time.Millisecond)
	if err := conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2048)
	if n, err := conn.Read(buf); err == nil {
		t.Fatalf("oversized HELLO got a %d-byte reply", n)
	}

	// The receive loop is still alive for a normal datagram.
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(protocol.AppendHello(nil, nonce)); err != nil {
		t.Fatal(err)
	}
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read CHALLENGE: %v", err)
	}
	if got, _, err := protocol.DecodeChallenge(buf[:n]); err != nil || got != nonce {
		t.Fatalf("CHALLENGE nonce %#x, %v; want %#x", got, err, nonce)
	}
}

// TestCloseStopsBusySocket keeps one socket saturated while Close runs: the
// receive loop must notice the shutdown flag between batches and exit, not
// spin until the sender stops.
func TestCloseStopsBusySocket(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(0)})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer conn.Close()

	stop := make(chan struct{})
	var flood sync.WaitGroup
	flood.Add(1)
	go func() {
		defer flood.Done()
		payload := make([]byte, 64)
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = conn.Write(payload)
			}
		}
	}()
	time.Sleep(50 * time.Millisecond) // let the socket fill

	done := make(chan struct{})
	go func() {
		_ = a.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		close(stop)
		flood.Wait()
		t.Fatal("Close did not return while the socket stayed busy")
	}
	close(stop)
	flood.Wait()
}

// TestLinuxConcurrentSendAndTick exercises several workers sending multi-datagram
// snapshots at once while Tick runs on another goroutine, all under the race
// detector.
func TestLinuxConcurrentSendAndTick(t *testing.T) {
	a := NewLinuxUDPAdapter(4)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()

	const n = 4
	conns := make([]*net.UDPConn, n)
	sids := make([]uint32, n)
	for i := 0; i < n; i++ {
		conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(i)})
		if err != nil {
			t.Fatalf("DialUDP: %v", err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		conns[i] = conn
		sids[i] = handshakeLinux(t, conn)
	}

	// Full-size reliable messages make one snapshot with one datagram each.
	// Keep the tick far under both the 255-segment wire limit and the default
	// loopback receive buffer: every client reads only after all senders stop.
	const relMsgs = 64
	big := protocol.AppendFrame(nil, protocol.ExtShopBuy, make([]byte, 1290))
	rel := make([]byte, 0, relMsgs*len(big))
	for i := 0; i < relMsgs; i++ {
		rel = append(rel, big...)
	}

	stop := make(chan struct{})
	var ticker sync.WaitGroup
	ticker.Add(1)
	go func() {
		defer ticker.Done()
		for {
			select {
			case <-stop:
				return
			default:
				a.Tick(time.Now())
				time.Sleep(time.Millisecond)
			}
		}
	}()

	var senders sync.WaitGroup
	for w := 0; w < n; w++ {
		senders.Add(1)
		go func(w int) {
			defer senders.Done()
			// Client DATA races the Tick sweep, so -race covers the rx counters.
			move := protocol.AppendMove(nil, 1, 0.5, -0.5)
			d := make([]byte, 0, protocol.DGramMax)
			for seq := uint32(1); seq <= 50; seq++ {
				d = d[:0]
				var at int
				d, at = protocol.AppendDataHeader(d, sids[w], 1, 0, seq+1, 0, 1)
				d = protocol.AppendRel(d, seq, move)
				protocol.SetNRel(d, at, 1)
				if _, err := conns[w].Write(d); err != nil {
					t.Errorf("client %d write: %v", w, err)
					return
				}
			}
			a.SendTickBatch(w, sids[w], 1, rel, nil)
			a.FlushWorker(w)
		}(w)
	}
	senders.Wait()
	close(stop)
	ticker.Wait()

	buf := make([]byte, protocol.DGramMax)
	for i := 0; i < n; i++ {
		seen := make([]bool, relMsgs)
		for got := 0; got < relMsgs; {
			nr, err := conns[i].Read(buf)
			if err != nil {
				t.Fatalf("client %d read %d/%d datagrams: %v", i, got, relMsgs, err)
			}
			data := decodeData(t, buf[:nr])
			if int(data.NSeg) != relMsgs {
				t.Fatalf("client %d nseg = %d, want %d", i, data.NSeg, relMsgs)
			}
			if int(data.Seg) >= len(seen) || seen[data.Seg] {
				t.Fatalf("client %d bad seg %d", i, data.Seg)
			}
			seen[data.Seg] = true
			got++
		}
	}
}

// TestLinuxCloseIdleLatency starts an adapter that receives nothing and checks
// Close still returns promptly: the blocking recvmmsg must wake on SO_RCVTIMEO.
func TestLinuxCloseIdleLatency(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	time.Sleep(pollMillis * time.Millisecond) // let the loops enter recvmmsg
	t0 := time.Now()
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if d := time.Since(t0); d > 150*time.Millisecond {
		t.Fatalf("idle Close took %v, want < 150ms", d)
	}
}
