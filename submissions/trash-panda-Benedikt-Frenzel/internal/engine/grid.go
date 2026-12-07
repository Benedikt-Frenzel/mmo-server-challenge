package engine

import "trash-panda/internal/terrain"

// spatialGrid is the 400x400 counting-sort bucket grid: every active player
// lands in the cell of its position, and each cell's slots are contiguous.
type spatialGrid struct {
	start  []uint32 // cells+1 prefix offsets into items
	items  []uint32 // player slots sorted by cell
	cursor []uint32 // per-cell write positions while filling items
}

func newGrid(maxPlayers int) spatialGrid {
	cells := terrain.Grid * terrain.Grid
	return spatialGrid{
		start:  make([]uint32, cells+1),
		items:  make([]uint32, maxPlayers),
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
		g.items[g.cursor[c]] = uint32(s)
		g.cursor[c]++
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
