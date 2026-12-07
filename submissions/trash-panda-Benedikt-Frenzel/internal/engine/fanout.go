package engine

import (
	"math"

	"trash-panda/internal/protocol"
	"trash-panda/internal/terrain"
)

// fanWorker is one goroutine of the fixed fan-out pool, with its own scratch
// so workers never share writable memory.
type fanWorker struct {
	id     int
	gen    uint64   // stamp generation, bumped by 2 per viewer
	stamp  []uint64 // per slot: generation | player id, sized MaxPlayers
	next   []uint64 // this viewer's visible set, packed (id<<32 | slot)
	leaves []uint32 // ids that left view
	recs   []byte   // STATE records to send this tick
	unrel  []byte   // this viewer's unreliable snapshot
}

// fanout distributes the active players over the pool and flushes each
// worker's send batch. The pool is created once; a tick spawns nothing.
func (e *Engine) fanout() {
	n := len(e.active)
	if n == 0 {
		return
	}
	chunks := (n + fanChunk - 1) / fanChunk
	if len(e.workers) == 1 {
		w := e.workers[0]
		for i := 0; i < chunks; i++ {
			lo := i * fanChunk
			hi := min(lo+fanChunk, n)
			for j := lo; j < hi; j++ {
				e.fanPlayer(w, e.active[j])
			}
		}
		e.tx.FlushWorker(w.id)
		return
	}
	e.fanChunks = chunks
	e.fanNext.Store(0)
	e.fanWG.Add(len(e.workers))
	for range e.workers {
		e.fanStart <- struct{}{}
	}
	e.fanWG.Wait()
}

func (e *Engine) fanLoop(w *fanWorker) {
	defer e.poolWG.Done()
	for range e.fanStart {
		for {
			i := int(e.fanNext.Add(1)) - 1
			if i >= e.fanChunks {
				break
			}
			lo := i * fanChunk
			hi := min(lo+fanChunk, len(e.active))
			for j := lo; j < hi; j++ {
				e.fanPlayer(w, e.active[j])
			}
		}
		e.tx.FlushWorker(w.id)
		e.fanWG.Done()
	}
}

// fanPlayer builds one viewer's tick: AOI scan, generation-stamped visible-set
// diff (INFO for entrants, LEAVE for leavers), STATE records and TICK_END.
func (e *Engine) fanPlayer(w *fanWorker, v int32) {
	vx, vy := e.x[v], e.y[v]
	tick := e.tick
	prev := e.vis[v]
	w.recs = w.recs[:0]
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

	keptN := 0
	g := &e.grid
	rowLo := cellAxis(vy - aoiKeep)
	rowHi := cellAxis(vy + aoiKeep)
	for gy := rowLo; gy <= rowHi; gy++ {
		top := float32(gy) * terrain.CellSize
		bot := top + terrain.CellSize
		var ddy float32
		if vy < top {
			ddy = top - vy
		} else if vy > bot {
			ddy = vy - bot
		}
		if ddy > aoiKeep {
			continue
		}
		wdt := float32(math.Sqrt(float64(aoiKeep2-ddy*ddy))) + 0.01
		x0 := cellAxis(vx - wdt)
		x1 := cellAxis(vx + wdt)
		row := gy * terrain.Grid
		a := g.start[row+x0]
		b := g.start[row+x1+1]
		slots := g.slot[a:b]
		pxs := g.px[a:b]
		pys := g.py[a:b]
		gids := g.gid[a:b]
		for k := range slots {
			s := int32(slots[k])
			if s == v {
				continue
			}
			ddx := pxs[k] - vx
			dey := pys[k] - vy
			d2 := ddx*ddx + dey*dey
			if d2 > aoiKeep2 {
				continue
			}
			id := gids[k]
			seen := w.stamp[s] == was|uint64(id)
			if !seen && d2 > aoiRadius2 {
				continue
			}
			w.stamp[s] = kept | uint64(id)
			w.next = append(w.next, uint64(id)<<32|uint64(uint32(s)))
			if !seen {
				e.rel[v] = protocol.AppendInfo(e.rel[v], id, e.names[s])
				w.addRecord(e, s)
			} else {
				keptN++
				if d2 <= nearRadius2 || (tick+id)%farEvery == 0 {
					w.addRecord(e, s)
				}
			}
		}
	}

	// The leave pass is another walk over last tick's set; when every one of
	// them was seen again there is nothing to leave.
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

	unrel := w.unrel[:0]
	recs := w.recs
	for len(recs) > 0 {
		n := min(len(recs)/protocol.StateRecordSize, stateChunk)
		unrel = protocol.AppendState(unrel, tick, recs[:n*protocol.StateRecordSize])
		recs = recs[n*protocol.StateRecordSize:]
	}
	unrel = protocol.AppendTickEnd(unrel, tick, e.moveSeq[v], vx, vy, e.flags[v], e.layer[v])
	w.unrel = unrel
	e.tx.SendTickBatch(w.id, e.session[v], tick, e.rel[v], unrel)
}

func (w *fanWorker) addRecord(e *Engine, s int32) {
	off := int(s) * protocol.StateRecordSize
	w.recs = append(w.recs, e.recs[off:off+protocol.StateRecordSize]...)
}
