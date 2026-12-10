//go:build linux

package transport

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"trash-panda/internal/protocol"
)

const (
	recvBatch    = 64
	sendBatchCap = 512
	sockBuf      = 32 << 20
	pollMillis   = 25
	txFlags      = unix.MSG_DONTWAIT // TX on the blocking receive sockets

	// UDP GSO allows at most 40 segments (and 64 KB) per message.
	maxGSOSegs = 40
)

// cmsgSpace is the room one UDP_SEGMENT control message occupies.
var cmsgSpace = unix.CmsgSpace(2)

// txBatch is one worker's preallocated sendmmsg queue for one socket. Its
// iovecs point into the worker's pack scratch, which stays live until
// FlushWorker.
type txBatch struct {
	iovs  []unix.Iovec
	msgs  []unix.Mmsghdr
	addrs []unix.RawSockaddrInet4
	cmsg  []byte  // one UDP_SEGMENT control message per slot
	segs  []uint8 // datagrams each queued message carries
	n     int     // messages queued
	gso   bool    // the batch queued a UDP_SEGMENT message
	open  bool    // the last message is a GSO train still taking segments
	seg   uint8   // seg index of the last segment in the open train
	// Send pressure, observable without allocating: datagrams the kernel
	// refused (they are this tick's data; reliable ones are resent) and
	// sendmmsg calls that returned an error.
	dropped atomic.Uint64
	errs    atomic.Uint64
	// POLLOUT backpressure: how often a full socket made the worker wait and
	// how long those waits took in total.
	waits     atomic.Uint64
	waitNanos atomic.Uint64
}

type linuxWorker struct {
	batches [MaxPorts]txBatch
	// queued counts messages in this worker's batches that have not reached
	// the kernel yet, across all sockets.
	queued int
	// ring is nil when io_uring is unavailable or disabled for tests; the
	// worker then uses sendmmsg exactly as before.
	ring *txRing
	// issuerTried records that bindIssuer already ran (or was disabled).
	issuerTried bool
}

// anyOpen reports that some socket batch still has a GSO train open.
func (ws *linuxWorker) anyOpen() bool {
	for s := range ws.batches {
		if ws.batches[s].open {
			return true
		}
	}
	return false
}

var _ Transport = (*LinuxUDPAdapter)(nil)

// LinuxUDPAdapter is the production transport: 16 UDP sockets read with one
// blocking recvmmsg(MSG_WAITFORONE) per batch and written with batched
// sendmmsg (or io_uring).
type LinuxUDPAdapter struct {
	*core
	fds     []int
	ports   []int
	closed  atomic.Bool
	started atomic.Bool
	gso     atomic.Bool // UDP_SEGMENT accepted; cleared on the first rejection
	// stickyGSO reports that every socket carries UDP_SEGMENT = DGramMax as a
	// socket option, so one plain send is split by the kernel with no cmsg.
	stickyGSO atomic.Bool
	// directSend reports that ring SQEs go out as IORING_OP_SEND with the
	// destination in addr2 instead of IORING_OP_SENDMSG.
	directSend atomic.Bool
	once       sync.Once
	wg         sync.WaitGroup
	workers    []linuxWorker
}

// NewLinuxUDPAdapter builds an adapter with one send batch per fan-out worker.
func NewLinuxUDPAdapter(workers int) *LinuxUDPAdapter {
	if workers < 1 {
		workers = 1
	}
	a := &LinuxUDPAdapter{
		fds:     make([]int, MaxPorts),
		ports:   make([]int, MaxPorts),
		workers: make([]linuxWorker, workers),
	}
	for i := range a.fds {
		a.fds[i] = -1
	}
	a.core = newCore(workers, MaxPorts, time.Now, a.send, a.emit)
	a.core.flush = a.FlushWorker
	for w := range a.workers {
		for s := range a.workers[w].batches {
			b := &a.workers[w].batches[s]
			b.iovs = make([]unix.Iovec, sendBatchCap)
			b.msgs = make([]unix.Mmsghdr, sendBatchCap)
			b.addrs = make([]unix.RawSockaddrInet4, sendBatchCap)
			b.segs = make([]uint8, sendBatchCap)
			b.cmsg = make([]byte, sendBatchCap*cmsgSpace)
			for i := 0; i < sendBatchCap; i++ {
				c := (*unix.Cmsghdr)(unsafe.Pointer(&b.cmsg[i*cmsgSpace]))
				c.Len = uint64(unix.CmsgLen(2))
				c.Level = unix.SOL_UDP
				c.Type = unix.UDP_SEGMENT
				*(*uint16)(unsafe.Pointer(&b.cmsg[i*cmsgSpace+unix.CmsgLen(0)])) = protocol.DGramMax
			}
		}
	}
	return a
}

// Start binds PORT..PORT+15 and starts one receive goroutine per port.
// basePort 0 binds every socket to an ephemeral port instead.
func (a *LinuxUDPAdapter) Start(basePort int) error {
	if basePort < 0 || (basePort != 0 && basePort+MaxPorts > 1<<16) {
		return errors.New("transport: port range out of bounds")
	}
	if !a.started.CompareAndSwap(false, true) {
		return errors.New("transport: already started")
	}
	for i := 0; i < MaxPorts; i++ {
		// Blocking on purpose: recvmmsg(MSG_WAITFORONE) blocks until at least
		// one datagram arrives, so no ppoll is needed before the receive.
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			a.closeSockets()
			return err
		}
		// Best effort: the kernel caps these at rmem_max/wmem_max anyway.
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, sockBuf)
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_SNDBUF, sockBuf)
		// Bound the blocking receive so an idle recvLoop still notices Close.
		_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Usec: pollMillis * 1000})
		// Don't-fragment: datagrams are small enough, and the kernel then skips
		// hashed IP-id generation for every one.
		_ = unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_MTU_DISCOVER, unix.IP_PMTUDISC_DO)
		port := 0
		if basePort != 0 {
			port = basePort + i
		}
		if err := unix.Bind(fd, &unix.SockaddrInet4{Port: port}); err != nil {
			unix.Close(fd)
			a.closeSockets()
			return err
		}
		sa, err := unix.Getsockname(fd)
		if err != nil {
			unix.Close(fd)
			a.closeSockets()
			return err
		}
		a.fds[i] = fd
		a.ports[i] = sa.(*unix.SockaddrInet4).Port
	}
	a.initRings()
	a.registerFixedFiles()
	// Multi-datagram ticks go out as one UDP_SEGMENT message; the first
	// rejection turns this off and the batches fall back to plain datagrams.
	a.core.padSegs.Store(true)
	a.gso.Store(true)
	// Sticky socket GSO: with UDP_SEGMENT on the socket, a send larger than
	// DGramMax is split by the kernel, so the ring needs no cmsg at all.
	sticky := true
	for i := 0; i < MaxPorts; i++ {
		if err := unix.SetsockoptInt(a.fds[i], unix.SOL_UDP, unix.UDP_SEGMENT, protocol.DGramMax); err != nil {
			sticky = false
		}
	}
	if sticky {
		a.stickyGSO.Store(true)
		if active, _ := a.UringRings(); active > 0 {
			a.directSend.Store(true)
		}
	}
	for i := 0; i < MaxPorts; i++ {
		a.wg.Add(1)
		go a.recvLoop(i, a.fds[i])
	}
	return nil
}

// Stop interrupts pending socket work before the engine shuts down.
func (a *LinuxUDPAdapter) Stop() { a.closed.Store(true) }

// Close stops the receive goroutines and the sockets. Call it after the
// engine has stopped using the transport.
func (a *LinuxUDPAdapter) Close() error {
	a.once.Do(func() {
		a.Stop()
		// Let the receive loops notice the flag and exit before the fds are
		// closed, so a recycled fd number can never be polled by mistake.
		a.wg.Wait()
		// The engine stops its fan-out workers before closing the transport,
		// so no flush can still be using a ring here.
		a.closeRings()
		for _, fd := range a.fds {
			if fd >= 0 {
				unix.Close(fd)
			}
		}
		for i := range a.fds {
			a.fds[i] = -1
		}
	})
	return nil
}

func (a *LinuxUDPAdapter) closeSockets() {
	for i, fd := range a.fds {
		if fd >= 0 {
			unix.Close(fd)
			a.fds[i] = -1
		}
	}
}

// localPort is the actual bound port of socket i (basePort 0 picks ephemeral
// ports, which the integration test relies on).
func (a *LinuxUDPAdapter) localPort(i int) int { return a.ports[i] }

func (a *LinuxUDPAdapter) Tick(now time.Time) { a.core.tick(now) }

// send is the immediate path for handshake replies and BYE.
func (a *LinuxUDPAdapter) send(sock int, to Addr, d []byte) {
	if sock < 0 || sock >= len(a.fds) || a.fds[sock] < 0 {
		return
	}
	sa := &unix.SockaddrInet4{Port: int(to.Port), Addr: to.IP}
	_ = sendDatagram(a.fds[sock], d, sa)
}

func sendDatagram(fd int, d []byte, to unix.Sockaddr) error {
	return unix.Sendto(fd, d, txFlags, to)
}

// emit queues a tick datagram that already lives in the worker's pack scratch.
// Consecutive segments of one multi-datagram tick are adjacent in that scratch,
// so they share one message tagged UDP_SEGMENT and the kernel splits them into
// datagrams itself. No bytes are copied here. With direct SEND active only the
// iovec, address and segment count are written; the 56-byte sendmsg header is
// materialised lazily if a fallback ever needs it.
func (a *LinuxUDPAdapter) emit(w, sock int, to Addr, d []byte) {
	if w < 0 || w >= len(a.workers) || sock < 0 || sock >= MaxPorts || len(d) == 0 {
		return
	}
	ws := &a.workers[w]
	b := &ws.batches[sock]
	direct := a.directSend.Load() && a.stickyGSO.Load()
	var seg, nseg uint8
	if len(d) > protocol.NsegAt && d[0] == protocol.KindData {
		seg, nseg = d[protocol.NsegAt-1], d[protocol.NsegAt]
	}
	gso := a.gso.Load() && nseg > 1
	if gso && b.open && seg == b.seg+1 {
		i := b.n - 1
		// The second segment makes this message a train for the kernel to
		// split; a lone segment needs no cmsg at all.
		if b.segs[i] == 1 {
			b.gso = true
		}
		b.segs[i]++
		// pack wrote this segment right after the previous one in the scratch,
		// so extending the iovec covers it without a copy.
		b.iovs[i].Len += uint64(len(d))
		if !direct {
			b.ensureHdr(i)
		}
		b.seg = seg
		b.open = b.segs[i] < maxGSOSegs && seg+1 < nseg
	} else {
		// A new message starts here. Splitting a train across a flush is fine:
		// every datagram stands on its own. A full batch whose open train can
		// no longer continue (GSO turned off, or a non-contiguous segment) must
		// flush before writing slot sendBatchCap.
		if b.n == sendBatchCap {
			a.flushBatch(w, sock)
		}
		i := b.n
		b.iovs[i] = unix.Iovec{Base: &d[0], Len: uint64(len(d))}
		raw := &b.addrs[i]
		raw.Family = unix.AF_INET
		raw.Addr = to.IP
		p := (*[2]byte)(unsafe.Pointer(&raw.Port))
		p[0] = byte(to.Port >> 8)
		p[1] = byte(to.Port)
		b.msgs[i].Len = 0
		b.segs[i] = 1
		b.n++
		ws.queued++
		if !direct {
			b.ensureHdr(i)
		}
		if gso {
			b.open, b.seg = seg+1 < nseg, seg
		} else {
			b.open = false // not this train's next segment: the train is closed
		}
	}
	// With a ring, a full batch or the aggregate cap flushes every socket of
	// the worker in one cross-port enter, but never the scratch: only
	// FlushWorker may reset it. A train still open at the per-socket cap keeps
	// its segments together and flushes once it closes.
	if ws.ring != nil {
		if !b.open && (b.n == sendBatchCap || (ws.queued >= sendBatchCap && !ws.anyOpen())) {
			a.ringSubmitAll(w)
			for s := range ws.batches {
				ws.batches[s].reset()
			}
			ws.queued = 0
		}
	} else if b.n == sendBatchCap && !b.open {
		a.flushBatch(w, sock)
	}
}

// FlushWorker sends everything the worker queued.
func (a *LinuxUDPAdapter) FlushWorker(w int) {
	if w < 0 || w >= len(a.workers) {
		return
	}
	ws := &a.workers[w]
	if ws.ring == nil {
		for s := 0; s < MaxPorts; s++ {
			a.flushBatch(w, s)
		}
	} else {
		a.ringSubmitAll(w)
		for s := 0; s < MaxPorts; s++ {
			ws.batches[s].reset()
		}
		ws.queued = 0
	}
	// Every iovec of this worker has been sent: the scratch is reusable.
	a.resetScratch(w)
}

// segments counts the datagrams carried by messages [from,to).
func (b *txBatch) segments(from, to int) (n int) {
	for i := from; i < to; i++ {
		n += int(b.segs[i])
	}
	return n
}

func (b *txBatch) reset() {
	b.n, b.gso, b.open = 0, false, false
}

func (a *LinuxUDPAdapter) flushBatch(w, sock int) {
	b := &a.workers[w].batches[sock]
	if b.n == 0 {
		return
	}
	ws := &a.workers[w]
	n := b.n
	if ws.ring != nil {
		a.ringSubmit(w, sock)
		b.reset()
		ws.unqueue(n)
		return
	}
	fd := a.fds[sock]
	for i := 0; i < b.n; i++ {
		b.ensureHdr(i)
	}
	done, err := a.sendMsgs(fd, b, b.msgs[:b.n])
	var drop uint64
	if b.gsoRejection(err) {
		// The kernel rejected UDP_SEGMENT: send the rest as plain datagrams,
		// and stop packing trains from now on. Another socket or worker may
		// already have turned GSO off, but this batch still carries a tagged
		// message, so the fallback must run regardless.
		a.disableGSO()
		left := b.segments(done, b.n)
		b.gso = false
		if sent := a.sendPlain(fd, b, done, b.n); sent < left {
			drop += uint64(left - sent)
		}
		done = b.n
	}
	if left := b.segments(done, b.n); left > 0 {
		drop += uint64(left)
	}
	if drop > 0 {
		b.dropped.Add(drop)
	}
	b.reset()
	ws.unqueue(n)
}

// unqueue credits n flushed messages to the worker, saturating so hand-built
// test batches that never went through emit cannot underflow the counter.
func (ws *linuxWorker) unqueue(n int) {
	if ws.queued >= n {
		ws.queued -= n
	} else {
		ws.queued = 0
	}
}

// gsoRejection reports whether err is the kernel refusing UDP_SEGMENT on a
// batch that still carries a tagged message; the datagrams then go out plain.
func (b *txBatch) gsoRejection(err error) bool {
	return b.gso && (err == unix.EIO || err == unix.EINVAL || err == unix.ENOPROTOOPT)
}

// disableGSO turns the GSO mechanisms off after the kernel refused one train:
// packed cmsg trains, sticky socket-level UDP_SEGMENT and the direct SEND path
// that relied on it. The socket option itself stays on purpose: every plain
// datagram this server sends is <= DGramMax, while a train another worker has
// already queued as a cmsg-free IORING_OP_SEND still needs the kernel to split
// it.
func (a *LinuxUDPAdapter) disableGSO() {
	a.gso.Store(false)
	a.core.padSegs.Store(false)
	a.stickyGSO.Store(false)
	a.directSend.Store(false)
}

// sendMsgs sends msgs until they are all out, the adapter closes, or a hard
// error stops it; a blocked socket waits for POLLOUT. It returns how many
// messages the kernel took and the error that stopped the sending (nil when
// everything went out). Real errors are counted here once; a UDP_SEGMENT
// rejection is returned uncounted for the caller to fall back on.
func (a *LinuxUDPAdapter) sendMsgs(fd int, b *txBatch, msgs []unix.Mmsghdr) (int, error) {
	done := 0
	for fd >= 0 && done < len(msgs) && !a.closed.Load() {
		n, err := sendmmsg(fd, msgs[done:])
		if err == nil && n > 0 {
			done += n
			continue
		}
		if err == unix.EINTR {
			continue
		}
		if err != nil && err != unix.EAGAIN && err != unix.EWOULDBLOCK {
			if !b.gsoRejection(err) {
				b.errs.Add(1)
			}
			return done, err
		}
		pfd := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
		for !a.closed.Load() {
			t0 := time.Now()
			ready, err := unix.Poll(pfd, pollMillis)
			b.waits.Add(1)
			b.waitNanos.Add(uint64(time.Since(t0)))
			if err != nil && err != unix.EINTR {
				b.errs.Add(1)
				return done, err
			}
			if ready > 0 {
				break
			}
		}
	}
	return done, nil
}

// sendPlain resends messages [from,to) one datagram at a time, reading the same
// scratch the batch iovecs point into. It is only reached when the kernel
// rejects UDP_SEGMENT, and returns how many datagrams the kernel took.
func (a *LinuxUDPAdapter) sendPlain(fd int, b *txBatch, from, to int) int {
	iovs := make([]unix.Iovec, 0, b.segments(from, to))
	names := make([]*byte, 0, cap(iovs))
	namelens := make([]uint32, 0, cap(iovs))
	for i := from; i < to; i++ {
		b.ensureHdr(i)
		base := b.iovs[i].Base
		l := int(b.iovs[i].Len)
		for q := 0; q < l; q += protocol.DGramMax {
			end := min(q+protocol.DGramMax, l)
			iovs = append(iovs, unix.Iovec{
				Base: (*byte)(unsafe.Add(unsafe.Pointer(base), q)),
				Len:  uint64(end - q),
			})
			names = append(names, b.msgs[i].Hdr.Name)
			namelens = append(namelens, b.msgs[i].Hdr.Namelen)
		}
	}
	msgs := make([]unix.Mmsghdr, len(iovs))
	for i := range msgs {
		msgs[i].Hdr = unix.Msghdr{
			Name:    names[i],
			Namelen: namelens[i],
			Iov:     &iovs[i],
			Iovlen:  1,
		}
	}
	sent, _ := a.sendMsgs(fd, b, msgs)
	return sent
}

// SendStats returns the datagrams the kernel refused and the sendmmsg errors
// counted since start, summed over every worker and port.
func (a *LinuxUDPAdapter) SendStats() (dropped, errs uint64) {
	for w := range a.workers {
		for s := range a.workers[w].batches {
			b := &a.workers[w].batches[s]
			dropped += b.dropped.Load()
			errs += b.errs.Load()
		}
	}
	return dropped, errs
}

// SendWaitStats returns how many times a full socket made a worker wait for
// POLLOUT and the total nanoseconds spent in those waits, summed over every
// worker and port.
func (a *LinuxUDPAdapter) SendWaitStats() (waits, nanos uint64) {
	for w := range a.workers {
		for s := range a.workers[w].batches {
			b := &a.workers[w].batches[s]
			waits += b.waits.Load()
			nanos += b.waitNanos.Load()
		}
	}
	return waits, nanos
}

// UringRings returns how many fan-out workers have an active io_uring TX ring
// out of the total worker count.
func (a *LinuxUDPAdapter) UringRings() (active, total int) {
	for w := range a.workers {
		if a.workers[w].ring != nil {
			active++
		}
	}
	return active, len(a.workers)
}

// FixedFiles returns how many worker rings use a registered file table out of
// the total worker count.
func (a *LinuxUDPAdapter) FixedFiles() (fixed, total int) {
	for w := range a.workers {
		if r := a.workers[w].ring; r != nil && r.fixedFiles {
			fixed++
		}
	}
	return fixed, len(a.workers)
}

// SendMode names the send path in use: direct SEND with addr2, SENDMSG through
// the rings, or sendmmsg when no ring is available.
func (a *LinuxUDPAdapter) SendMode() string {
	if a.directSend.Load() {
		return "direct"
	}
	if active, _ := a.UringRings(); active > 0 {
		return "sendmsg"
	}
	return "sendmmsg"
}

// recvLoop reads one socket with one blocking recvmmsg(MSG_WAITFORONE) per
// batch until Close. The call blocks until at least one datagram is ready,
// then returns every datagram already queued (up to recvBatch) in that same
// syscall; SO_RCVTIMEO bounds the wait so an idle loop still notices Close.
func (a *LinuxUDPAdapter) recvLoop(sock int, fd int) {
	defer a.wg.Done()

	bufs := make([][]byte, recvBatch)
	iovs := make([]unix.Iovec, recvBatch)
	msgs := make([]unix.Mmsghdr, recvBatch)
	names := make([]unix.RawSockaddrInet4, recvBatch)
	for i := range bufs {
		bufs[i] = make([]byte, protocol.DGramMax)
		iovs[i] = unix.Iovec{Base: &bufs[i][0], Len: protocol.DGramMax}
		msgs[i].Hdr.Iov = &iovs[i]
		msgs[i].Hdr.Iovlen = 1
	}

	for !a.closed.Load() {
		for i := range msgs {
			msgs[i].Hdr.Name = (*byte)(unsafe.Pointer(&names[i]))
			msgs[i].Hdr.Namelen = uint32(unix.SizeofSockaddrInet4)
			msgs[i].Len = 0
		}
		n, err := recvmmsg(fd, msgs, unix.MSG_WAITFORONE)
		if err == unix.EAGAIN || err == unix.EWOULDBLOCK || err == unix.EINTR {
			continue // timeout or signal: re-check closed and block again
		}
		if err != nil {
			// e.g. an ICMP unreachable reported on a later receive: keep the
			// port alive instead of killing its goroutine.
			if a.closed.Load() {
				return
			}
			continue
		}
		if a.closed.Load() {
			return
		}
		for i := 0; i < n; i++ {
			if msgs[i].Hdr.Flags&unix.MSG_TRUNC != 0 {
				continue // larger than DGramMax: the prefix is not a valid frame
			}
			a.onDatagram(sock, rawAddr(&names[i]), bufs[i][:msgs[i].Len])
		}
	}
}

func rawAddr(r *unix.RawSockaddrInet4) Addr {
	p := (*[2]byte)(unsafe.Pointer(&r.Port))
	return Addr{IP: r.Addr, Port: uint16(p[0])<<8 | uint16(p[1])}
}

// recvmmsg is the x/sys wrapper the package does not provide.
func recvmmsg(fd int, msgs []unix.Mmsghdr, flags int) (int, error) {
	r, _, errno := unix.Syscall6(unix.SYS_RECVMMSG, uintptr(fd),
		uintptr(unsafe.Pointer(&msgs[0])), uintptr(len(msgs)), uintptr(flags), 0, 0)
	if errno != 0 {
		return int(r), errno
	}
	return int(r), nil
}

// sendmmsg is the x/sys wrapper the package does not provide. The sockets are
// blocking for recvmmsg, so TX must stay non-blocking explicitly.
func sendmmsg(fd int, msgs []unix.Mmsghdr) (int, error) {
	r, _, errno := unix.Syscall6(unix.SYS_SENDMMSG, uintptr(fd),
		uintptr(unsafe.Pointer(&msgs[0])), uintptr(len(msgs)), txFlags, 0, 0)
	if errno != 0 {
		return int(r), errno
	}
	return int(r), nil
}
