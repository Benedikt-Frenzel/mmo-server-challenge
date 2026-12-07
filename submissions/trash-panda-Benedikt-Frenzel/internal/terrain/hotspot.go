package terrain

import "math"

// SplitMix64 is the specified PRNG (docs/CORE.md -> The hotspot path):
// state += 0x9E3779B97F4A7C15; then two xor-shift-multiply rounds.
type SplitMix64 struct {
	State uint64
}

// Next returns the next u64.
func (r *SplitMix64) Next() uint64 {
	r.State += 0x9E3779B97F4A7C15
	z := r.State
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB
	return z ^ (z >> 31)
}

// Float64 returns a uniform draw in [0, 1) with 53 bits.
func (r *SplitMix64) Float64() float64 {
	return float64(r.Next()>>11) * (1.0 / (1 << 53))
}

// Below returns a uniform draw in [0, n).
func (r *SplitMix64) Below(n uint32) uint32 {
	return uint32((r.Next() >> 32) * uint64(n) >> 32)
}

const (
	hotspotMargin = 500.0
	hotspotJump   = 3000.0
	hotspotTries  = 1000
)

// HotspotPath is an incremental walk of the hotspot schedule. It keeps the
// running position and RNG state, so period N costs one Advance instead of
// replaying periods 0..N-1 like HotspotAt.
type HotspotPath struct {
	m   *Map
	rng SplitMix64
	x   float64
	y   float64
}

// NewHotspotPath computes period 0 for seed. It returns a value, so a caller
// that keeps it on the stack never allocates.
func (m *Map) NewHotspotPath(seed uint64) HotspotPath {
	p := HotspotPath{m: m, rng: SplitMix64{State: seed}}
	p.x, p.y = m.hotspotStart(&p.rng)
	return p
}

// At returns the current period's position.
func (p *HotspotPath) At() (x, y float32) { return float32(p.x), float32(p.y) }

// Advance moves exactly one period (60 s) forward.
func (p *HotspotPath) Advance() { p.x, p.y = p.m.hotspotAdvance(&p.rng, p.x, p.y) }

// HotspotAt is the hotspot position for `period` on this map, exactly as
// HotspotPath::new + advance compute it: splitmix64(seed), a redraw while the
// point's cell doesn't allow a hotspot layer, and snap_hotspot as fallback.
func (m *Map) HotspotAt(seed uint64, period uint32) (x, y float32) {
	p := m.NewHotspotPath(seed)
	for k := uint32(0); k < period; k++ {
		p.Advance()
	}
	return p.At()
}

func (m *Map) hotspotStart(rng *SplitMix64) (x, y float64) {
	for i := 0; i < hotspotTries; i++ {
		u := rng.Float64()
		v := rng.Float64()
		x = hotspotMargin + (WorldSize-2*hotspotMargin)*u
		y = hotspotMargin + (WorldSize-2*hotspotMargin)*v
		if m.hotAt(x, y) {
			return x, y
		}
	}
	return m.snapHotspot(x, y)
}

func (m *Map) hotspotAdvance(rng *SplitMix64, x0, y0 float64) (x, y float64) {
	for i := 0; i < hotspotTries; i++ {
		a := 2 * math.Pi * rng.Float64()
		x = reflectHotspot(x0 + math.Cos(a)*hotspotJump)
		y = reflectHotspot(y0 + math.Sin(a)*hotspotJump)
		if m.hotAt(x, y) {
			return x, y
		}
	}
	return m.snapHotspot(x, y)
}

func reflectHotspot(v float64) float64 {
	const lo, hi = hotspotMargin, WorldSize - hotspotMargin
	span := hi - lo
	t := math.Mod(v-lo, 2*span)
	if t < 0 {
		t += 2 * span
	}
	if t > span {
		t = 2*span - t
	}
	return lo + t
}

// hotAt reports whether the cell holding (x, y) allows a hotspot layer,
// with the cell computed in f64 like core.rs's TerrainMap::hot_at.
func (m *Map) hotAt(x, y float64) bool {
	return m.cells[cellOfF64(y)*Grid+cellOfF64(x)]&m.Hot != 0
}

func cellOfF64(v float64) int {
	i := int(math.Floor(v / CellSize))
	if i < 0 {
		return 0
	}
	if i > Grid-1 {
		return Grid - 1
	}
	return i
}

// snapHotspot is the fallback of core.rs: the point itself if its cell allows
// a hotspot layer, else the centre of the nearest such cell (ties go to the
// lower r*400+c index).
func (m *Map) snapHotspot(x, y float64) (float64, float64) {
	c0 := cellOfF64(x)
	r0 := cellOfF64(y)
	if m.cells[r0*Grid+c0]&m.Hot != 0 {
		return x, y
	}
	bestD := math.Inf(1)
	bestI := -1
	for ring := 1; ring < Grid; ring++ {
		if (float64(ring)-0.5)*CellSize > bestD {
			break
		}
		rLo := max(r0-ring, 0)
		rHi := min(r0+ring, Grid-1)
		cLo := max(c0-ring, 0)
		cHi := min(c0+ring, Grid-1)
		for r := rLo; r <= rHi; r++ {
			for c := cLo; c <= cHi; c++ {
				if abs(r-r0) != ring && abs(c-c0) != ring {
					continue
				}
				i := r*Grid + c
				if m.cells[i]&m.Hot == 0 {
					continue
				}
				cx := (float64(c) + 0.5) * CellSize
				cy := (float64(r) + 0.5) * CellSize
				d := math.Sqrt((cx-x)*(cx-x) + (cy-y)*(cy-y))
				if d < bestD || (d == bestD && i < bestI) {
					bestD = d
					bestI = i
				}
			}
		}
	}
	if bestI < 0 {
		return x, y
	}
	return (float64(bestI%Grid) + 0.5) * CellSize, (float64(bestI/Grid) + 0.5) * CellSize
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// RandomSpawn returns the centre of a uniformly random open Layer 0 cell.
func (m *Map) RandomSpawn(rng *SplitMix64) (x, y float32) {
	const n = Grid * Grid
	for i := 0; i < 1000; i++ {
		c := int(rng.Below(n))
		if m.cells[c]&1 != 0 {
			return cellCentre(c)
		}
	}
	// Pathological maps with almost no Layer 0 ground: scan from a random cell.
	start := int(rng.Below(n))
	for i := 0; i < n; i++ {
		c := (start + i) % n
		if m.cells[c]&1 != 0 {
			return cellCentre(c)
		}
	}
	return 0, 0
}

func cellCentre(i int) (float32, float32) {
	return (float32(i%Grid) + 0.5) * CellSize, (float32(i/Grid) + 0.5) * CellSize
}
