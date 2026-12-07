package engine

import (
	"math"

	"trash-panda/internal/protocol"
	"trash-panda/internal/terrain"
)

const (
	// fanChunk is how many active players one worker claims at a time before
	// stealing the next block, so dense hotspots spread over every worker.
	fanChunk = 16
	// nearScan is the near-ring cell radius: 50 plus slack so the cell walk
	// never misses a player at exactly 50.
	nearScan  = 55.0
	nearScan2 = nearScan * nearScan
)

// fanWorker is one goroutine of the fixed fan-out pool, with its own scratch
// so workers never share writable memory.
type fanWorker struct {
	id     int
	start  chan struct{}
	gen    uint64   // stamp generation, bumped by 2 per viewer
	stamp  []uint64 // per slot: generation | player id, sized MaxPlayers
	next   []uint64 // players to append to the visible set, packed (id<<32 | slot)
	leaves []uint32 // ids that left view
	recs   []byte   // STATE records to send this tick
	unrel  []byte   // this viewer's unreliable snapshot
}

// fanout runs the pool over the active players and flushes each worker's send
// batch. Workers steal fixed-size chunks off a shared cursor, so a dense
// hotspot is spread over all of them instead of pinning a socket to one. The
// pool is created once; a tick spawns nothing.
func (e *Engine) fanout() {
	if len(e.active) == 0 {
		return
	}
	e.fanCursor.Store(0)
	if len(e.workers) == 1 {
		e.fanPlayers(e.workers[0], e.active)
		return
	}
	e.fanWG.Add(len(e.workers))
	for _, w := range e.workers {
		w.start <- struct{}{}
	}
	e.fanWG.Wait()
}

func (e *Engine) fanLoop(w *fanWorker) {
	defer e.poolWG.Done()
	for range w.start {
		e.fanPlayers(w, e.active)
		e.fanWG.Done()
	}
}

func (e *Engine) fanPlayers(w *fanWorker, slots []int32) {
	for {
		off := int(e.fanCursor.Add(fanChunk)) - fanChunk
		if off >= len(slots) {
			break
		}
		for _, slot := range slots[off:min(off+fanChunk, len(slots))] {
			e.fanPlayer(w, slot)
		}
	}
	e.tx.FlushWorker(w.id)
}

// fanPlayer builds one viewer's tick: the near ring (r <= 50) is refreshed
// every tick; the far ring is refreshed on the viewer's 4-tick cycle, which
// also rebuilds the visible set and emits LEAVE for leavers.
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

	full := (tick+e.id[v])%farEvery == 0
	scan, scan2 := float32(nearScan), float32(nearScan2)
	if full {
		scan, scan2 = aoiKeep, aoiKeep2
	}

	keptN := 0
	g := &e.grid
	rowLo := cellAxis(vy - scan)
	rowHi := cellAxis(vy + scan)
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
			if d2 > scan2 {
				continue
			}
			id := gids[k]
			seen := w.stamp[s] == was|uint64(id)
			if !seen {
				// Entry only inside 150, and off the cycle only inside 50.
				if d2 > aoiRadius2 || (!full && d2 > nearRadius2) {
					continue
				}
				e.rel[v] = protocol.AppendInfo(e.rel[v], id, e.names[s])
				w.addRecord(e, s)
				w.stamp[s] = kept | uint64(id)
				w.next = append(w.next, uint64(id)<<32|uint64(uint32(s)))
				continue
			}
			w.stamp[s] = kept | uint64(id)
			if full {
				w.next = append(w.next, uint64(id)<<32|uint64(uint32(s)))
				w.addRecord(e, s)
				keptN++
			} else if d2 <= nearRadius2 {
				w.addRecord(e, s)
			}
		}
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
