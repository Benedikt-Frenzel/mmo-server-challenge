// Package terrain is the 400x400 four-layer world map: loading, saving,
// generating and validating terrain.txt, plus the exact core movement and
// hotspot math from docs/CORE.md and crates/common/src/core.rs.
package terrain

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"os"
	"strconv"
	"strings"
)

const (
	// Grid is the number of cells per side (docs/CORE.md: 400).
	Grid = 400
	// CellSize is the side of one cell in world units.
	CellSize = 25
	// WorldSize is the world side in world units.
	WorldSize = 10000
	// MaxLayers is the number of layers a hex mask digit can carry.
	MaxLayers = 4

	stepSize   = 5
	maxBlocked = 0.20
	windowSize = 10
	hexDigits  = "0123456789ABCDEF"
)

// Landmark is a fixed point of interest on a layer.
type Landmark struct {
	X, Y  float32
	Layer uint8
}

// Map is a 400x400 grid of layer bitmasks (bit k = layer k), row-major.
type Map struct {
	// Free is the mask of layers every new player has.
	Free uint8
	// Hot is the mask of layers the hotspot may land in.
	Hot uint8
	// Hideouts and Dumpsters are the static landmarks derived from the
	// cells by PlaceLandmarks (Generate and Load both fill them).
	Hideouts  []Landmark
	Dumpsters []Landmark

	cells []uint8
}

func newMap(cells []uint8, free, hot uint8) *Map {
	return &Map{Free: free, Hot: hot, cells: cells}
}

// Mask returns the layer bitmask of cell (c, r).
func (m *Map) Mask(c, r int) uint8 {
	if c < 0 || c >= Grid || r < 0 || r >= Grid {
		return 0
	}
	return m.cells[r*Grid+c]
}

// Set writes the layer bitmask of cell (c, r). Landmarks are not moved, so
// use it on maps you are building or checking, not on generated ones.
func (m *Map) Set(c, r int, mask uint8) {
	if c < 0 || c >= Grid || r < 0 || r >= Grid {
		return
	}
	m.cells[r*Grid+c] = mask & 0xF
}

// IsFree reports whether every new player has `layer`.
func (m *Map) IsFree(layer uint8) bool {
	return layer < MaxLayers && m.Free&(1<<layer) != 0
}

// Allows reports whether (x, y) on `layer` may be stood on.
func (m *Map) Allows(x, y float32, layer uint8) bool {
	if layer >= MaxLayers {
		return false
	}
	return m.cells[cellOf(x, y)]&(1<<layer) != 0
}

// cellOf is c = clamp(floor(x / 25), 0, 399) in f32, r likewise.
func cellOf(x, y float32) int {
	return clampCell(y)*Grid + clampCell(x)
}

func clampCell(v float32) int {
	i := int(math.Floor(float64(v / CellSize)))
	if i < 0 {
		return 0
	}
	if i > Grid-1 {
		return Grid - 1
	}
	return i
}

func clampWorld(v float32) float32 {
	if v < 0 {
		return 0
	}
	if v > WorldSize {
		return WorldSize
	}
	return v
}

// Step is one tick of core movement on this map for a player on `layer`:
// the exact f32 arithmetic of core::step_terrain.
func (m *Map) Step(x, y, dx, dy float32, layer uint8) (nx, ny float32) {
	tx := clampWorld(x + float32(dx*stepSize))
	ty := clampWorld(y + float32(dy*stepSize))
	if m.Allows(tx, ty, layer) {
		return tx, ty
	}
	if dx != 0 && m.Allows(tx, y, layer) {
		return tx, y
	}
	if dy != 0 && m.Allows(x, ty, layer) {
		return x, ty
	}
	return x, y
}

// Load reads a terrain.txt. The file format carries no landmarks, so they are
// derived deterministically from the cells afterwards.
func Load(path string) (*Map, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	m, err := parse(string(data))
	if err != nil {
		return nil, err
	}
	m.PlaceLandmarks()
	return m, nil
}

func parse(text string) (*Map, error) {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	last := -1
	for i, l := range lines {
		if l != "" {
			last = i
		}
	}
	lines = lines[:last+1]

	free := uint8(0xF)
	hot := uint8(0)
	for len(lines) > 0 {
		fields := strings.Fields(lines[0])
		if len(fields) != 2 || (fields[0] != "free" && fields[0] != "hotspot") {
			break
		}
		v, err := strconv.ParseUint(fields[1], 16, 8)
		if err != nil || v == 0 || v > 0xF {
			return nil, fmt.Errorf("header line %q: expected `%s <one hex digit 1-F>`", lines[0], fields[0])
		}
		if fields[0] == "free" {
			free = uint8(v)
		} else {
			hot = uint8(v)
		}
		lines = lines[1:]
	}
	if hot == 0 {
		hot = free
	}
	if len(lines) != Grid {
		return nil, fmt.Errorf("expected %d lines, found %d", Grid, len(lines))
	}
	cells := make([]uint8, 0, Grid*Grid)
	for r, l := range lines {
		if len(l) != Grid {
			return nil, fmt.Errorf("line %d has %d characters, expected %d", r+1, len(l), Grid)
		}
		for c := 0; c < Grid; c++ {
			d, err := strconv.ParseUint(l[c:c+1], 16, 8)
			if err != nil {
				return nil, fmt.Errorf("line %d column %d: %q is not a hex digit", r+1, c+1, l[c])
			}
			cells = append(cells, uint8(d))
		}
	}
	return newMap(cells, free, hot), nil
}

// Format renders the terrain.txt text: the two header lines when they differ
// from the defaults, then 400 rows of 400 hex digits.
func (m *Map) Format() string {
	var b strings.Builder
	b.Grow(len(m.cells) + Grid + 32)
	if m.Free != 0xF {
		fmt.Fprintf(&b, "free %X\n", m.Free)
	}
	if m.Hot != m.Free {
		fmt.Fprintf(&b, "hotspot %X\n", m.Hot)
	}
	for r := 0; r < Grid; r++ {
		row := m.cells[r*Grid : (r+1)*Grid]
		for _, d := range row {
			b.WriteByte(hexDigits[d])
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// Save writes the map to path.
func (m *Map) Save(path string) error {
	return os.WriteFile(path, []byte(m.Format()), 0o644)
}

// Validate checks the core map rules (docs/CORE.md -> Terrain -> valid maps):
// at most 20% blocked, every allowed (cell, layer) state connected, every
// aligned 10x10 window holding a non-blocked cell, and every free state
// reachable through free layers only.
func (m *Map) Validate() error {
	if len(m.cells) != Grid*Grid {
		return fmt.Errorf("map has %d cells, want %d", len(m.cells), Grid*Grid)
	}
	var errs []string
	blocked := 0
	for _, c := range m.cells {
		if c == 0 {
			blocked++
		}
	}
	n := len(m.cells)
	if float64(blocked) > maxBlocked*float64(n) {
		errs = append(errs, fmt.Sprintf("%.1f%% of cells are blocked ('0'); at most %.0f%% may be",
			100*float64(blocked)/float64(n), 100*maxBlocked))
	}

	badWindows, firstBad := 0, -1
	for wy := 0; wy*windowSize < Grid; wy++ {
		for wx := 0; wx*windowSize < Grid; wx++ {
			open := false
			for r := wy * windowSize; r < min((wy+1)*windowSize, Grid) && !open; r++ {
				for c := wx * windowSize; c < min((wx+1)*windowSize, Grid); c++ {
					if m.cells[r*Grid+c] != 0 {
						open = true
						break
					}
				}
			}
			if !open {
				badWindows++
				if firstBad < 0 {
					firstBad = wy*windowSize*Grid + wx*windowSize
				}
			}
		}
	}
	if firstBad >= 0 {
		errs = append(errs, fmt.Sprintf("%d aligned %dx%d-cell windows are fully blocked (first at column %d, row %d)",
			badWindows, windowSize, windowSize, firstBad%Grid, firstBad/Grid))
	}

	states := 0
	for _, c := range m.cells {
		states += bits.OnesCount8(c)
	}
	if states == 0 {
		errs = append(errs, "no cell allows any layer")
	} else if reached := reachable(m.cells); reached != states {
		errs = append(errs, fmt.Sprintf("not connected: %d of %d (cell, layer) states can't be reached from the first open one",
			states-reached, states))
	}

	if m.Free&1 == 0 {
		errs = append(errs, "layer 0 must be free (new players spawn on it): the `free` mask needs bit 0")
	}
	layer0 := false
	for _, c := range m.cells {
		if c&1 != 0 {
			layer0 = true
			break
		}
	}
	if !layer0 {
		errs = append(errs, "no cell allows layer 0, so a new player has nowhere to stand")
	}
	if m.Hot&^m.Free != 0 {
		errs = append(errs, fmt.Sprintf("hotspot layers %X include locked layers (free is %X): the hotspot must be where every new player can go", m.Hot, m.Free))
	}
	hotCells := false
	for _, c := range m.cells {
		if c&m.Hot != 0 {
			hotCells = true
			break
		}
	}
	if !hotCells {
		errs = append(errs, "no cell allows a hotspot layer, so the hotspot has nowhere to land")
	}
	freeCells := make([]uint8, len(m.cells))
	freeStates := 0
	for i, c := range m.cells {
		freeCells[i] = c & m.Free
		freeStates += bits.OnesCount8(freeCells[i])
	}
	if freeStates > 0 {
		if reached := reachable(freeCells); reached != freeStates {
			errs = append(errs, fmt.Sprintf("free layers not connected: a new player can't reach %d of %d (cell, free layer) states without a locked layer",
				freeStates-reached, freeStates))
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "\n"))
	}
	return nil
}

// reachable counts the (cell, layer) states reachable from the first allowed
// one, stepping to 4-neighbours on the same layer or switching layer in a
// cell that allows both.
func reachable(cells []uint8) int {
	n := len(cells)
	first := -1
	for i, c := range cells {
		if c != 0 {
			first = i
			break
		}
	}
	if first < 0 {
		return 0
	}
	seen := make([]bool, n*MaxLayers)
	queue := make([]uint32, 0, 1024)
	seedLayer := uint8(bits.TrailingZeros8(cells[first]))
	seen[int(seedLayer)*n+first] = true
	queue = append(queue, uint32(first)<<2|uint32(seedLayer))
	reached := 1
	for head := 0; head < len(queue); head++ {
		v := queue[head]
		cell := int(v >> 2)
		layer := uint8(v & 3)
		c := cell % Grid
		r := cell / Grid
		visit := func(nb int, l uint8) {
			if !seen[int(l)*n+nb] && cells[nb]&(1<<l) != 0 {
				seen[int(l)*n+nb] = true
				queue = append(queue, uint32(nb)<<2|uint32(l))
				reached++
			}
		}
		if c+1 < Grid {
			visit(cell+1, layer)
		}
		if c > 0 {
			visit(cell-1, layer)
		}
		if r+1 < Grid {
			visit(cell+Grid, layer)
		}
		if r > 0 {
			visit(cell-Grid, layer)
		}
		for l := uint8(0); l < MaxLayers; l++ {
			if l != layer {
				visit(cell, l)
			}
		}
	}
	return reached
}
