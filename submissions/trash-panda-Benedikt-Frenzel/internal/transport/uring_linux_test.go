//go:build linux

package transport

import (
	"bytes"
	"encoding/binary"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"trash-panda/internal/protocol"
)

// requireRing skips a ring-only test when the kernel or sandbox denies
// io_uring; TestTxRingSetup already fails on a box where it is enabled.
func requireRing(t *testing.T, a *LinuxUDPAdapter) {
	t.Helper()
	for w := range a.workers {
		if a.workers[w].ring == nil {
			t.Skip("io_uring unavailable; sendmmsg fallback is covered separately")
		}
	}
}

// TestTxRingSetup proves io_uring is actually usable on this host: with
// kernel.io_uring_disabled == 0 a plain ring must map and close cleanly.
func TestTxRingSetup(t *testing.T) {
	disabled, err := os.ReadFile("/proc/sys/kernel/io_uring_disabled")
	if err != nil {
		t.Skipf("cannot read io_uring_disabled: %v", err)
	}
	if s := strings.TrimSpace(string(disabled)); s != "0" {
		t.Skipf("io_uring disabled by kernel (%s)", s)
	}
	r, err := newTxRing(txRingEntries)
	if err != nil {
		t.Fatalf("newTxRing(%d) with io_uring disabled=0: %v", txRingEntries, err)
	}
	if r.entries < txRingEntries {
		t.Fatalf("ring has %d SQ entries, want at least %d", r.entries, txRingEntries)
	}
	r.close()
}

// TestLinuxUringMultiSocketFlush queues a GSO train on two sockets of one
// worker and flushes both in a single ring submission; every datagram,
// including the short final segment, must arrive byte for byte.
func TestLinuxUringMultiSocketFlush(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	requireRing(t, a)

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

	snapshot := func(fill byte) []byte {
		recs := make([]byte, 700*protocol.StateRecordSize) // 6 full + 1 short datagram
		for i := range recs {
			recs[i] = fill
		}
		d := protocol.AppendState(nil, 1, recs)
		return protocol.AppendTickEnd(d, 1, 1, 0, 0, 0, 0)
	}
	a.SendTickBatch(0, sids[0], 1, nil, snapshot(0xA0))
	a.SendTickBatch(0, sids[1], 1, nil, snapshot(0xB0))

	want := [2][][]byte{
		queuedWire(&a.workers[0].batches[0]),
		queuedWire(&a.workers[0].batches[1]),
	}
	if len(want[0]) != 7 || len(want[1]) != 7 {
		t.Fatalf("queued %d and %d datagrams, want 7 each", len(want[0]), len(want[1]))
	}
	// Both messages are already in the worker's batches; one FlushWorker
	// submits them for both sockets in one io_uring_enter.
	a.FlushWorker(0)

	for i := range conns {
		got := readWire(t, conns[i], len(want[i]))
		for j := range want[i] {
			if !bytes.Equal(got[j], want[i][j]) {
				t.Fatalf("socket %d datagram %d differs", i, j)
			}
			data := decodeData(t, got[j])
			if data.Session != sids[i] || data.Tick != 1 || int(data.Seg) != j || int(data.NSeg) != len(want[i]) {
				t.Fatalf("socket %d datagram %d header = %+v", i, j, data)
			}
		}
	}
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
	}
	if len(a.scratch[0]) != 0 {
		t.Fatalf("scratch holds %d bytes after FlushWorker", len(a.scratch[0]))
	}
}

// TestLinuxUringGSORejection injects the -EIO completion a kernel without
// UDP_SEGMENT returns. The train must be resent plain, byte-identical, with
// GSO turned off for later ticks.
func TestLinuxUringGSORejection(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fds[1])

	a := NewLinuxUDPAdapter(1)
	a.fds[0] = fds[0]
	defer a.Close()
	a.gso.Store(true)
	a.core.padSegs.Store(true)

	const segments = 3
	const lastLen = 137
	buf := make([]byte, (segments-1)*protocol.DGramMax+lastLen)
	for seg := uint8(0); seg < segments; seg++ {
		start := int(seg) * protocol.DGramMax
		end := start + protocol.DGramMax
		if seg == segments-1 {
			end = start + lastLen
		}
		base := buf[start:end]
		protocol.AppendDataHeader(base[:0], 1, 0, 1, 1, seg, segments)
		a.emit(0, 0, addrA, base)
	}
	b := &a.workers[0].batches[0]
	if b.n != 1 || !b.gso || b.segs[0] != segments {
		t.Fatalf("queued %d messages, gso=%t, segs=%d; want one %d-segment train",
			b.n, b.gso, b.segs[0], segments)
	}
	b.msgs[0].Hdr.Name, b.msgs[0].Hdr.Namelen = nil, 0 // connected socketpair

	// The ring would carry this user_data for sock 0, message 0.
	a.handleCQE(0, &ioUringCqe{UserData: 0, Res: -int32(unix.EIO)})

	if a.gso.Load() || a.core.padSegs.Load() {
		t.Fatal("GSO still enabled after the injected rejection")
	}
	got := make([]byte, protocol.DGramMax+1)
	for seg := 0; seg < segments; seg++ {
		wantLen := protocol.DGramMax
		if seg == segments-1 {
			wantLen = lastLen
		}
		n, err := unix.Read(fds[1], got)
		if err != nil {
			t.Fatalf("read fallback segment %d: %v", seg, err)
		}
		if n != wantLen || !bytes.Equal(got[:n], buf[seg*protocol.DGramMax:seg*protocol.DGramMax+wantLen]) {
			t.Fatalf("fallback segment %d: %d bytes, want %d identical bytes", seg, n, wantLen)
		}
	}
	if n, err := unix.Read(fds[1], got); err != unix.EAGAIN {
		t.Fatalf("extra datagram after fallback (%d, %v)", n, err)
	}
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
	}

	// The next tick must queue plain messages, not another tagged train.
	b.reset()
	for seg := uint8(0); seg < segments; seg++ {
		start := int(seg) * protocol.DGramMax
		end := start + protocol.DGramMax
		if seg == segments-1 {
			end = start + lastLen
		}
		base := buf[start:end]
		protocol.AppendDataHeader(base[:0], 1, 0, 2, 1, seg, segments)
		a.emit(0, 0, addrA, base)
	}
	if b.n != segments || b.gso {
		t.Fatalf("next tick queued %d messages, gso=%t; want %d plain", b.n, b.gso, segments)
	}
}

// TestLinuxUringScratchOverflow drives the mid-tick flush through the ring:
// two sockets' queued trains must survive resetScratch and the new tick must
// follow intact.
func TestLinuxUringScratchOverflow(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	requireRing(t, a)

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
		recs := make([]byte, 250*protocol.StateRecordSize) // three datagrams
		for i := range recs {
			recs[i] = fill
		}
		d := protocol.AppendState(nil, tick, recs)
		return protocol.AppendTickEnd(d, tick, 1, 0, 0, 0, 0)
	}

	a.SendTickBatch(0, sids[0], 1, nil, snapshot(1, 0xA0))
	a.SendTickBatch(0, sids[1], 1, nil, snapshot(1, 0xB0))
	want := [2][][]byte{
		queuedWire(&a.workers[0].batches[0]),
		queuedWire(&a.workers[0].batches[1]),
	}
	if len(want[0]) < 2 || len(want[1]) < 2 {
		t.Fatalf("queued %d and %d datagrams, want multi-datagram ticks", len(want[0]), len(want[1]))
	}

	// Less than one session's pack room left forces SendTickBatch to flush
	// this worker through the ring before packing the next tick.
	live := a.scratch[0]
	a.scratch[0] = live[: len(live) : len(live)+maxPackBytes-1]
	a.SendTickBatch(0, sids[0], 2, nil, snapshot(2, 0xC0))

	for i := range conns {
		got := readWire(t, conns[i], len(want[i]))
		for j := range want[i] {
			if !bytes.Equal(got[j], want[i][j]) {
				t.Fatalf("socket %d pre-reset datagram %d differs", i, j)
			}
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
}

// TestLinuxUringFallback clears the worker rings (the state a failed
// io_uring_setup leaves behind) and checks the sendmmsg path is unchanged.
func TestLinuxUringFallback(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	requireRing(t, a)

	// Simulate io_uring_setup returning EPERM: the mappings would never have
	// been created, so close the ones we did make before dropping them.
	rings := make([]*txRing, len(a.workers))
	for w := range a.workers {
		rings[w] = a.workers[w].ring
		a.workers[w].ring = nil
	}
	defer func() {
		for _, r := range rings {
			r.close()
		}
	}()

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(0)})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	sid := handshakeLinux(t, conn)
	a.DrainInbound(nil)

	recs := make([]byte, 700*protocol.StateRecordSize)
	snapshot := protocol.AppendState(nil, 3, recs)
	snapshot = protocol.AppendTickEnd(snapshot, 3, 1, 0, 0, 0, 0)
	a.SendTickBatch(0, sid, 3, nil, snapshot)
	want := queuedWire(&a.workers[0].batches[0])
	a.FlushWorker(0)

	got := readWire(t, conn, len(want))
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("fallback datagram %d differs", i)
		}
	}
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
	}
}

// TestLinuxUringCloseNoFDLeak checks the whole lifecycle releases the ring
// fds and mappings: Start, an empty FlushWorker, then Close.
func TestLinuxUringCloseNoFDLeak(t *testing.T) {
	before := openFDs(t)
	a := NewLinuxUDPAdapter(2)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	requireRing(t, a)
	a.FlushWorker(0)
	a.FlushWorker(1)
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for w := range a.workers {
		if a.workers[w].ring != nil {
			t.Fatalf("worker %d kept its ring after Close", w)
		}
	}
	if after := openFDs(t); after != before {
		t.Fatalf("%d fds before, %d after Close", before, after)
	}
}

// TestLinuxUringMultiChunkFlush queues 200 plain messages on each of three
// loopback sockets: 600 > the 512-entry ring, so one FlushWorker must submit a
// 512 + 88 split and deliver every datagram byte for byte.
func TestLinuxUringMultiChunkFlush(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	requireRing(t, a)

	const sockets, perSock, msgLen = 3, 200, 32
	conns := [sockets]*net.UDPConn{}
	for s := range conns {
		conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(s)})
		if err != nil {
			t.Fatalf("DialUDP %d: %v", s, err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		conns[s] = conn
	}

	// One stable buffer per message, like the pack scratch, so the queued
	// iovecs keep their own bytes until FlushWorker.
	msgs := make([]byte, sockets*perSock*msgLen)
	for s := 0; s < sockets; s++ {
		to := Addr{IP: [4]byte{127, 0, 0, 1}, Port: uint16(conns[s].LocalAddr().(*net.UDPAddr).Port)}
		for i := 0; i < perSock; i++ {
			m := msgs[(s*perSock+i)*msgLen:][:msgLen]
			m[0] = 0x7f // not KindData: emit never merges these into a train
			binary.LittleEndian.PutUint32(m[1:], uint32(i))
			m[5] = byte(s)
			for k := 6; k < msgLen; k++ {
				m[k] = byte(i*7 + k)
			}
			a.emit(0, s, to, m)
		}
		if n := a.workers[0].batches[s].n; n != perSock {
			t.Fatalf("socket %d queued %d messages, want %d (mid-tick flush fired?)", s, n, perSock)
		}
	}
	if queued := sockets * perSock; queued <= int(a.workers[0].ring.entries) {
		t.Fatalf("queued %d messages, want more than the %d-entry ring", queued, a.workers[0].ring.entries)
	}

	a.FlushWorker(0)

	for s := 0; s < sockets; s++ {
		got := readWire(t, conns[s], perSock)
		seen := make([]bool, perSock)
		for _, d := range got {
			if len(d) != msgLen || d[0] != 0x7f || d[5] != byte(s) {
				t.Fatalf("socket %d got %d bytes (%#x, %#x), want a %d-byte socket-%d message",
					s, len(d), d[0], d[5], msgLen, s)
			}
			i := int(binary.LittleEndian.Uint32(d[1:]))
			if i >= perSock || seen[i] {
				t.Fatalf("socket %d message index %d (duplicate or out of range)", s, i)
			}
			seen[i] = true
			if want := msgs[(s*perSock+i)*msgLen:][:msgLen]; !bytes.Equal(d, want) {
				t.Fatalf("socket %d message %d differs", s, i)
			}
		}
	}
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
	}
}

// TestTxRingEnterRetryAndRewind exercises ringEnter's retry loop without the
// kernel: EINTR after consuming one SQE, then EAGAIN, then a hard EIO on the
// next chunk. Retries must submit only tail - sqHead, and abandoned SQEs must
// be credited and rewound out of the ring.
func TestTxRingEnterRetryAndRewind(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	b := &a.workers[0].batches[0]
	b.n = 3
	b.segs[0], b.segs[1], b.segs[2] = 1, 2, 1

	var sqHead, sqTail, cqHead, cqTail uint32
	r := &txRing{
		fd:      -1,
		entries: 8,
		sqHead:  &sqHead, sqTail: &sqTail, sqMask: 7,
		sqArray: make([]uint32, 8), sqes: make([]ioUringSqe, 8),
		cqHead: &cqHead, cqTail: &cqTail, cqMask: 7,
		cqes: make([]ioUringCqe, 8),
	}
	a.workers[0].ring = r
	for i := 0; i < 3; i++ {
		r.push(-1, nil, uint64(i))
	}

	var calls [][2]uint32
	r.enter = func(submit, need uint32) unix.Errno {
		calls = append(calls, [2]uint32{submit, need})
		switch len(calls) {
		case 1:
			sqHead = 1 // one SQE consumed before the signal
			r.cqes[cqTail&r.cqMask] = ioUringCqe{UserData: 0}
			cqTail++
			return unix.EINTR
		case 2:
			return unix.EAGAIN
		default:
			sqHead = 3
			for i := uint32(1); i < 3; i++ {
				r.cqes[cqTail&r.cqMask] = ioUringCqe{UserData: uint64(i)}
				cqTail++
			}
			return 0
		}
	}
	a.ringEnter(0, 3)

	want := [][2]uint32{{3, 3}, {2, 2}, {2, 2}}
	if len(calls) != len(want) {
		t.Fatalf("io_uring_enter called %d times, want %d: %v", len(calls), len(want), calls)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("call %d = %v, want %v (submit must shrink to tail-sqHead)", i, calls[i], want[i])
		}
	}
	if sqHead != 3 || cqHead != 3 || r.tail != 3 || atomic.LoadUint32(&sqTail) != 3 {
		t.Fatalf("after retries: sqHead=%d cqHead=%d tail=%d sqTail=%d, want 3s",
			sqHead, cqHead, r.tail, atomic.LoadUint32(&sqTail))
	}
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("retries counted (%d, %d), want (0, 0)", dropped, errs)
	}

	// A genuine failure must drop the two unconsumed SQEs (1 + 2 datagrams)
	// and rewind the tail to the kernel head.
	b.segs[0], b.segs[1] = 1, 2
	r.push(-1, nil, 0)
	r.push(-1, nil, 1)
	r.enter = func(submit, need uint32) unix.Errno {
		calls = append(calls, [2]uint32{submit, need})
		return unix.EIO
	}
	a.ringEnter(0, 2)
	if r.tail != 3 || atomic.LoadUint32(&sqTail) != 3 {
		t.Fatalf("hard error left tail=%d sqTail=%d, want 3 (rewound to sqHead)",
			r.tail, atomic.LoadUint32(&sqTail))
	}
	if dropped, errs := a.SendStats(); dropped != 3 || errs != 2 {
		t.Fatalf("hard-error accounting = (%d dropped, %d errs), want (3, 2)", dropped, errs)
	}
}

func openFDs(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	return len(ents)
}
