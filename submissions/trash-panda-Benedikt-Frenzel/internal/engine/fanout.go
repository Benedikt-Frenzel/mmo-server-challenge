package engine

import (
	"math"
	"slices"

	"trash-panda/internal/protocol"
	"trash-panda/internal/terrain"
)

// fanWorker is one goroutine of the fixed fan-out pool, with its own scratch
// so workers never share writable memory.
type fanWorker struct {
	id     int
	cand   []uint64 // this viewer's visible players, packed (id<<32 | slot)
	merged []uint64 // next visible set
	leaves []uint32 // ids that left view
	recs   []byte   // STATE records to send this tick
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

// fanPlayer builds one viewer's tick: AOI scan, sorted visible-ID merge-diff
// (INFO for entrants, LEAVE for leavers), STATE records and TICK_END.
func (e *Engine) fanPlayer(w *fanWorker, v int32) {
	vx, vy := e.x[v], e.y[v]
	tick := e.tick
	prev := e.vis[v]
	cand := w.cand[:0]
	w.recs = w.recs[:0]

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
		for k := a; k < b; k++ {
			s := int32(g.items[k])
			if s == v {
				continue
			}
			ddx := e.x[s] - vx
			dey := e.y[s] - vy
			d2 := ddx*ddx + dey*dey
			if d2 > aoiKeep2 {
				continue
			}
			id := e.id[s]
			if idx := searchVisible(prev, id); idx >= 0 {
				cand = append(cand, prev[idx])
			} else if d2 <= aoiRadius2 {
				cand = append(cand, uint64(id)<<32|uint64(uint32(s)))
			}
		}
	}
	slices.Sort(cand)

	merged := w.merged[:0]
	leaves := w.leaves[:0]
	i, j := 0, 0
	for i < len(prev) || j < len(cand) {
		switch {
		case j >= len(cand) || i < len(prev) && prev[i] < cand[j]:
			leaves = append(leaves, uint32(prev[i]>>32))
			i++
		case i >= len(prev) || cand[j] < prev[i]:
			id := uint32(cand[j] >> 32)
			s := int32(uint32(cand[j]))
			e.rel[v] = protocol.AppendInfo(e.rel[v], id, e.names[s])
			w.addRecord(e, s)
			merged = append(merged, cand[j])
			j++
		default:
			s := int32(uint32(cand[j]))
			id := uint32(cand[j] >> 32)
			ddx := e.x[s] - vx
			dey := e.y[s] - vy
			if ddx*ddx+dey*dey <= nearRadius2 || (tick+id)%farEvery == 0 {
				w.addRecord(e, s)
			}
			merged = append(merged, cand[j])
			i++
			j++
		}
	}
	for off := 0; off < len(leaves); off += leaveChunk {
		end := min(off+leaveChunk, len(leaves))
		e.rel[v] = protocol.AppendLeave(e.rel[v], tick, leaves[off:end])
	}
	e.vis[v] = append(e.vis[v][:0], merged...)
	w.merged = merged
	w.leaves = leaves[:0]
	w.cand = cand

	unrel := e.unrel[v][:0]
	recs := w.recs
	for len(recs) > 0 {
		n := min(len(recs)/protocol.StateRecordSize, stateChunk)
		unrel = protocol.AppendState(unrel, tick, recs[:n*protocol.StateRecordSize])
		recs = recs[n*protocol.StateRecordSize:]
	}
	unrel = protocol.AppendTickEnd(unrel, tick, e.moveSeq[v], vx, vy, e.flags[v], e.layer[v])
	e.unrel[v] = unrel
	if rel := e.rel[v]; len(rel) > 0 {
		e.relArg[v][0] = rel
		e.tx.SendTickBatch(w.id, e.session[v], tick, e.relArg[v][:], unrel)
	} else {
		e.tx.SendTickBatch(w.id, e.session[v], tick, nil, unrel)
	}
}

func (w *fanWorker) addRecord(e *Engine, s int32) {
	off := int(s) * protocol.StateRecordSize
	w.recs = append(w.recs, e.recs[off:off+protocol.StateRecordSize]...)
}

// searchVisible binary-searches a sorted visible set for an id.
func searchVisible(vis []uint64, id uint32) int {
	lo, hi := 0, len(vis)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if uint32(vis[mid]>>32) < id {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(vis) && uint32(vis[lo]>>32) == id {
		return lo
	}
	return -1
}
