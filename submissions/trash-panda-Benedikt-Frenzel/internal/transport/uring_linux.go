//go:build linux

package transport

// Minimal pure-Go io_uring TX ring: one per fan-out worker, so one
// io_uring_enter submits a worker's messages for all 16 sockets. The kernel
// ABI below is fixed by include/uapi/linux/io_uring.h: SQEs are 64 bytes, CQEs
// are 16 bytes, and every ring offset comes back from io_uring_setup, so the
// same code works on amd64 and arm64 without cgo.

import (
	"log"
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// One worker submits at most this many messages per enter; a full
	// FlushWorker is therefore split into a few chunks.
	txRingEntries = 1024

	// Bound consecutive zero-progress EAGAIN/ENOMEM retries so kernel memory
	// pressure cannot spin a worker at 100% CPU forever.
	ringMaxEmptyRetries = 64
	ringSpinRetries     = 4

	// The shared SQ/CQ ring header ends at the first CQE slot; a ring without
	// IORING_SETUP_NO_SQARRAY always reports a larger Array offset.
	ioringRingHeader = 64

	// uapi/linux/io_uring.h.
	ioringOffSqRing      = 0
	ioringOffCqRing      = 0x8000000
	ioringOffSqes        = 0x10000000
	ioringEnterGetEvents = 1
	ioringOpSendmsg      = 9
	ioringOpSend         = 26 // SEND: payload in addr, destination in addr2
	ioringFeatSingleMmap = 1 << 0
	iosqeFixedFile       = 1 << 0 // fd is an index into the registered file table
	ioringRegisterFiles  = 2      // IORING_REGISTER_FILES

	// io_uring_setup flags (uapi/linux/io_uring.h).
	ioringSetupCoopTaskrun  = 1 << 8
	ioringSetupSingleIssuer = 1 << 12
	ioringSetupDeferTaskrun = 1 << 13
	ioringSetupNoSqarray    = 1 << 16
)

// Kernel ABI structs, reproduced field for field (the compile-time assertions
// below fail the build if padding ever makes them disagree with the kernel).
type ioSqringOffsets struct {
	Head, Tail, RingMask, RingEntries uint32
	Flags, Dropped, Array, Resv1      uint32
	Resv2                             uint64
}

type ioCqringOffsets struct {
	Head, Tail, RingMask, RingEntries uint32
	Overflow, Cqes, Flags, Resv1      uint32
	Resv2                             uint64
}

type ioUringParams struct {
	SqEntries, CqEntries, Flags uint32
	SqThreadCpu, SqThreadIdle   uint32
	Features, WqFd              uint32
	Resv                        [3]uint32
	SqOff                       ioSqringOffsets
	CqOff                       ioCqringOffsets
}

type ioUringSqe struct {
	Opcode      uint8
	Flags       uint8
	Ioprio      uint16
	Fd          int32
	Addr2       uint64 // union: off, or the SEND/RECV destination sockaddr
	Addr        uint64 // buffer, or a pointer to the msghdr for SENDMSG
	Len         uint32
	MsgFlags    uint32 // union: msg_flags for SENDMSG
	UserData    uint64
	BufIndex    uint16
	Personality uint16
	AddrLen     uint16 // union: splice_fd_in low half, SEND/RECV sockaddr length
	_           uint16 // union pad (__pad3)
	Addr3       uint64
	_           uint64
}

type ioUringCqe struct {
	UserData uint64
	Res      int32
	Flags    uint32
}

var (
	_ [64]byte                               = [unsafe.Sizeof(ioUringSqe{})]byte{}
	_ [16]byte                               = [unsafe.Sizeof(ioUringCqe{})]byte{}
	_ [120]byte                              = [unsafe.Sizeof(ioUringParams{})]byte{}
	_ [txRingEntries - sendBatchCap]struct{} // ringSubmit pushes a full batch without chunking
)

// txRing is one worker's submission and completion queues. The kernel owns the
// head/tail pointers inside the mmapped pages; Go only touches them with
// atomics.
type txRing struct {
	fd      int
	entries uint32 // SQ entries the kernel accepted (power of two)
	flags   uint32 // setup flags requested at creation
	// fixedFiles reports that IORING_REGISTER_FILES installed a.fds as this
	// ring's file table; SQEs then name a socket by index.
	fixedFiles bool
	// noSqArray reports that the kernel removed the SQ index array, so SQE i
	// is read directly from sqes[i] and the array must not be written.
	noSqArray bool
	// singleIssuer reports IORING_SETUP_SINGLE_ISSUER: every enter must come
	// from the task that created the ring.
	singleIssuer bool

	ringMem []byte // SQ ring, or both rings when SINGLE_MMAP is supported
	cqMem   []byte // CQ ring only when it needs its own mmap
	sqeMem  []byte // SQE array

	sqHead, sqTail *uint32
	sqMask         uint32
	sqArray        []uint32 // nil with NO_SQARRAY
	sqes           []ioUringSqe
	tail           uint32 // local SQ tail; published once per chunk

	cqHead, cqTail *uint32
	cqMask         uint32
	cqes           []ioUringCqe

	// enter is the syscall unless a test replaces it. There is no SQPOLL, so
	// only this goroutine consumes the local tail.
	enter func(submit, need uint32) unix.Errno
}

func newTxRing(entries uint32) (*txRing, error) {
	return newTxRingWithFlags(entries, 0)
}

// newTxRingWithFlags creates a ring with the given io_uring_setup flags. Flags
// travel in io_uring_params, not as a syscall argument.
func newTxRingWithFlags(entries, flags uint32) (*txRing, error) {
	if entries < 2 {
		entries = 2
	}
	p := ioUringParams{Flags: flags}
	fd, _, errno := unix.Syscall(unix.SYS_IO_URING_SETUP,
		uintptr(entries), uintptr(unsafe.Pointer(&p)), 0)
	if errno != 0 {
		return nil, errno
	}
	r := &txRing{fd: int(fd), entries: p.SqEntries, flags: flags}
	r.enter = r.sysEnter
	r.singleIssuer = flags&ioringSetupSingleIssuer != 0

	// With NO_SQARRAY the kernel reports Array = 0 and indexes sqes directly;
	// entries*4 still covers the shared ring header, so the mmap is never
	// smaller than ioringRingHeader (one page in practice).
	sqSize := max(int(p.SqOff.Array)+int(p.SqEntries)*4, ioringRingHeader)
	cqSize := int(p.CqOff.Cqes) + int(p.CqEntries)*16
	ringSize := sqSize
	single := p.Features&ioringFeatSingleMmap != 0
	if single {
		ringSize = max(sqSize, cqSize)
	}

	prot := unix.PROT_READ | unix.PROT_WRITE
	flags2 := unix.MAP_SHARED | unix.MAP_POPULATE
	var err error
	if r.ringMem, err = unix.Mmap(int(fd), ioringOffSqRing, ringSize, prot, flags2); err != nil {
		r.close()
		return nil, err
	}
	cqBase := unsafe.Pointer(&r.ringMem[0])
	if !single {
		if r.cqMem, err = unix.Mmap(int(fd), ioringOffCqRing, cqSize, prot, flags2); err != nil {
			r.close()
			return nil, err
		}
		cqBase = unsafe.Pointer(&r.cqMem[0])
	}
	if r.sqeMem, err = unix.Mmap(int(fd), ioringOffSqes, int(p.SqEntries)*64, prot, flags2); err != nil {
		r.close()
		return nil, err
	}

	sqBase := unsafe.Pointer(&r.ringMem[0])
	r.sqHead = (*uint32)(unsafe.Add(sqBase, p.SqOff.Head))
	r.sqTail = (*uint32)(unsafe.Add(sqBase, p.SqOff.Tail))
	r.sqMask = *(*uint32)(unsafe.Add(sqBase, p.SqOff.RingMask))
	if p.SqOff.Array != 0 {
		r.sqArray = unsafe.Slice((*uint32)(unsafe.Add(sqBase, p.SqOff.Array)), p.SqEntries)
	} else {
		r.noSqArray = true
	}
	r.sqes = unsafe.Slice((*ioUringSqe)(unsafe.Pointer(&r.sqeMem[0])), p.SqEntries)

	r.cqHead = (*uint32)(unsafe.Add(cqBase, p.CqOff.Head))
	r.cqTail = (*uint32)(unsafe.Add(cqBase, p.CqOff.Tail))
	r.cqMask = *(*uint32)(unsafe.Add(cqBase, p.CqOff.RingMask))
	r.cqes = unsafe.Slice((*ioUringCqe)(unsafe.Add(cqBase, p.CqOff.Cqes)), p.CqEntries)
	return r, nil
}

// close unmaps the rings and closes the ring fd. Call it only once no flush
// can still be in flight: the engine stops its fan-out workers before Close.
func (r *txRing) close() {
	if r.sqeMem != nil {
		_ = unix.Munmap(r.sqeMem)
		r.sqeMem = nil
	}
	if r.cqMem != nil {
		_ = unix.Munmap(r.cqMem)
		r.cqMem = nil
	}
	if r.ringMem != nil {
		_ = unix.Munmap(r.ringMem)
		r.ringMem = nil
	}
	if r.fd >= 0 {
		_ = unix.Close(r.fd)
		r.fd = -1
	}
}

// ensureHdr materialises the 56-byte sendmsg header of slot i. The direct SEND
// path skips it entirely, so every fallback (sendmmsg, SENDMSG, EAGAIN, GSO and
// direct-send rejection) calls this before the kernel reads the message. A zero
// address family marks a connected socket (tests), which needs no destination.
func (b *txBatch) ensureHdr(i int) {
	h := &b.msgs[i].Hdr
	*h = unix.Msghdr{Iov: &b.iovs[i], Iovlen: 1}
	if b.addrs[i].Family != 0 {
		h.Name = (*byte)(unsafe.Pointer(&b.addrs[i]))
		h.Namelen = uint32(unix.SizeofSockaddrInet4)
	}
	if b.segs[i] > 1 && b.gso {
		h.Control = &b.cmsg[i*cmsgSpace]
		h.Controllen = uint64(cmsgSpace)
	}
}

// push appends one SQE for message i of batch b on socket sock. direct sends
// it as a single IORING_OP_SEND whose addr2 points at b.addrs[i]; the socket's
// sticky UDP_SEGMENT splits a multi-segment train. Otherwise the SQE is an
// IORING_OP_SENDMSG that reads the lazily materialised b.msgs[i].Hdr. With a
// registered file table the kernel takes the socket index as fd, not the
// process fd.
func (r *txRing) push(a *LinuxUDPAdapter, sock int, b *txBatch, i int, direct bool) {
	idx := r.tail & r.sqMask
	fd, flags := int32(a.fds[sock]), uint8(0)
	if r.fixedFiles {
		fd, flags = int32(sock), iosqeFixedFile
	}
	sqe := ioUringSqe{
		Flags:    flags,
		Fd:       fd,
		MsgFlags: txFlags,
		UserData: uint64(sock)<<32 | uint64(i),
	}
	if direct {
		sqe.Opcode = ioringOpSend
		sqe.Addr = uint64(uintptr(unsafe.Pointer(b.iovs[i].Base)))
		sqe.Len = uint32(b.iovs[i].Len)
		if b.addrs[i].Family != 0 { // connected sockets have no destination
			sqe.Addr2 = uint64(uintptr(unsafe.Pointer(&b.addrs[i])))
			sqe.AddrLen = uint16(unix.SizeofSockaddrInet4)
		}
	} else {
		b.ensureHdr(i)
		sqe.Opcode = ioringOpSendmsg
		sqe.Addr = uint64(uintptr(unsafe.Pointer(&b.msgs[i].Hdr)))
	}
	r.sqes[idx] = sqe
	if !r.noSqArray {
		r.sqArray[idx] = idx
	}
	r.tail++
}

// publish makes every SQE pushed since the last chunk visible to the kernel.
func (r *txRing) publish() { atomic.StoreUint32(r.sqTail, r.tail) }

func (r *txRing) sysEnter(submit, need uint32) unix.Errno {
	_, _, errno := unix.Syscall6(unix.SYS_IO_URING_ENTER,
		uintptr(r.fd), uintptr(submit), uintptr(need),
		uintptr(ioringEnterGetEvents), 0, 0)
	return errno
}

// ringEnter submits this chunk's SQEs and waits until every pushed message has
// completed. EINTR, EAGAIN and ENOMEM are retried: the kernel may have consumed
// some SQEs before those, so each retry resubmits only tail - sqHead and asks
// for the completions still missing. Consecutive zero-progress EAGAIN/ENOMEM
// retries are bounded (and break early on shutdown when nothing is in flight)
// so memory pressure cannot spin a worker forever. Any hard error drops and
// rewinds only unconsumed SQEs and drains any SQEs already consumed by the
// kernel before returning.
func (a *LinuxUDPAdapter) ringEnter(w int, want uint32) {
	r := a.workers[w].ring
	chunkStart := r.tail - want
	r.publish()
	var reaped uint32
	emptyRetries := 0
	for reaped < want {
		prevHead := atomic.LoadUint32(r.sqHead)
		submit := r.tail - prevHead
		need := want - reaped
		errno := r.enter(submit, need)
		switch errno {
		case 0, unix.EINTR:
			reaped += a.reapCQEs(w)
			emptyRetries = 0
		// EWOULDBLOCK is EAGAIN on Linux.
		case unix.EAGAIN, unix.ENOMEM:
			got := a.reapCQEs(w)
			reaped += got
			if reaped >= want {
				return
			}
			head := atomic.LoadUint32(r.sqHead)
			if head != prevHead || got > 0 {
				emptyRetries = 0
				continue
			}
			if a.closed.Load() && r.tail-head == want-reaped {
				a.abandonAndDrain(w, chunkStart, reaped)
				return
			}
			emptyRetries++
			if emptyRetries >= ringMaxEmptyRetries {
				a.abandonAndDrain(w, chunkStart, reaped)
				return
			}
			if emptyRetries <= ringSpinRetries {
				runtime.Gosched()
			} else {
				time.Sleep(time.Millisecond)
			}
		default:
			a.abandonAndDrain(w, chunkStart, reaped)
			return
		}
	}
}

// abandonAndDrain drops and rewinds only unconsumed SQEs [sqHead, tail), then
// waits for any SQEs the kernel already consumed in this chunk so the caller's
// batch/scratch reset never races in-flight kernel reads.
func (a *LinuxUDPAdapter) abandonAndDrain(w int, chunkStart, reaped uint32) {
	r := a.workers[w].ring
	reaped += a.reapCQEs(w)
	consumed := a.abandonSQEs(w) - chunkStart
	for reaped < consumed {
		errno := r.enter(0, consumed-reaped)
		got := a.reapCQEs(w)
		reaped += got
		if errno != 0 && errno != unix.EINTR && errno != unix.EAGAIN && errno != unix.ENOMEM {
			return
		}
		if got == 0 && (errno == unix.EAGAIN || errno == unix.ENOMEM) {
			runtime.Gosched()
		}
	}
}

// reapCQEs hands every posted completion to handleCQE and returns how many.
func (a *LinuxUDPAdapter) reapCQEs(w int) uint32 {
	r := a.workers[w].ring
	head := atomic.LoadUint32(r.cqHead)
	tail := atomic.LoadUint32(r.cqTail)
	var n uint32
	for head != tail {
		a.handleCQE(w, &r.cqes[head&r.cqMask])
		head++
		n++
	}
	atomic.StoreUint32(r.cqHead, head)
	return n
}

// abandonSQEs credits the SQEs the kernel never consumed, then rewinds the
// local tail to the kernel head so they cannot be submitted by a later chunk.
func (a *LinuxUDPAdapter) abandonSQEs(w int) uint32 {
	r := a.workers[w].ring
	head := atomic.LoadUint32(r.sqHead)
	for t := head; t != r.tail; t++ {
		sqe := &r.sqes[t&r.sqMask]
		sock := int(sqe.UserData >> 32)
		i := int(sqe.UserData & 0xffffffff)
		if sock < 0 || sock >= MaxPorts {
			continue
		}
		b := &a.workers[w].batches[sock]
		if i < 0 || i >= b.n {
			continue
		}
		b.errs.Add(1)
		b.dropped.Add(uint64(b.segs[i]))
	}
	r.tail = head
	atomic.StoreUint32(r.sqTail, r.tail)
	return head
}

// handleCQE applies the exact sendMsgs/flushBatch outcome rules to one
// completed SQE. user_data is (socket index << 32) | message index.
func (a *LinuxUDPAdapter) handleCQE(w int, cqe *ioUringCqe) {
	sock := int(cqe.UserData >> 32)
	i := int(cqe.UserData & 0xffffffff)
	if w < 0 || w >= len(a.workers) || sock < 0 || sock >= MaxPorts {
		return
	}
	b := &a.workers[w].batches[sock]
	if i < 0 || i >= b.n {
		return
	}
	if cqe.Res >= 0 {
		return
	}
	fd := a.fds[sock]
	errno := unix.Errno(-cqe.Res)

	// The kernel refused a multi-segment train: turn every GSO path off and
	// resend this train as plain datagrams so no datagram is lost.
	if b.segs[i] > 1 && (errno == unix.EIO || errno == unix.EINVAL || errno == unix.ENOPROTOOPT) {
		a.disableGSO()
		b.ensureHdr(i)
		if sent := a.sendPlain(fd, b, i, i+1); sent < int(b.segs[i]) {
			b.dropped.Add(uint64(int(b.segs[i]) - sent))
		}
		return
	}

	// IORING_OP_SEND with addr2 is newer than io_uring itself: a kernel that
	// refuses it sends this plain message through the shared sendmmsg path.
	if b.segs[i] == 1 && (errno == unix.EINVAL || errno == unix.EOPNOTSUPP) {
		a.directSend.Store(false)
		b.ensureHdr(i)
		if sent, _ := a.sendMsgs(fd, b, b.msgs[i:i+1]); sent < 1 {
			b.dropped.Add(uint64(b.segs[i]))
		}
		return
	}

	// Backpressure: wait for POLLOUT and retry just this message through the
	// shared sendmmsg path, which counts waits, hard errors and short sends.
	if errno == unix.EAGAIN || errno == unix.EWOULDBLOCK {
		b.ensureHdr(i)
		sent, err := a.sendMsgs(fd, b, b.msgs[i:i+1])
		if sent < 1 && b.gso && b.gsoRejection(err) {
			a.disableGSO()
			if plain := a.sendPlain(fd, b, i, i+1); plain < int(b.segs[i]) {
				b.dropped.Add(uint64(int(b.segs[i]) - plain))
			}
		} else if sent < 1 {
			b.dropped.Add(uint64(b.segs[i]))
		}
		return
	}

	b.errs.Add(1)
	b.dropped.Add(uint64(b.segs[i]))
}

// ringSubmitAll flushes one worker's queued batches through its ring in
// chunks no larger than the ring. Batches stay queued until every chunk has
// completed, so the scratch and msghdrs outlive all sends.
func (a *LinuxUDPAdapter) ringSubmitAll(w int) {
	ws := &a.workers[w]
	r := ws.ring
	if r == nil {
		return
	}
	direct := a.directSend.Load() && a.stickyGSO.Load()
	s, i := 0, 0
	for {
		for s < MaxPorts && i >= ws.batches[s].n {
			s++
			i = 0
		}
		if s == MaxPorts {
			return
		}
		var queued uint32
		for s < MaxPorts && queued < r.entries {
			b := &ws.batches[s]
			for i < b.n && queued < r.entries {
				r.push(a, s, b, i, direct)
				i++
				queued++
			}
			if i == b.n {
				s++
				i = 0
			}
		}
		a.ringEnter(w, queued)
		// The kernel read Go buffers and sockaddrs until the last SQE
		// completed; keep the adapter, and with it those slices, alive.
		runtime.KeepAlive(a)
	}
}

// ringSubmit flushes one socket's batch through the ring. It is the mid-tick
// path: the rest of the worker's scratch must stay untouched until
// FlushWorker, so only this batch is queued. The caller resets the batch.
func (a *LinuxUDPAdapter) ringSubmit(w, sock int) {
	b := &a.workers[w].batches[sock]
	direct := a.directSend.Load() && a.stickyGSO.Load()
	r := a.workers[w].ring
	if r == nil {
		return
	}
	for i := 0; i < b.n; i++ {
		r.push(a, sock, b, i, direct)
	}
	if b.n > 0 {
		a.ringEnter(w, uint32(b.n))
		runtime.KeepAlive(a)
	}
}

// BindWorkerThread tries to upgrade worker w to SINGLE_ISSUER | DEFER_TASKRUN.
// All subsequent submits for an upgraded worker must stay on the OS thread
// locked by Engine.fanLoop before it calls BindWorkerThread.
func (a *LinuxUDPAdapter) BindWorkerThread(w int) {
	if w < 0 || w >= len(a.workers) {
		return
	}
	ws := &a.workers[w]
	if ws.bound {
		return
	}
	defer a.finishBind(ws)
	old := ws.ring
	if old == nil || old.singleIssuer {
		return
	}
	flags := uint32(ioringSetupSingleIssuer | ioringSetupDeferTaskrun |
		ioringSetupCoopTaskrun | ioringSetupNoSqarray)
	r, err := newTxRingWithFlags(txRingEntries, flags)
	if err != nil {
		flags &^= ioringSetupNoSqarray
		if r, err = newTxRingWithFlags(txRingEntries, flags); err != nil {
			return
		}
	}
	a.registerFixedFilesOn(r)
	ws.ring = r
	old.close()
}

func (a *LinuxUDPAdapter) finishBind(ws *linuxWorker) {
	ws.bound = true
	total := len(a.workers)
	// Each worker publishes its ring before incrementing the count.
	if int(a.boundCount.Add(1)) == total {
		single, fixed := a.boundRings()
		log.Printf("io_uring bound: single_issuer=%d/%d fixed=%d/%d", single, total, fixed, total)
	}
}

// boundRings counts the final modes after all workers finish binding.
func (a *LinuxUDPAdapter) boundRings() (single, fixed int) {
	const boundFlags = ioringSetupSingleIssuer | ioringSetupDeferTaskrun
	for w := range a.workers {
		if r := a.workers[w].ring; r != nil && r.flags&boundFlags == boundFlags {
			single++
		}
	}
	fixed, _ = a.FixedFiles()
	return single, fixed
}

// initRings gives each worker a ring. A failed setup (ENOSYS, EPERM, ENOMEM,
// io_uring_disabled) leaves that worker on the sendmmsg path silently. The
// flag sets are all multi-thread safe, so a unit test or the single-worker
// engine path never trips SINGLE_ISSUER's -EEXIST.
func (a *LinuxUDPAdapter) initRings() {
	flags := [...]uint32{
		ioringSetupCoopTaskrun | ioringSetupNoSqarray,
		ioringSetupCoopTaskrun,
		0,
	}
	for w := range a.workers {
		for _, f := range flags {
			if r, err := newTxRingWithFlags(txRingEntries, f); err == nil {
				a.workers[w].ring = r
				break
			}
		}
	}
}

// registerFixedFiles installs the bound sockets as each ring's fixed file
// table. A ring that refuses keeps using real fds.
func (a *LinuxUDPAdapter) registerFixedFiles() {
	for w := range a.workers {
		if r := a.workers[w].ring; r != nil {
			a.registerFixedFilesOn(r)
		}
	}
}

// registerFixedFilesOn installs a.fds as r's fixed file table.
func (a *LinuxUDPAdapter) registerFixedFilesOn(r *txRing) {
	fds := make([]int32, MaxPorts)
	for i, fd := range a.fds {
		fds[i] = int32(fd)
	}
	_, _, errno := unix.Syscall6(unix.SYS_IO_URING_REGISTER, uintptr(r.fd),
		uintptr(ioringRegisterFiles), uintptr(unsafe.Pointer(&fds[0])), uintptr(len(fds)), 0, 0)
	r.fixedFiles = errno == 0
}

// RingFlags names the setup flags of the first active ring for the startup log.
func (a *LinuxUDPAdapter) RingFlags() string {
	for w := range a.workers {
		r := a.workers[w].ring
		if r == nil {
			continue
		}
		name := "none"
		if r.flags&ioringSetupCoopTaskrun != 0 {
			name = "coop"
		}
		if r.noSqArray {
			name += "+nosq"
		}
		if r.singleIssuer {
			name += "+single"
		}
		return name
	}
	return "none"
}

func (a *LinuxUDPAdapter) closeRings() {
	for w := range a.workers {
		if r := a.workers[w].ring; r != nil {
			r.close()
			a.workers[w].ring = nil
		}
	}
}
