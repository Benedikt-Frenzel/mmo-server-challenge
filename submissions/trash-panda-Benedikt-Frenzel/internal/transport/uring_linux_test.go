//go:build linux

package transport

import (
	"bytes"
	"encoding/binary"
	"net"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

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

func requireDeferredRing(t *testing.T, a *LinuxUDPAdapter) {
	t.Helper()
	requireRing(t, a)
	r, err := newTxRingWithFlags(txRingEntries,
		ioringSetupSingleIssuer|ioringSetupDeferTaskrun|ioringSetupCoopTaskrun)
	if err == unix.EINVAL {
		t.Skipf("kernel rejected SINGLE_ISSUER | DEFER_TASKRUN: %v", err)
	}
	if err != nil {
		t.Fatalf("probe deferred ring: %v", err)
	}
	r.close()
}

func TestLinuxUringSendTickState(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	requireRing(t, a)
	if !a.directSend.Load() {
		t.Skip("direct SEND with sticky GSO unavailable")
	}

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(0)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	sid := handshakeLinux(t, conn)
	const tick = 7
	recs, idx := gridRecords(150), gridIdx(150)
	end := protocol.AppendTickEnd(nil, tick, 1, 2, 3, 0, 0)
	a.SendTickState(0, sid, tick, nil, StateView{GridRec: recs, Idx: idx, TickEnd: end})
	b := &a.workers[0].batches[0]
	if b.n != 1 || !b.gso || b.segs[0] != 2 {
		t.Fatalf("queued %d messages, gso=%t, segments=%d; want one two-segment train", b.n, b.gso, b.segs[0])
	}
	a.FlushWorker(0)
	if !a.directSend.Load() {
		t.Fatal("direct SEND or GSO was rejected")
	}

	first, _ := protocol.AppendDataHeader(nil, sid, 1, tick, 1, 0, 2)
	first = protocol.AppendStateGrid(first, tick, recs, idx[:105])
	first = append(first, make([]byte, protocol.DGramMax-len(first))...)
	last, _ := protocol.AppendDataHeader(nil, sid, 1, tick, 1, 1, 2)
	last = protocol.AppendStateGrid(last, tick, recs, idx[105:])
	last = append(last, end...)
	got := readWire(t, conn, 2)
	for i, want := range [][]byte{first, last} {
		if !bytes.Equal(got[i], want) {
			t.Fatalf("STATE/TICK_END datagram %d differs (got %d bytes, want %d)", i, len(got[i]), len(want))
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
	b.addrs[0].Family = 0 // connected socketpair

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

	// The direct SEND path queued no msghdrs; the sendmmsg fallback must have
	// materialised them before the kernel read the batch.
	if h := &a.workers[0].batches[0].msgs[0].Hdr; h.Iov == nil {
		t.Fatal("sendmmsg fallback did not materialise the lazy msghdr")
	}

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
	if active, total := a.UringRings(); active != 2 || total != 2 {
		t.Fatalf("UringRings = (%d, %d), want (2, 2)", active, total)
	}
	a.FlushWorker(0)
	a.FlushWorker(1)
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if active, total := a.UringRings(); active != 0 || total != 2 {
		t.Fatalf("UringRings after Close = (%d, %d), want (0, 2)", active, total)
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

// TestLinuxUringMultiChunkFlush queues 400 messages on each of three loopback
// sockets: 1200 > the 1024-entry ring, so one FlushWorker must submit a
// 1024 + 176 split and deliver every datagram byte for byte. Each message is
// the first segment of a three-segment tick, so its batch stays open and emit
// does not aggregate-flush before FlushWorker.
func TestLinuxUringMultiChunkFlush(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	requireRing(t, a)

	const sockets, perSock, msgLen = 3, 400, 32
	conns := [sockets]*net.UDPConn{}
	for s := range conns {
		conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(s)})
		if err != nil {
			t.Fatalf("DialUDP %d: %v", s, err)
		}
		defer conn.Close()
		_ = conn.SetReadBuffer(4 << 20)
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
			protocol.AppendDataHeader(m[:0], 1, 0, 1, 1, 0, 3) // open train: never merges
			binary.LittleEndian.PutUint32(m[protocol.DataHdr:], uint32(i))
			m[protocol.DataHdr+4] = byte(s)
			for k := protocol.DataHdr + 5; k < msgLen; k++ {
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
			if len(d) != msgLen || d[0] != protocol.KindData || d[protocol.DataHdr+4] != byte(s) {
				t.Fatalf("socket %d got %d bytes (%#x, %#x), want a %d-byte socket-%d message",
					s, len(d), d[0], d[protocol.DataHdr+4], msgLen, s)
			}
			i := int(binary.LittleEndian.Uint32(d[protocol.DataHdr:]))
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
		r.push(a, 0, b, i, false)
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
	r.push(a, 0, b, 0, false)
	r.push(a, 0, b, 1, false)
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

// TestLinuxUringBackpressure fills a blocking DGRAM socketpair to EAGAIN,
// then sends 300 messages through both the mid-tick ringSubmit (256) and
// end-of-tick ringSubmitAll (44) paths. Draining after 150 ms must deliver
// every datagram once with waits > 0 and zero drops/errors; Stop() must
// unblock promptly and drop the unsent datagrams cleanly.
func TestLinuxUringBackpressure(t *testing.T) {
	for _, mode := range []struct {
		name             string
		direct, shutdown bool
	}{
		{"sendmsg/resume", false, false},
		{"sendmsg/shutdown", false, true},
		{"direct/resume", true, false},
		{"direct/shutdown", true, true},
	} {
		name, shutdown := mode.name, mode.shutdown
		t.Run(name, func(t *testing.T) {
			fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(fds[1])
			_ = unix.SetsockoptInt(fds[0], unix.SOL_SOCKET, unix.SO_SNDBUF, 4096)

			a := NewLinuxUDPAdapter(1)
			a.fds[0] = fds[0]
			a.initRings()
			defer a.Close()
			requireRing(t, a)
			if mode.direct {
				a.stickyGSO.Store(true) // connected socketpair sends plain datagrams
				a.directSend.Store(true)
				a.emit(0, 0, addrA, []byte{1})
				a.workers[0].batches[0].addrs[0].Family = 0 // connected socketpair
				a.FlushWorker(0)
				if !a.directSend.Load() {
					t.Skip("direct SEND unavailable")
				}
				var probe [1]byte
				if _, _, err := unix.Recvfrom(fds[1], probe[:], unix.MSG_DONTWAIT); err != nil {
					t.Fatal(err)
				}
			}

			const msgLen = 1024
			const total = sendBatchCap + 44
			filler := make([]byte, msgLen)
			filler[0] = 0xff
			fillers := 0
			for ; ; fillers++ {
				if err := unix.Sendto(fds[0], filler, unix.MSG_DONTWAIT, nil); err == unix.EAGAIN {
					break
				} else if err != nil {
					t.Fatal(err)
				}
			}

			msgs := make([]byte, total*msgLen)
			for i := 0; i < total; i++ {
				m := msgs[i*msgLen:][:msgLen]
				m[0] = 0x7f
				binary.LittleEndian.PutUint32(m[1:], uint32(i))
				for k := 5; k < msgLen; k++ {
					m[k] = byte(i*13 + k)
				}
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				b := &a.workers[0].batches[0]
				for i := 0; i < sendBatchCap-1; i++ {
					a.emit(0, 0, addrA, msgs[i*msgLen:][:msgLen])
					b.addrs[i].Family = 0 // connected socketpair
				}
				// The last slot triggers the mid-tick ringSubmit path without
				// an AF_INET destination.
				last := sendBatchCap - 1
				b.iovs[last] = unix.Iovec{Base: &msgs[last*msgLen], Len: msgLen}
				b.segs[last] = 1
				b.n = sendBatchCap
				a.flushBatch(0, 0)

				// Remaining 44 go through end-of-tick ringSubmitAll.
				for i := sendBatchCap; i < total; i++ {
					idx := b.n
					a.emit(0, 0, addrA, msgs[i*msgLen:][:msgLen])
					b.addrs[idx].Family = 0 // connected socketpair
				}
				a.FlushWorker(0)
			}()
			defer func() {
				a.Stop()
				<-done
				if mode.direct && !a.directSend.Load() {
					t.Error("direct SEND was rejected")
				}
			}()

			select {
			case <-done:
				t.Fatal("a full socket discarded the io_uring batch")
			case <-time.After(150 * time.Millisecond):
			}

			// Direct SEND queued no msghdrs; the EAGAIN path must have
			// materialised each one it retried through sendmmsg.
			checkLazyHdr := func() {
				if !mode.direct {
					return
				}
				b := &a.workers[0].batches[0]
				for i := 0; i < sendBatchCap; i++ {
					if b.iovs[i].Base != nil && b.msgs[i].Hdr.Iov == &b.iovs[i] {
						return
					}
				}
				t.Fatal("EAGAIN backpressure did not materialise a lazy msghdr")
			}

			if shutdown {
				a.Stop()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Fatal("io_uring backpressure did not unblock on Stop")
				}
				checkLazyHdr()
				if dropped, errs := a.SendStats(); dropped != total || errs != 0 {
					t.Fatalf("SendStats = (%d, %d), want (%d, 0)", dropped, errs, total)
				}
				if waits, nanos := a.SendWaitStats(); waits == 0 || nanos == 0 {
					t.Fatalf("SendWaitStats = (%d, %d), want waits > 0", waits, nanos)
				}
				return
			}

			// Drain asynchronously after the backpressure wait.
			buf := make([]byte, msgLen+1)
			pfd := []unix.PollFd{{Fd: int32(fds[1]), Events: unix.POLLIN}}
			seen := make([]bool, total)
			gotFillers, gotMsgs := 0, 0
			deadline := time.Now().Add(5 * time.Second)
			for gotFillers < fillers || gotMsgs < total {
				if time.Now().After(deadline) {
					t.Fatalf("timed out draining: fillers %d/%d, msgs %d/%d", gotFillers, fillers, gotMsgs, total)
				}
				n, _, err := unix.Recvfrom(fds[1], buf, unix.MSG_DONTWAIT)
				if err == unix.EAGAIN {
					_, _ = unix.Poll(pfd, 50)
					continue
				}
				if err != nil {
					t.Fatalf("read socketpair: %v", err)
				}
				if n != msgLen {
					t.Fatalf("got %d bytes, want %d", n, msgLen)
				}
				if buf[0] == 0xff {
					gotFillers++
					continue
				}
				if buf[0] != 0x7f {
					t.Fatalf("unexpected tag %#x", buf[0])
				}
				idx := int(binary.LittleEndian.Uint32(buf[1:]))
				if idx >= total || seen[idx] {
					t.Fatalf("message index %d duplicate or out of range", idx)
				}
				seen[idx] = true
				if !bytes.Equal(buf[:n], msgs[idx*msgLen:][:msgLen]) {
					t.Fatalf("message %d payload corrupted", idx)
				}
				gotMsgs++
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("sender did not finish after draining")
			}
			checkLazyHdr()
			if n, _, err := unix.Recvfrom(fds[1], buf, unix.MSG_DONTWAIT); err != unix.EAGAIN {
				t.Fatalf("extra datagram after drain (%d, %v)", n, err)
			}
			if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
				t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
			}
			if waits, nanos := a.SendWaitStats(); waits == 0 || nanos == 0 {
				t.Fatalf("SendWaitStats = (%d, %d), want waits > 0", waits, nanos)
			}
		})
	}
}

// TestLinuxMidTickAutoFlush512 emits a full batch plus 44 single-datagram
// messages on one (worker, socket) across both the io_uring and sendmmsg paths,
// proving the 512-message mid-tick auto-flush delivers every datagram while
// keeping the worker's scratch valid until FlushWorker. With a ring the flush
// also submits the other sockets' batches in the same cross-port enter.
func TestLinuxMidTickAutoFlush512(t *testing.T) {
	for _, useRing := range []bool{true, false} {
		name := "sendmmsg"
		if useRing {
			name = "io_uring"
		}
		t.Run(name, func(t *testing.T) {
			a := NewLinuxUDPAdapter(1)
			if err := a.Start(0); err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer a.Close()
			if useRing {
				requireRing(t, a)
			} else {
				a.closeRings()
			}

			conns := [2]*net.UDPConn{}
			addrs := [2]Addr{}
			for s := range conns {
				conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(s)})
				if err != nil {
					t.Fatalf("DialUDP %d: %v", s, err)
				}
				defer conn.Close()
				_ = conn.SetReadBuffer(4 << 20)
				if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
					t.Fatal(err)
				}
				conns[s] = conn
				addrs[s] = Addr{IP: [4]byte{127, 0, 0, 1}, Port: uint16(conn.LocalAddr().(*net.UDPAddr).Port)}
			}

			// Queue a sentinel on socket 1 in worker scratch first: socket 0's
			// mid-tick flush at 512 must leave the scratch intact, and with a
			// ring it flushes socket 1 in the same enter.
			const msgLen = 32
			const total = sendBatchCap + 44
			sentinel := make([]byte, msgLen)
			sentinel[0] = 0x7e
			for k := 1; k < msgLen; k++ {
				sentinel[k] = byte(0xa0 + k)
			}
			off := len(a.scratch[0])
			a.scratch[0] = append(a.scratch[0], sentinel...)
			a.emit(0, 1, addrs[1], a.scratch[0][off:off+msgLen])

			want := make([][]byte, total)
			flushAt := sendBatchCap - 1
			if useRing {
				// The sentinel on socket 1 also counts toward the aggregate
				// cap, so the ring cross-port flush fires one message earlier.
				flushAt = sendBatchCap - 2
			}
			for i := 0; i < total; i++ {
				off := len(a.scratch[0])
				a.scratch[0] = append(a.scratch[0], make([]byte, msgLen)...)
				m := a.scratch[0][off : off+msgLen]
				m[0] = 0x7f
				binary.LittleEndian.PutUint32(m[1:], uint32(i))
				for k := 5; k < msgLen; k++ {
					m[k] = byte(i*11 + k)
				}
				cp := append([]byte(nil), m...)
				want[i] = cp
				a.emit(0, 0, addrs[0], m)
				if i == flushAt {
					if a.workers[0].batches[0].n != 0 {
						t.Fatalf("mid-tick auto-flush did not reset batch 0 at %d", flushAt)
					}
					// The ring path flushes every socket of the worker; the
					// sendmmsg path only the socket whose batch is full.
					want1 := 1
					if useRing {
						want1 = 0
					}
					if got := a.workers[0].batches[1].n; got != want1 {
						t.Fatalf("mid-tick flush left batch 1 at n=%d, want %d", got, want1)
					}
					if want := (i + 2) * msgLen; len(a.scratch[0]) != want {
						t.Fatalf("mid-tick auto-flush reset scratch early: len=%d, want %d", len(a.scratch[0]), want)
					}
				}
			}

			if got, wantRemain := a.workers[0].batches[0].n, total-(flushAt+1); got != wantRemain {
				t.Fatalf("batch 0 queued %d after %d emits, want %d", got, total, wantRemain)
			}
			if got := len(a.scratch[0]); got != (1+total)*msgLen {
				t.Fatalf("scratch len = %d before FlushWorker, want %d", got, (1+total)*msgLen)
			}

			a.FlushWorker(0)
			if len(a.scratch[0]) != 0 {
				t.Fatalf("scratch len = %d after FlushWorker, want 0", len(a.scratch[0]))
			}

			got0 := readWire(t, conns[0], total)
			seen := make([]bool, total)
			for _, d := range got0 {
				if len(d) != msgLen || d[0] != 0x7f {
					t.Fatalf("socket 0 got unexpected datagram len=%d tag=%#x", len(d), d[0])
				}
				idx := int(binary.LittleEndian.Uint32(d[1:]))
				if idx >= total || seen[idx] {
					t.Fatalf("socket 0 message index %d duplicate or out of range", idx)
				}
				seen[idx] = true
				if !bytes.Equal(d, want[idx]) {
					t.Fatalf("socket 0 message %d payload differs", idx)
				}
			}
			got1 := readWire(t, conns[1], 1)
			if !bytes.Equal(got1[0], sentinel) {
				t.Fatalf("socket 1 sentinel corrupted across socket 0 mid-tick flush")
			}
			if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
				t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
			}
		})
	}
}

// TestTxRingEnterBoundedRetryAndInFlightDrain checks the two ringEnter
// hardening paths: bounded zero-progress ENOMEM/EAGAIN retries (plus early
// shutdown exit) and draining already-consumed SQEs on a hard error before
// returning.
func TestTxRingEnterBoundedRetryAndInFlightDrain(t *testing.T) {
	newMockRing := func(a *LinuxUDPAdapter) (*txRing, *uint32, *uint32, *uint32, *uint32) {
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
		return r, &sqHead, &sqTail, &cqHead, &cqTail
	}

	t.Run("bounded_enomem", func(t *testing.T) {
		a := NewLinuxUDPAdapter(1)
		b := &a.workers[0].batches[0]
		b.n = 2
		b.segs[0], b.segs[1] = 1, 3
		r, _, sqTail, _, _ := newMockRing(a)
		r.push(a, 0, b, 0, false)
		r.push(a, 0, b, 1, false)

		calls := 0
		r.enter = func(submit, need uint32) unix.Errno {
			calls++
			return unix.ENOMEM
		}
		a.ringEnter(0, 2)
		if calls != ringMaxEmptyRetries {
			t.Fatalf("enter called %d times, want %d", calls, ringMaxEmptyRetries)
		}
		if r.tail != 0 || atomic.LoadUint32(sqTail) != 0 {
			t.Fatalf("tail=%d sqTail=%d, want 0", r.tail, atomic.LoadUint32(sqTail))
		}
		if dropped, errs := a.SendStats(); dropped != 4 || errs != 2 {
			t.Fatalf("SendStats = (%d, %d), want (4, 2)", dropped, errs)
		}
	})

	t.Run("closed_breaks_early", func(t *testing.T) {
		a := NewLinuxUDPAdapter(1)
		b := &a.workers[0].batches[0]
		b.n = 2
		b.segs[0], b.segs[1] = 1, 1
		r, _, _, _, _ := newMockRing(a)
		r.push(a, 0, b, 0, false)
		r.push(a, 0, b, 1, false)
		a.Stop()

		calls := 0
		r.enter = func(submit, need uint32) unix.Errno {
			calls++
			return unix.EAGAIN
		}
		a.ringEnter(0, 2)
		if calls != 1 {
			t.Fatalf("closed ringEnter retried %d times, want 1", calls)
		}
		if dropped, errs := a.SendStats(); dropped != 2 || errs != 2 {
			t.Fatalf("SendStats = (%d, %d), want (2, 2)", dropped, errs)
		}
	})

	t.Run("hard_error_drains_in_flight", func(t *testing.T) {
		a := NewLinuxUDPAdapter(1)
		b := &a.workers[0].batches[0]
		b.n = 3
		b.segs[0], b.segs[1], b.segs[2] = 1, 2, 1
		r, sqHead, sqTail, cqHead, cqTail := newMockRing(a)
		for i := 0; i < 3; i++ {
			r.push(a, 0, b, i, false)
		}

		var calls [][2]uint32
		r.enter = func(submit, need uint32) unix.Errno {
			calls = append(calls, [2]uint32{submit, need})
			switch len(calls) {
			case 1:
				// Kernel consumed 1 SQE (still in flight, no CQE yet) then failed with EIO.
				*sqHead = 1
				return unix.EIO
			case 2:
				// Drain call: submit must be 0, need must be 1; post the in-flight CQE.
				r.cqes[*cqTail&r.cqMask] = ioUringCqe{UserData: 0}
				*cqTail++
				return 0
			default:
				t.Errorf("unexpected extra enter call %d: (%d, %d)", len(calls), submit, need)
				return unix.EBADF
			}
		}
		a.ringEnter(0, 3)

		want := [][2]uint32{{3, 3}, {0, 1}}
		if len(calls) != len(want) || calls[0] != want[0] || calls[1] != want[1] {
			t.Fatalf("calls = %v, want %v", calls, want)
		}
		if r.tail != 1 || atomic.LoadUint32(sqTail) != 1 || *cqHead != 1 {
			t.Fatalf("post-drain state: tail=%d sqTail=%d cqHead=%d, want 1s",
				r.tail, atomic.LoadUint32(sqTail), *cqHead)
		}
		// Only the 2 unconsumed SQEs (segs 2 + 1 = 3) are dropped; SQE 0 succeeded.
		if dropped, errs := a.SendStats(); dropped != 3 || errs != 2 {
			t.Fatalf("SendStats = (%d, %d), want (3, 2)", dropped, errs)
		}
	})

	t.Run("hard_error_drain_ebadf_breaks", func(t *testing.T) {
		a := NewLinuxUDPAdapter(1)
		b := &a.workers[0].batches[0]
		b.n = 2
		b.segs[0], b.segs[1] = 1, 1
		r, sqHead, _, _, _ := newMockRing(a)
		r.push(a, 0, b, 0, false)
		r.push(a, 0, b, 1, false)

		calls := 0
		r.enter = func(submit, need uint32) unix.Errno {
			calls++
			if calls == 1 {
				*sqHead = 1
				return unix.EIO
			}
			return unix.EBADF
		}
		a.ringEnter(0, 2)
		if calls != 2 {
			t.Fatalf("drain with EBADF called enter %d times, want 2", calls)
		}
		if dropped, errs := a.SendStats(); dropped != 1 || errs != 1 {
			t.Fatalf("SendStats = (%d, %d), want (1, 1)", dropped, errs)
		}
	})
}

func openFDs(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	return len(ents)
}

// The fixed and sticky tests below share one synthetic tick shape: a short
// plain datagram plus a three-segment GSO train whose last segment is short.
const (
	testTrainSegs = 3
	testTrainLast = 137
)

// testTrain builds the contiguous scratch a packed multi-segment tick would
// occupy: two full DGramMax segments and a short final one.
func testTrain(sid uint32) []byte {
	buf := make([]byte, (testTrainSegs-1)*protocol.DGramMax+testTrainLast)
	for seg := 0; seg < testTrainSegs; seg++ {
		start := seg * protocol.DGramMax
		end := start + protocol.DGramMax
		if seg == testTrainSegs-1 {
			end = start + testTrainLast
		}
		base := buf[start:end]
		for k := protocol.DataHdr; k < len(base); k++ {
			base[k] = byte(seg + 1)
		}
		protocol.AppendDataHeader(base[:0], sid, 0, 1, 1, uint8(seg), testTrainSegs)
	}
	return buf
}

// emitPlainAndTrain queues one short datagram and one GSO train on a socket.
func emitPlainAndTrain(a *LinuxUDPAdapter, sock int, to Addr, plain, train []byte) {
	a.emit(0, sock, to, plain)
	for seg := 0; seg < testTrainSegs; seg++ {
		start := seg * protocol.DGramMax
		end := start + protocol.DGramMax
		if seg == testTrainSegs-1 {
			end = start + testTrainLast
		}
		a.emit(0, sock, to, train[start:end])
	}
}

// checkPlainAndTrain reads back what emitPlainAndTrain queued and checks every
// datagram byte for byte.
func checkPlainAndTrain(t *testing.T, conn *net.UDPConn, plain, train []byte, sid uint32) {
	t.Helper()
	got := readWire(t, conn, 1+testTrainSegs)
	if !bytes.Equal(got[0], plain) {
		t.Fatalf("plain datagram differs")
	}
	for seg := 0; seg < testTrainSegs; seg++ {
		wantLen := protocol.DGramMax
		if seg == testTrainSegs-1 {
			wantLen = testTrainLast
		}
		off := seg * protocol.DGramMax
		if !bytes.Equal(got[1+seg], train[off:off+wantLen]) {
			t.Fatalf("train segment %d differs", seg)
		}
		data := decodeData(t, got[1+seg])
		if data.Session != sid || data.Tick != 1 || int(data.Seg) != seg || int(data.NSeg) != testTrainSegs {
			t.Fatalf("train segment %d header = %+v", seg, data)
		}
	}
}

// TestLinuxUringFixedDirectSend drives the steady-state path end to end:
// registered files and IORING_OP_SEND with addr2 while the socket-level
// UDP_SEGMENT splits a train, on two loopback sockets at once.
func TestLinuxUringFixedDirectSend(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	requireRing(t, a)
	if !a.stickyGSO.Load() || !a.directSend.Load() {
		t.Fatalf("sticky GSO/direct send off (sticky=%t direct=%t)", a.stickyGSO.Load(), a.directSend.Load())
	}
	if fixed, total := a.FixedFiles(); fixed != total || total != 1 {
		t.Fatalf("FixedFiles = (%d, %d), want (1, 1)", fixed, total)
	}
	if mode := a.SendMode(); mode != "direct" {
		t.Fatalf("SendMode = %q, want direct", mode)
	}
	// The ABI offsets this file assumes: addr2 at 8, addr_len at 44.
	if off := unsafe.Offsetof(ioUringSqe{}.Addr2); off != 8 {
		t.Fatalf("Addr2 offset = %d, want 8", off)
	}
	if off := unsafe.Offsetof(ioUringSqe{}.AddrLen); off != 44 {
		t.Fatalf("AddrLen offset = %d, want 44", off)
	}

	const sockets = 2
	conns := make([]*net.UDPConn, sockets)
	addrs := make([]Addr, sockets)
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
		addrs[s] = Addr{IP: [4]byte{127, 0, 0, 1}, Port: uint16(conn.LocalAddr().(*net.UDPAddr).Port)}
	}

	plain := make([]byte, 100)
	for i := range plain {
		plain[i] = byte(0x40 + i)
	}
	trains := make([][]byte, sockets)
	for s := 0; s < sockets; s++ {
		trains[s] = testTrain(uint32(s + 1))
		emitPlainAndTrain(a, s, addrs[s], plain, trains[s])
	}
	a.FlushWorker(0)
	for s := 0; s < sockets; s++ {
		checkPlainAndTrain(t, conns[s], plain, trains[s], uint32(s+1))
	}
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
	}
	if !a.directSend.Load() {
		t.Fatal("the kernel rejected the direct SEND path")
	}

	// One direct, fixed-file push must name the socket by index and carry the
	// destination sockaddr in addr2.
	b := &txBatch{
		iovs:  []unix.Iovec{{Base: &plain[0], Len: uint64(len(plain))}},
		addrs: []unix.RawSockaddrInet4{{Family: unix.AF_INET, Addr: addrs[0].IP}},
		msgs:  make([]unix.Mmsghdr, 1),
		segs:  []uint8{1},
	}
	b.msgs[0].Hdr.Name = (*byte)(unsafe.Pointer(&b.addrs[0]))
	b.msgs[0].Hdr.Namelen = unix.SizeofSockaddrInet4
	r := &txRing{fixedFiles: true, sqMask: 3, sqes: make([]ioUringSqe, 4), sqArray: make([]uint32, 4)}
	r.push(a, 3, b, 0, true)
	sqe := r.sqes[0]
	if sqe.Opcode != ioringOpSend || sqe.Flags != iosqeFixedFile || sqe.Fd != 3 {
		t.Fatalf("SQE = opcode %d flags %#x fd %d, want SEND, fixed file, fd 3",
			sqe.Opcode, sqe.Flags, sqe.Fd)
	}
	if sqe.Addr != uint64(uintptr(unsafe.Pointer(&plain[0]))) || sqe.Len != uint32(len(plain)) {
		t.Fatalf("SQE buffer = %#x/%d, want %#x/%d", sqe.Addr, sqe.Len,
			uintptr(unsafe.Pointer(&plain[0])), len(plain))
	}
	if sqe.Addr2 != uint64(uintptr(unsafe.Pointer(&b.addrs[0]))) ||
		sqe.AddrLen != uint16(unix.SizeofSockaddrInet4) {
		t.Fatalf("SQE destination = %#x/%d, want the sockaddr and %d",
			sqe.Addr2, sqe.AddrLen, unix.SizeofSockaddrInet4)
	}
	if sqe.MsgFlags != uint32(unix.MSG_DONTWAIT) || sqe.Ioprio != 0 {
		t.Fatalf("SQE msg_flags/ioprio = %#x/%d, want MSG_DONTWAIT/0", sqe.MsgFlags, sqe.Ioprio)
	}
}

// TestLinuxUringIntactTrainAtCap queues 511 plain messages and then a
// three-segment train as message 512: the batch must stay open until the
// train's last segment, so the train is submitted as one intact GSO SQE.
func TestLinuxUringIntactTrainAtCap(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	a.gso.Store(true)
	a.stickyGSO.Store(true)
	a.directSend.Store(true)
	b := &a.workers[0].batches[0]

	const entries = 1024
	var sqHead, sqTail, cqHead, cqTail uint32
	r := &txRing{
		fd: -1, entries: entries,
		sqHead: &sqHead, sqTail: &sqTail, sqMask: entries - 1,
		sqArray: make([]uint32, entries), sqes: make([]ioUringSqe, entries),
		cqHead: &cqHead, cqTail: &cqTail, cqMask: entries - 1,
		cqes: make([]ioUringCqe, entries),
	}
	a.workers[0].ring = r
	var pushed []ioUringSqe
	r.enter = func(submit, need uint32) unix.Errno {
		tail := atomic.LoadUint32(&sqTail)
		for h := atomic.LoadUint32(&sqHead); h != tail; h++ {
			pushed = append(pushed, r.sqes[h&r.sqMask])
		}
		for n := uint32(0); n < need; n++ {
			r.cqes[cqTail&r.cqMask] = ioUringCqe{Res: 1}
			cqTail++
		}
		atomic.StoreUint32(&sqHead, tail)
		return 0
	}

	msg := make([]byte, 32)
	msg[0] = 0x7f
	for i := 0; i < sendBatchCap-1; i++ {
		a.emit(0, 0, addrA, msg)
	}
	if b.n != sendBatchCap-1 {
		t.Fatalf("queued %d plain messages, want %d", b.n, sendBatchCap-1)
	}

	train := testTrain(9)
	a.emit(0, 0, addrA, train[:protocol.DGramMax])
	if b.n != sendBatchCap || !b.open {
		t.Fatalf("after segment 0: n=%d open=%t, want a full open train", b.n, b.open)
	}
	a.emit(0, 0, addrA, train[protocol.DGramMax:2*protocol.DGramMax])
	if b.n != sendBatchCap || !b.open || !b.gso || b.segs[sendBatchCap-1] != 2 {
		t.Fatalf("after segment 1: n=%d open=%t gso=%t segs=%d, want still open at segment 2",
			b.n, b.open, b.gso, b.segs[sendBatchCap-1])
	}
	a.emit(0, 0, addrA, train[2*protocol.DGramMax:])
	if b.n != 0 {
		t.Fatalf("train closed but batch still holds %d messages", b.n)
	}
	if len(pushed) != sendBatchCap {
		t.Fatalf("flushed %d SQEs, want %d", len(pushed), sendBatchCap)
	}
	last := pushed[len(pushed)-1]
	if last.Opcode != ioringOpSend || last.Len != uint32(2*protocol.DGramMax+testTrainLast) {
		t.Fatalf("last SQE = opcode %d len %d, want one %d-byte SEND",
			last.Opcode, last.Len, 2*protocol.DGramMax+testTrainLast)
	}
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
	}
}

// TestLinuxUringFixedFilesFallback clears the registration flag (the state a
// rejected IORING_REGISTER_FILES leaves) and checks fixed and plain messages
// still go out with the real fd.
func TestLinuxUringFixedFilesFallback(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	requireRing(t, a)
	for w := range a.workers {
		a.workers[w].ring.fixedFiles = false
	}
	if fixed, _ := a.FixedFiles(); fixed != 0 {
		t.Fatalf("FixedFiles = %d after clearing, want 0", fixed)
	}

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(0)})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	to := Addr{IP: [4]byte{127, 0, 0, 1}, Port: uint16(conn.LocalAddr().(*net.UDPAddr).Port)}
	plain := bytes.Repeat([]byte{0x5a}, 64)
	train := testTrain(4)
	emitPlainAndTrain(a, 0, to, plain, train)
	a.FlushWorker(0)

	checkPlainAndTrain(t, conn, plain, train, 4)
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
	}
}

// TestLinuxUringSendmsgFallback turns the direct path off (the state a kernel
// without SEND-with-addr2 leaves) and checks IORING_OP_SENDMSG still delivers
// both a plain message and a cmsg-tagged train.
func TestLinuxUringSendmsgFallback(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	requireRing(t, a)
	if !a.directSend.Load() {
		t.Skip("host kernel refused the direct SEND path; SENDMSG fallback is the default")
	}
	a.directSend.Store(false)
	if mode := a.SendMode(); mode != "sendmsg" {
		t.Fatalf("SendMode = %q, want sendmsg", mode)
	}

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(1)})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	to := Addr{IP: [4]byte{127, 0, 0, 1}, Port: uint16(conn.LocalAddr().(*net.UDPAddr).Port)}
	plain := bytes.Repeat([]byte{0x5b}, 64)
	train := testTrain(5)
	emitPlainAndTrain(a, 1, to, plain, train)
	a.FlushWorker(0)

	checkPlainAndTrain(t, conn, plain, train, 5)
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
	}
}

// TestLinuxUringDirectSendRejected injects the -EINVAL a kernel without
// IORING_OP_SEND-with-addr2 returns for a plain message: the direct path must
// switch off and the message must still go out through sendmmsg.
func TestLinuxUringDirectSendRejected(t *testing.T) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	a := NewLinuxUDPAdapter(1)
	a.fds[0] = pair[0]
	a.initRings()
	defer a.Close()
	defer unix.Close(pair[1])
	requireRing(t, a)
	a.stickyGSO.Store(true)
	a.directSend.Store(true)

	plain := make([]byte, 64)
	for i := range plain {
		plain[i] = byte(0x70 + i)
	}
	a.emit(0, 0, addrA, plain)
	b := &a.workers[0].batches[0]
	b.addrs[0].Family = 0 // connected socketpair

	a.handleCQE(0, &ioUringCqe{Res: -int32(unix.EINVAL)})

	if a.directSend.Load() {
		t.Fatal("direct send still on after the kernel refused it")
	}
	if b.msgs[0].Hdr.Iov == nil {
		t.Fatal("lazy msghdr was not materialised on the direct-send rejection path")
	}
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
	}
	got := make([]byte, len(plain)+1)
	n, err := unix.Read(pair[1], got)
	if err != nil {
		t.Fatalf("read resent message: %v", err)
	}
	if n != len(plain) || !bytes.Equal(got[:n], plain) {
		t.Fatalf("resent message = %d bytes, want %d identical", n, len(plain))
	}
	if n, err := unix.Read(pair[1], got); err != unix.EAGAIN {
		t.Fatalf("extra datagram after resend (%d, %v)", n, err)
	}
}

// TestLinuxUringStickyGSORejection injects the -EIO a kernel returns when it
// cannot split a socket-level UDP_SEGMENT train: GSO, sticky GSO and the
// direct path all switch off, and sendPlain delivers every segment.
func TestLinuxUringStickyGSORejection(t *testing.T) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	a := NewLinuxUDPAdapter(1)
	a.fds[0] = pair[0]
	a.initRings()
	defer a.Close()
	defer unix.Close(pair[1])
	requireRing(t, a)
	a.gso.Store(true)
	a.core.padSegs.Store(true)
	a.stickyGSO.Store(true)
	a.directSend.Store(true)

	train := testTrain(6)
	for seg := 0; seg < testTrainSegs; seg++ {
		start := seg * protocol.DGramMax
		end := start + protocol.DGramMax
		if seg == testTrainSegs-1 {
			end = start + testTrainLast
		}
		a.emit(0, 0, addrA, train[start:end])
	}
	b := &a.workers[0].batches[0]
	if b.n != 1 || !b.gso || b.segs[0] != testTrainSegs {
		t.Fatalf("queued %d messages, gso=%t, segs=%d; want one %d-segment train",
			b.n, b.gso, b.segs[0], testTrainSegs)
	}
	b.addrs[0].Family = 0 // connected socketpair

	a.handleCQE(0, &ioUringCqe{Res: -int32(unix.EIO)})

	if a.gso.Load() || a.core.padSegs.Load() || a.stickyGSO.Load() || a.directSend.Load() {
		t.Fatalf("after rejection: gso=%t padSegs=%t sticky=%t direct=%t, want all off",
			a.gso.Load(), a.core.padSegs.Load(), a.stickyGSO.Load(), a.directSend.Load())
	}
	if b.msgs[0].Hdr.Iov == nil {
		t.Fatal("lazy msghdr was not materialised on the GSO rejection path")
	}
	got := make([]byte, protocol.DGramMax+1)
	for seg := 0; seg < testTrainSegs; seg++ {
		wantLen := protocol.DGramMax
		if seg == testTrainSegs-1 {
			wantLen = testTrainLast
		}
		n, err := unix.Read(pair[1], got)
		if err != nil {
			t.Fatalf("read fallback segment %d: %v", seg, err)
		}
		off := seg * protocol.DGramMax
		if n != wantLen || !bytes.Equal(got[:n], train[off:off+wantLen]) {
			t.Fatalf("fallback segment %d: %d bytes, want %d identical bytes", seg, n, wantLen)
		}
	}
	if n, err := unix.Read(pair[1], got); err != unix.EAGAIN {
		t.Fatalf("extra datagram after fallback (%d, %v)", n, err)
	}
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
	}
}

// checkTrain reads one train's worth of datagrams and compares them byte for
// byte with the contiguous scratch.
func checkTrain(t *testing.T, conn *net.UDPConn, train []byte) {
	t.Helper()
	got := readWire(t, conn, testTrainSegs)
	for seg := 0; seg < testTrainSegs; seg++ {
		wantLen := protocol.DGramMax
		if seg == testTrainSegs-1 {
			wantLen = testTrainLast
		}
		off := seg * protocol.DGramMax
		if !bytes.Equal(got[seg], train[off:off+wantLen]) {
			t.Fatalf("train segment %d differs", seg)
		}
	}
}

// TestLinuxUringFullBatchTrainNotContinued queues 255 plain messages and
// segment 0 of a train as message 256, then turns GSO off so the train cannot
// continue. The next segment must flush the full batch instead of writing slot
// 257, and every datagram must still arrive byte for byte.
func TestLinuxUringFullBatchTrainNotContinued(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	requireRing(t, a)
	if !a.stickyGSO.Load() || !a.directSend.Load() {
		t.Skip("sticky GSO/direct send unavailable; the plain paths are covered separately")
	}

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(0)})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer conn.Close()
	_ = conn.SetReadBuffer(4 << 20)
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	to := Addr{IP: [4]byte{127, 0, 0, 1}, Port: uint16(conn.LocalAddr().(*net.UDPAddr).Port)}
	train := testTrain(11)

	want := make([][]byte, 0, sendBatchCap+testTrainSegs)
	for i := 0; i < sendBatchCap-1; i++ {
		m := make([]byte, 32)
		m[0] = 0x7f
		binary.LittleEndian.PutUint32(m[1:], uint32(i))
		for k := 5; k < len(m); k++ {
			m[k] = byte(i*7 + k)
		}
		a.emit(0, 0, to, m)
		want = append(want, m)
	}
	b := &a.workers[0].batches[0]
	a.emit(0, 0, to, train[:protocol.DGramMax])
	if b.n != sendBatchCap || !b.open {
		t.Fatalf("queued n=%d open=%t, want a full batch with an open train", b.n, b.open)
	}

	// The train cannot continue after this: the next segment must flush the
	// 256 queued messages before taking slot 0.
	a.disableGSO()
	a.emit(0, 0, to, train[protocol.DGramMax:2*protocol.DGramMax])
	a.emit(0, 0, to, train[2*protocol.DGramMax:])
	a.FlushWorker(0)

	for seg := 0; seg < testTrainSegs; seg++ {
		start := seg * protocol.DGramMax
		end := start + protocol.DGramMax
		if seg == testTrainSegs-1 {
			end = start + testTrainLast
		}
		want = append(want, train[start:end])
	}
	got := readWire(t, conn, len(want))
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("datagram %d differs", i)
		}
	}
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
	}
}

// TestLinuxUringDisableGSOKeepsStickySplit proves disableGSO leaves the
// socket's UDP_SEGMENT intact, so a train another worker already queued as a
// cmsg-free IORING_OP_SEND still splits at DGramMax. Later ticks stop building
// GSO trains and go out as plain datagrams.
func TestLinuxUringDisableGSOKeepsStickySplit(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	requireRing(t, a)
	if !a.stickyGSO.Load() || !a.directSend.Load() {
		t.Skip("sticky GSO/direct send unavailable; the plain paths are covered separately")
	}
	if got, err := unix.GetsockoptInt(a.fds[0], unix.SOL_UDP, unix.UDP_SEGMENT); err != nil || got != protocol.DGramMax {
		t.Fatalf("Start left UDP_SEGMENT at %d, %v; want %d", got, err, protocol.DGramMax)
	}

	const sock = 1
	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(sock)})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	to := Addr{IP: [4]byte{127, 0, 0, 1}, Port: uint16(conn.LocalAddr().(*net.UDPAddr).Port)}
	train := testTrain(12)

	a.emit(0, sock, to, train[:protocol.DGramMax])
	a.emit(0, sock, to, train[protocol.DGramMax:2*protocol.DGramMax])
	a.emit(0, sock, to, train[2*protocol.DGramMax:])
	b := &a.workers[0].batches[sock]
	if b.n != 1 || !b.gso || b.segs[0] != testTrainSegs {
		t.Fatalf("queued n=%d gso=%t segs=%d, want one %d-segment direct train",
			b.n, b.gso, b.segs[0], testTrainSegs)
	}

	// Another worker's rejection turns GSO off while this train is still
	// queued as a cmsg-free SEND.
	a.disableGSO()
	if a.gso.Load() || a.core.padSegs.Load() || a.stickyGSO.Load() || a.directSend.Load() {
		t.Fatalf("after disableGSO: gso=%t padSegs=%t sticky=%t direct=%t, want all off",
			a.gso.Load(), a.core.padSegs.Load(), a.stickyGSO.Load(), a.directSend.Load())
	}
	if got, err := unix.GetsockoptInt(a.fds[sock], unix.SOL_UDP, unix.UDP_SEGMENT); err != nil || got != protocol.DGramMax {
		t.Fatalf("disableGSO cleared UDP_SEGMENT to %d, %v; the queued train would leave unsplit", got, err)
	}

	r := a.workers[0].ring
	for i := 0; i < b.n; i++ {
		r.push(a, sock, b, i, true)
	}
	a.ringEnter(0, uint32(b.n))
	b.reset()
	checkTrain(t, conn, train)

	// The next tick no longer builds a train: three plain messages instead.
	a.emit(0, sock, to, train[:protocol.DGramMax])
	a.emit(0, sock, to, train[protocol.DGramMax:2*protocol.DGramMax])
	a.emit(0, sock, to, train[2*protocol.DGramMax:])
	if b.n != testTrainSegs || b.gso || b.open {
		t.Fatalf("next tick n=%d gso=%t open=%t, want %d plain messages",
			b.n, b.gso, b.open, testTrainSegs)
	}
	a.FlushWorker(0)
	checkTrain(t, conn, train)
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
	}
}

// TestTxRingDefaultFlags proves the default Start ring uses the multi-thread
// safe COOP_TASKRUN + NO_SQARRAY flags and that push works with the SQ array
// gone (SQE i is read directly from sqes[i]).
func TestTxRingDefaultFlags(t *testing.T) {
	disabled, err := os.ReadFile("/proc/sys/kernel/io_uring_disabled")
	if err != nil {
		t.Skipf("cannot read io_uring_disabled: %v", err)
	}
	if s := strings.TrimSpace(string(disabled)); s != "0" {
		t.Skipf("io_uring disabled by kernel (%s)", s)
	}
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	requireRing(t, a)

	r := a.workers[0].ring
	if r.flags&ioringSetupCoopTaskrun == 0 {
		t.Fatalf("default ring flags = %#x, want COOP_TASKRUN", r.flags)
	}
	if !r.noSqArray || r.sqArray != nil {
		t.Fatalf("default ring noSqArray=%t sqArray=%v, want NO_SQARRAY active", r.noSqArray, r.sqArray != nil)
	}

	// A non-direct push must skip the missing array instead of indexing nil.
	msg := []byte("no-sqarray")
	b := &a.workers[0].batches[0]
	b.n = 1
	b.iovs[0] = unix.Iovec{Base: &msg[0], Len: uint64(len(msg))}
	b.addrs[0] = unix.RawSockaddrInet4{Family: unix.AF_INET, Addr: [4]byte{127, 0, 0, 1}}
	b.segs[0] = 1
	r.push(a, 0, b, 0, false)
	if r.tail != 1 {
		t.Fatalf("push left tail=%d, want 1", r.tail)
	}
}

// TestLinuxUringBindWorkerThread calls BindWorkerThread from a
// runtime.LockOSThread-bound goroutine and sends a plain message plus a GSO
// train through the resulting SINGLE_ISSUER | DEFER_TASKRUN ring. Every
// datagram must arrive byte-identical with no -EEXIST.
func TestLinuxUringBindWorkerThread(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	requireDeferredRing(t, a)

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(0)})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	to := Addr{IP: [4]byte{127, 0, 0, 1}, Port: uint16(conn.LocalAddr().(*net.UDPAddr).Port)}
	plain := bytes.Repeat([]byte{0x6d}, 77)
	train := testTrain(21)

	type result struct {
		single bool
		flags  uint32
		queued int
	}
	done := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		a.BindWorkerThread(0)
		r := a.workers[0].ring
		a.emit(0, 0, to, plain)
		for seg := 0; seg < testTrainSegs; seg++ {
			start := seg * protocol.DGramMax
			end := start + protocol.DGramMax
			if seg == testTrainSegs-1 {
				end = start + testTrainLast
			}
			a.emit(0, 0, to, train[start:end])
		}
		queued := a.workers[0].batches[0].n
		a.FlushWorker(0)
		done <- result{r.singleIssuer, r.flags, queued}
	}()
	res := <-done

	if !res.single {
		t.Fatal("BindWorkerThread left the ring without SINGLE_ISSUER")
	}
	want := uint32(ioringSetupSingleIssuer | ioringSetupDeferTaskrun | ioringSetupCoopTaskrun)
	if res.flags&want != want {
		t.Fatalf("bound ring flags = %#x, want SINGLE|DEFER|COOP", res.flags)
	}
	if !a.workers[0].ring.noSqArray {
		t.Log("kernel refused NO_SQARRAY on the single-issuer ring; fell back")
	}
	if res.queued != 2 {
		t.Fatalf("queued %d messages, want one plain + one train", res.queued)
	}
	checkPlainAndTrain(t, conn, plain, train, 21)
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0); -EEXIST would count here", dropped, errs)
	}
}

// TestLinuxUringCrossPortMidTickFlush queues 512 single-datagram messages across
// two sockets of one worker. The aggregate cap must submit every socket in one
// io_uring_enter, leave the scratch untouched, and deliver all 512 datagrams.
func TestLinuxUringCrossPortMidTickFlush(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	if err := a.Start(0); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer a.Close()
	requireRing(t, a)
	r := a.workers[0].ring
	realEnter := r.enter
	enters := 0
	r.enter = func(submit, need uint32) unix.Errno {
		enters++
		return realEnter(submit, need)
	}

	const sockets, total, msgLen = 2, 512, 32
	conns := [sockets]*net.UDPConn{}
	addrs := [sockets]Addr{}
	for s := range conns {
		conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.localPort(s)})
		if err != nil {
			t.Fatalf("DialUDP %d: %v", s, err)
		}
		defer conn.Close()
		_ = conn.SetReadBuffer(4 << 20)
		if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		conns[s] = conn
		addrs[s] = Addr{IP: [4]byte{127, 0, 0, 1}, Port: uint16(conn.LocalAddr().(*net.UDPAddr).Port)}
	}

	want := [sockets][][]byte{}
	for i := 0; i < total; i++ {
		s := i % sockets
		off := len(a.scratch[0])
		a.scratch[0] = append(a.scratch[0], make([]byte, msgLen)...)
		m := a.scratch[0][off : off+msgLen]
		m[0] = 0x6c // not KindData: each message stays a closed single datagram
		binary.LittleEndian.PutUint32(m[1:], uint32(i))
		want[s] = append(want[s], append([]byte(nil), m...))
		a.emit(0, s, addrs[s], m)
	}

	if enters != 1 {
		t.Fatalf("mid-tick flush used %d io_uring_enter calls, want 1", enters)
	}
	if got := len(a.scratch[0]); got != total*msgLen {
		t.Fatalf("scratch len = %d after mid-tick flush, want %d (reset early)", got, total*msgLen)
	}
	if got := a.workers[0].queued; got != 0 {
		t.Fatalf("worker queued = %d after cross-port flush, want 0", got)
	}
	for s := range conns {
		if got := a.workers[0].batches[s].n; got != 0 {
			t.Fatalf("socket %d batch still holds %d messages after cross-port flush", s, got)
		}
	}

	for s := range conns {
		got := readWire(t, conns[s], total/sockets)
		for i := range got {
			if !bytes.Equal(got[i], want[s][i]) {
				t.Fatalf("socket %d datagram %d differs", s, i)
			}
		}
	}
	if dropped, errs := a.SendStats(); dropped != 0 || errs != 0 {
		t.Fatalf("SendStats = (%d, %d), want (0, 0)", dropped, errs)
	}

	a.FlushWorker(0)
	if len(a.scratch[0]) != 0 {
		t.Fatalf("scratch len = %d after FlushWorker, want 0", len(a.scratch[0]))
	}
}

// TestTxBatchEnsureHdr checks the lazy header helper every fallback relies on:
// a destination name for AF_INET, a UDP_SEGMENT cmsg only for a train, and no
// name for a connected (zero family) socket.
func TestTxBatchEnsureHdr(t *testing.T) {
	a := NewLinuxUDPAdapter(1)
	b := &a.workers[0].batches[0]
	msg := []byte("ensure")
	b.iovs[0] = unix.Iovec{Base: &msg[0], Len: uint64(len(msg))}
	b.addrs[0] = unix.RawSockaddrInet4{Family: unix.AF_INET, Addr: [4]byte{127, 0, 0, 1}, Port: 0x409c}
	b.segs[0], b.gso = 3, true

	b.ensureHdr(0)
	h := b.msgs[0].Hdr
	if h.Name != (*byte)(unsafe.Pointer(&b.addrs[0])) || h.Namelen != unix.SizeofSockaddrInet4 {
		t.Fatalf("name = %p/%d, want the socket address", h.Name, h.Namelen)
	}
	if h.Iov != &b.iovs[0] || h.Iovlen != 1 {
		t.Fatalf("iovec = %p/%d, want slot 0", h.Iov, h.Iovlen)
	}
	if h.Control != &b.cmsg[0] || h.Controllen != uint64(cmsgSpace) {
		t.Fatalf("control = %p/%d, want the UDP_SEGMENT cmsg", h.Control, h.Controllen)
	}

	b.segs[0] = 1
	b.ensureHdr(0)
	if b.msgs[0].Hdr.Control != nil || b.msgs[0].Hdr.Controllen != 0 {
		t.Fatalf("single datagram kept control %p/%d", b.msgs[0].Hdr.Control, b.msgs[0].Hdr.Controllen)
	}

	b.addrs[0].Family = 0
	b.ensureHdr(0)
	if b.msgs[0].Hdr.Name != nil || b.msgs[0].Hdr.Namelen != 0 {
		t.Fatalf("connected socket got name %p/%d", b.msgs[0].Hdr.Name, b.msgs[0].Hdr.Namelen)
	}
}
