package engine

import (
	"trash-panda/internal/protocol"
	"trash-panda/internal/terrain"
)

// spatialGrid is the 400x400 counting-sort bucket grid: every active player
// lands in the cell of its position, and each cell's entries are contiguous.
// The player fields are stored alongside the slots so a cell scan reads memory
// in order, and the packed STATE record is prebuilt for grid-index gathers.
type spatialGrid struct {
	start  []uint32 // cells+1 prefix offsets into the entry arrays
	slot   []uint32
	px, py []float32
	gid    []uint32
	rec    []byte   // 13-byte STATE record per entry, in grid order
	cursor []uint32 // per-cell write positions while filling
}

func newGrid(maxPlayers int) spatialGrid {
	cells := terrain.Grid * terrain.Grid
	return spatialGrid{
		start:  make([]uint32, cells+1),
		slot:   make([]uint32, maxPlayers),
		px:     make([]float32, maxPlayers),
		py:     make([]float32, maxPlayers),
		gid:    make([]uint32, maxPlayers),
		rec:    make([]byte, maxPlayers*protocol.StateRecordSize),
		cursor: make([]uint32, cells),
	}
}

// build buckets every active player by cell with 0 heap allocations.
func (g *spatialGrid) build(e *Engine) {
	cells := terrain.Grid * terrain.Grid
	clear(g.start)
	for _, s := range e.active {
		g.start[cellIndex(e.x[s], e.y[s])]++
	}
	var sum uint32
	for i := 0; i < cells; i++ {
		c := g.start[i]
		g.start[i] = sum
		sum += c
	}
	g.start[cells] = sum

	copy(g.cursor, g.start[:cells])
	for _, s := range e.active {
		c := cellIndex(e.x[s], e.y[s])
		k := g.cursor[c]
		g.cursor[c]++
		g.slot[k] = uint32(s)
		g.px[k] = e.x[s]
		g.py[k] = e.y[s]
		g.gid[k] = e.id[s]
		off := int(k) * protocol.StateRecordSize
		protocol.AppendStateRecord(g.rec[off:off], e.id[s], e.x[s], e.y[s], e.flags[s])
	}
}

// refreshFlags rewrites each packed record's flags byte in grid order after
// Rules.OnTick commits hat/emote changes that happened after the grid build.
func (g *spatialGrid) refreshFlags(e *Engine) {
	last := protocol.StateRecordSize - 1
	for k, s := range g.slot[:len(e.active)] {
		g.rec[k*protocol.StateRecordSize+last] = e.flags[s]
	}
}

// cellIndex is the row-major cell of a world position, clamped to the grid.
func cellIndex(x, y float32) uint32 {
	return uint32(cellAxis(y)*terrain.Grid + cellAxis(x))
}

func cellAxis(v float32) int {
	i := int(v / terrain.CellSize)
	if i < 0 {
		return 0
	}
	if i >= terrain.Grid {
		return terrain.Grid - 1
	}
	return i
}
