package engine

import (
	"math"
	"runtime"

	"trash-panda/internal/protocol"
	"trash-panda/internal/terrain"
	"trash-panda/internal/transport"
)

// workerThreadBinder is optionally implemented by a Transport whose send path
// needs one fixed OS thread per worker (io_uring SINGLE_ISSUER rings).
type workerThreadBinder interface {
	BindWorkerThread(worker int)
}

// fanWorker is one goroutine of the fixed fan-out pool, with its own scratch
// so workers never share writable memory.
type fanWorker struct {
	id      int
	start   chan struct{}
	slots   []int32  // this tick's active players, by socket, in grid order
	gen     uint64   // stamp generation, bumped by 2 per viewer
	stamp   []uint64 // per slot: generation | player id, sized MaxPlayers
	next    []uint64 // players to append to the visible set, packed (id<<32 | slot)
	leaves  []uint32 // ids that left view
	idx     []uint32 // grid indexes of this viewer's STATE records
	unrel   []byte   // this viewer's unreliable snapshot
	tickEnd []byte   // this viewer's encoded TICK_END frame
}

// fanout runs the pool over the active players and flushes each worker's send
// batch. Each socket has a single sender, avoiding contention in the kernel.
func (e *Engine) fanout() {
	if len(e.active) == 0 {
		return
	}
	if len(e.workers) == 1 {
		w := e.workers[0]
		for _, s := range e.grid.slot[:len(e.active)] {
			e.fanPlayer(w, int32(s))
		}
		e.tx.FlushWorker(w.id)
		return
	}
	// One pass over the grid's cell order partitions e.active by owning socket,
	// so each worker walks only its own players in spatial order.
	for _, w := range e.workers {
		w.slots = w.slots[:0]
	}
	for _, s := range e.grid.slot[:len(e.active)] {
		slot := int32(s)
		k := int(e.session[slot]&(transport.MaxPorts-1)) % len(e.workers)
		w := e.workers[k]
		w.slots = append(w.slots, slot)
	}
	e.fanWG.Add(len(e.workers))
	for _, w := range e.workers {
		w.start <- struct{}{}
	}
	e.fanWG.Wait()
}

func (e *Engine) fanLoop(w *fanWorker) {
	defer e.poolWG.Done()
	bound := false
	for range w.start {
		if !bound {
			if b, ok := e.tx.(workerThreadBinder); ok {
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				b.BindWorkerThread(w.id)
			}
			bound = true
		}
		e.fanPlayers(w, w.slots)
		e.fanWG.Done()
	}
}

func (e *Engine) fanPlayers(w *fanWorker, slots []int32) {
	for _, slot := range slots {
		e.fanPlayer(w, slot)
	}
	e.tx.FlushWorker(w.id)
}

// fanFringe scans row entries [lo, hi) with the distance test the split scan
// still needs outside the guaranteed-inside [ia, ib) range. It returns the
// number of already-visible players kept on a full tick.
func (e *Engine) fanFringe(w *fanWorker, v int32, vx, vy, scan2 float32,
	slots []uint32, pxs, pys []float32, gids []uint32,
	base, lo, hi uint32, was, kept uint64, full bool) int {
	keptN := 0
	for pos := lo; pos < hi; pos++ {
		k := int(pos - base)
		s := int32(slots[k])
		if s == v {
			continue
		}
		ddx := pxs[k] - vx
		dey := pys[k] - vy
		d2 := ddx*ddx + dey*dey
		if d2 > scan2 {
			continue
		}
		id := gids[k]
		if w.stamp[s] != was|uint64(id) {
			// Entry only inside 150, and off the cycle only inside 50.
			if d2 > aoiRadius2 {
				continue
			}
			e.rel[v] = protocol.AppendInfo(e.rel[v], id, e.names[s])
			w.idx = append(w.idx, pos)
			w.stamp[s] = kept | uint64(id)
			w.next = append(w.next, uint64(id)<<32|uint64(uint32(s)))
			continue
		}
		if full {
			w.stamp[s] = kept | uint64(id)
			w.next = append(w.next, uint64(id)<<32|uint64(uint32(s)))
			w.idx = append(w.idx, pos)
			keptN++
		} else {
			w.idx = append(w.idx, pos)
		}
	}
	return keptN
}

// fanPlayer builds one viewer's tick: the near ring (r <= 50) is refreshed
// every tick; the far ring is refreshed on the viewer's 4-tick cycle, which
// also rebuilds the visible set and emits LEAVE for leavers.
func (e *Engine) fanPlayer(w *fanWorker, v int32) {
	vx, vy := e.x[v], e.y[v]
	tick := e.tick
	prev := e.vis[v]
	w.idx = w.idx[:0]
	w.next = w.next[:0]
	w.leaves = w.leaves[:0]

	w.gen += 2
	if w.gen >= 1<<32 { // the generation half of the stamp wrapped
		clear(w.stamp)
		w.gen = 2
	}
	was, kept := w.gen<<32, (w.gen+1)<<32
	for _, p := range prev {
		w.stamp[uint32(p)] = was | uint64(uint32(p>>32))
	}

	full := (tick+e.id[v])%farEvery == 0
	scan, scan2 := float32(nearRadius), float32(nearRadius2)
	fastR2 := float32(nearRadius2)
	if full {
		scan, scan2 = float32(aoiKeep), float32(aoiKeep2)
		fastR2 = float32(aoiRadius2)
	}

	keptN := 0
	g := &e.grid
	// The 0.01 pad, like wdt's slack, guards float rounding at exactly 50 so
	// the walk never misses the boundary row (full-cycle rows it adds are
	// pruned by ddy > scan below).
	rowLo := cellAxis(vy - scan - 0.01)
	rowHi := cellAxis(vy + scan + 0.01)
	half := float32(terrain.CellSize) / 2
	for gy := rowLo; gy <= rowHi; gy++ {
		top := float32(gy) * terrain.CellSize
		bot := top + terrain.CellSize
		var ddy float32
		if vy < top {
			ddy = top - vy
		} else if vy > bot {
			ddy = vy - bot
		}
		if ddy > scan {
			continue
		}
		wdt := float32(math.Sqrt(float64(scan2-ddy*ddy))) + 0.01
		x0 := cellAxis(vx - wdt)
		x1 := cellAxis(vx + wdt)
		row := gy * terrain.Grid
		a := g.start[row+x0]
		b := g.start[row+x1+1]
		if a == b {
			continue
		}
		// [ia, ib) is the entry range of the cells whose far corner is inside
		// the scan radius, so those players need no distance test.
		var ia, ib uint32
		fy := vy - (top + half)
		if fy < 0 {
			fy = -fy
		}
		fy += half
		if fy*fy <= fastR2 {
			if m := float32(math.Sqrt(float64(fastR2-fy*fy))) - 0.05; m >= 0 {
				lo := max(int(math.Ceil(float64((vx-m)/terrain.CellSize))), x0)
				hi := min(int(math.Floor(float64((vx+m)/terrain.CellSize)))-1, x1)
				if lo <= hi {
					ia = g.start[row+lo]
					ib = g.start[row+hi+1]
				}
			}
		}
		slots := g.slot[a:b]
		pxs := g.px[a:b]
		pys := g.py[a:b]
		gids := g.gid[a:b]
		if ia == ib {
			keptN += e.fanFringe(w, v, vx, vy, scan2, slots, pxs, pys, gids, a, a, b, was, kept, full)
			continue
		}
		keptN += e.fanFringe(w, v, vx, vy, scan2, slots, pxs, pys, gids, a, a, ia, was, kept, full)
		// [ia, ib) holds the players whose cell is fully inside the radius:
		// no distance math and no AOI recheck, just the stamp test.
		if full {
			for pos := ia; pos < ib; pos++ {
				k := int(pos - a)
				s := int32(slots[k])
				if s == v {
					continue
				}
				id := gids[k]
				if w.stamp[s] != was|uint64(id) {
					e.rel[v] = protocol.AppendInfo(e.rel[v], id, e.names[s])
					w.idx = append(w.idx, pos)
					w.stamp[s] = kept | uint64(id)
					w.next = append(w.next, uint64(id)<<32|uint64(uint32(s)))
					continue
				}
				w.stamp[s] = kept | uint64(id)
				w.next = append(w.next, uint64(id)<<32|uint64(uint32(s)))
				w.idx = append(w.idx, pos)
				keptN++
			}
		} else {
			for pos := ia; pos < ib; pos++ {
				k := int(pos - a)
				s := int32(slots[k])
				if s == v {
					continue
				}
				id := gids[k]
				if w.stamp[s] != was|uint64(id) {
					e.rel[v] = protocol.AppendInfo(e.rel[v], id, e.names[s])
					w.idx = append(w.idx, pos)
					w.stamp[s] = kept | uint64(id)
					w.next = append(w.next, uint64(id)<<32|uint64(uint32(s)))
					continue
				}
				w.idx = append(w.idx, pos)
			}
		}
		keptN += e.fanFringe(w, v, vx, vy, scan2, slots, pxs, pys, gids, a, ib, b, was, kept, full)
	}

	if !full {
		// Far players age out on the cycle tick; here only new near entrants
		// need adding to the live visible set.
		e.vis[v] = append(e.vis[v], w.next...)
	} else {
		// The leave pass is another walk over last tick's set; when every one
		// of them was seen again there is nothing to leave.
		if keptN != len(prev) {
			for _, p := range prev {
				if w.stamp[uint32(p)] != kept|uint64(uint32(p>>32)) {
					w.leaves = append(w.leaves, uint32(p>>32))
				}
			}
		}
		for off := 0; off < len(w.leaves); off += leaveChunk {
			end := min(off+leaveChunk, len(w.leaves))
			e.rel[v] = protocol.AppendLeave(e.rel[v], tick, w.leaves[off:end])
		}
		e.vis[v] = append(e.vis[v][:0], w.next...)
	}

	if ds, ok := e.tx.(transport.DirectStateSender); ok {
		w.tickEnd = protocol.AppendTickEnd(w.tickEnd[:0], tick, e.moveSeq[v], vx, vy, e.flags[v], e.layer[v])
		ds.SendTickState(w.id, e.session[v], tick, e.rel[v],
			transport.StateView{GridRec: g.rec, Idx: w.idx, TickEnd: w.tickEnd})
		return
	}
	unrel := w.unrel[:0]
	idx := w.idx
	// Use a single logical STATE frame when it fits the u16 length field.
	const maxFrameRecords = (1<<16 - 1 - 7) / protocol.StateRecordSize
	chunk := len(idx)
	if chunk > maxFrameRecords {
		chunk = stateFrameRecords
	}
	for len(idx) > 0 {
		n := min(len(idx), chunk)
		unrel = protocol.AppendStateGrid(unrel, tick, g.rec, idx[:n])
		idx = idx[n:]
	}
	w.unrel = protocol.AppendTickEnd(unrel, tick, e.moveSeq[v], vx, vy, e.flags[v], e.layer[v])
	e.tx.SendTickBatch(w.id, e.session[v], tick, e.rel[v], w.unrel)
}
