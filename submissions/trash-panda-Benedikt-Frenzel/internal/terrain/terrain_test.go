package terrain

import (
	"math"
	"path/filepath"
	"strings"
	"testing"
)

// Reference vectors below were printed from crates/common (Rust) directly:
// SplitMix64, HotspotPath on the open map / the committed city map / a map
// that forces one redraw / a map with almost no hotspot cells (the snap
// fallback), and step_terrain.

func openTestMap() *Map {
	cells := make([]uint8, Grid*Grid)
	for i := range cells {
		cells[i] = 1
	}
	return newMap(cells, 0xF, 0xF)
}

func TestSplitMix64Parity(t *testing.T) {
	cases := []struct {
		seed uint64
		want [5]uint64
	}{
		{0, [5]uint64{0xe220a8397b1dcdaf, 0x6e789e6aa1b965f4, 0x06c45d188009454f, 0xf88bb8a8724c81ec, 0x1b39896a51a8749b}},
		{1, [5]uint64{0x910a2dec89025cc1, 0xbeeb8da1658eec67, 0xf893a2eefb32555e, 0x71c18690ee42c90b, 0x71bb54d8d101b5b9}},
		{42, [5]uint64{0xbdd732262feb6e95, 0x28efe333b266f103, 0x47526757130f9f52, 0x581ce1ff0e4ae394, 0x09bc585a244823f2}},
		{12345, [5]uint64{0x22118258a9d111a0, 0x346edce5f713f8ed, 0x1e9a57bc80e6721d, 0x2d160e7e5c3f42ca, 0x81c2e6dc980d78eb}},
		{0xDEADBEEFCAFEBABE, [5]uint64{0x0d7d93560d1929d2, 0x491dfb740e50d43f, 0x42722bf4473e5e7d, 0xd6ca8a0790fffc45, 0xb2d3ab004cdb504b}},
	}
	for _, tc := range cases {
		r := &SplitMix64{State: tc.seed}
		for i, want := range tc.want {
			if got := r.Next(); got != want {
				t.Errorf("seed %d draw %d: got %016x, want %016x", tc.seed, i, got, want)
			}
		}
	}
}

func TestSplitMix64Float64Parity(t *testing.T) {
	cases := []struct {
		seed uint64
		want [3]uint64 // f64 bits
	}{
		{0, [3]uint64{0x3fec4415072f63b9, 0x3fdb9e279aa86e58, 0x3f9b117462002500}},
		{42, [3]uint64{0x3fe7bae644c5fd6d, 0x3fc477f199d93378, 0x3fd1d499d5c4c3e6}},
	}
	for _, tc := range cases {
		r := &SplitMix64{State: tc.seed}
		for i, want := range tc.want {
			if got := math.Float64bits(r.Float64()); got != want {
				t.Errorf("seed %d f64 draw %d: got %016x, want %016x", tc.seed, i, got, want)
			}
		}
	}
}

func TestHotspotAtParity(t *testing.T) {
	city, err := Load(filepath.Join("..", "..", "terrain.txt"))
	if err != nil {
		t.Fatal(err)
	}
	snapCells := make([]uint8, Grid*Grid)
	for i := range snapCells {
		snapCells[i] = 4
	}
	for _, p := range [][2]int{{199, 199}, {203, 205}, {100, 30}} {
		snapCells[p[1]*Grid+p[0]] = 1
	}
	snap := newMap(snapCells, 3, 1)

	// The redraw loop: only Layer 0 is hot (the city's hotspot mask), so
	// the rooftop '8' cell seed 42's period-1 first draw lands on misses.
	redraw := openTestMap()
	redraw.Hot = 1
	redraw.Set(265, 195, 8)

	type hotCase struct {
		m     *Map
		seed  uint64
		k     uint32
		wantX uint64 // f64 bits from the Rust reference
		wantY uint64
	}
	cases := []hotCase{
		{openTestMap(), 0, 0, 0x40c080e60d126828, 0x40b11fc08154c59d},
		{openTestMap(), 0, 1, 0x40bda77c55090674, 0x40b30fbaac0bb7b9},
		{openTestMap(), 0, 2, 0x40c0854a941a5798, 0x40b0edec996994dc},
		{openTestMap(), 0, 3, 0x40bffa9869197eae, 0x40b830a314ac4d0e},
		{openTestMap(), 42, 0, 0x40bc06157b0e84ac, 0x409e4cc62e45dfcc},
		{openTestMap(), 42, 1, 0x40b9eddcc41f037d, 0x40b31ae1dd48f2c0},
		{openTestMap(), 42, 2, 0x40b3644033d6b1b6, 0x40bcd4aa90828ca1},
		{openTestMap(), 42, 3, 0x40bec702ee526c34, 0x40bf9ab73d30f598},
		{openTestMap(), 12345, 0, 0x409a86de39f44877, 0x40a24eb30be96cac},
		{openTestMap(), 12345, 1, 0x40ae65083e12d3dc, 0x40b126b28237b73b},
		{openTestMap(), 12345, 2, 0x40b471ae35590d62, 0x40bba1376e137e1a},
		{openTestMap(), 12345, 3, 0x40a178f76f59f177, 0x40bb1f916252aec2},

		{city, 0, 0, 0x40c080e60d126828, 0x40b11fc08154c59d},
		{city, 0, 1, 0x40bda77c55090674, 0x40b30fbaac0bb7b9},
		{city, 0, 2, 0x40c0854a941a5798, 0x40b0edec996994dc},
		{city, 42, 0, 0x40bc06157b0e84ac, 0x409e4cc62e45dfcc},
		{city, 42, 1, 0x40b9eddcc41f037d, 0x40b31ae1dd48f2c0},
		{city, 42, 2, 0x40b3644033d6b1b6, 0x40bcd4aa90828ca1},
		{city, 12345, 0, 0x409a86de39f44877, 0x40a24eb30be96cac},
		{city, 12345, 1, 0x40ae65083e12d3dc, 0x40b126b28237b73b},
		{city, 12345, 2, 0x40b471ae35590d62, 0x40bba1376e137e1a},

		// snap_hotspot fallback: 1000 draws all miss, the nearest hot cell wins.
		{snap, 0, 0, 0x40b37b8000000000, 0x40b37b8000000000},
		{snap, 0, 1, 0x40b3df8000000000, 0x40b4118000000000},
		{snap, 0, 2, 0x40b3df8000000000, 0x40b4118000000000},
		{snap, 42, 0, 0x40b3df8000000000, 0x40b4118000000000},
		{snap, 42, 1, 0x40b3df8000000000, 0x40b4118000000000},
		{snap, 42, 2, 0x40b3df8000000000, 0x40b4118000000000},

		// redraw: seed 42 period 1's first draw lands on the rooftop cell
		// above, the second draw stands.
		{redraw, 42, 1, 0x40b57c78eac632e5, 0x40b14cfa3ecb11d4},
	}
	for i, tc := range cases {
		gotX, gotY := tc.m.HotspotAt(tc.seed, tc.k)
		wantX := float32(math.Float64frombits(tc.wantX))
		wantY := float32(math.Float64frombits(tc.wantY))
		if tc.k > 0 && math.Abs(float64(gotX-wantX)) > 0.01 {
			t.Errorf("case %d (seed %d period %d) x: got %v, want %v", i, tc.seed, tc.k, gotX, wantX)
		}
		if tc.k > 0 && math.Abs(float64(gotY-wantY)) > 0.01 {
			t.Errorf("case %d (seed %d period %d) y: got %v, want %v", i, tc.seed, tc.k, gotY, wantY)
		}
		if tc.k == 0 && (gotX != wantX || gotY != wantY) {
			t.Errorf("case %d (seed %d period 0): got (%v, %v), want (%v, %v)", i, tc.seed, gotX, gotY, wantX, wantY)
		}
	}
}

// TestHotspotPathIncremental checks the running path the engine uses gives
// exactly the replay's positions for every period.
func TestHotspotPathIncremental(t *testing.T) {
	m, err := Load(filepath.Join("..", "..", "terrain.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, seed := range []uint64{0, 42, 12345} {
		p := m.NewHotspotPath(seed)
		for k := uint32(0); k < 8; k++ {
			gotX, gotY := p.At()
			wantX, wantY := m.HotspotAt(seed, k)
			if gotX != wantX || gotY != wantY {
				t.Fatalf("seed %d period %d: incremental (%v, %v) != replay (%v, %v)", seed, k, gotX, gotY, wantX, wantY)
			}
			p.Advance()
		}
	}
}

func TestStepParity(t *testing.T) {
	type stepCase struct {
		cells    map[int]uint8
		base     uint8
		x, y, dx float32
		dy       float32
		layer    uint8
		wantX    uint32
		wantY    uint32
	}
	diag := 1 / float32(math.Sqrt2)
	cases := []stepCase{
		{map[int]uint8{4*Grid + 4: 2}, 1, 97, 110, 1, 0, 0, 0x42c20000, 0x42dc0000},
		{map[int]uint8{4*Grid + 4: 2}, 1, 110, 110, 1, 0, 1, 0x42e60000, 0x42dc0000},
		{map[int]uint8{4*Grid + 4: 2}, 1, 122, 110, 1, 0, 1, 0x42f40000, 0x42dc0000},
		{map[int]uint8{4*Grid + 4: 2}, 1, 110, 110, 0.6, 0.8, 1, 0x42e20000, 0x42e40000},
		{map[int]uint8{4*Grid + 4: 2}, 1, 98, 98, diag, diag, 0, 0x42cb1232, 0x42c40000},
		{map[int]uint8{4*Grid + 4: 2, 3*Grid + 4: 2}, 1, 98, 98, diag, diag, 0, 0x42c40000, 0x42cb1232},
		{map[int]uint8{4*Grid + 4: 2, 3*Grid + 4: 2, 4*Grid + 3: 2}, 1, 98, 98, diag, diag, 0, 0x42c40000, 0x42c40000},
		{map[int]uint8{4*Grid + 4: 3}, 1, 97, 110, 1, 0, 0, 0x42cc0000, 0x42dc0000},
		{map[int]uint8{0*Grid + 399: 0}, 1, 9973, 10, 1, 0, 0, 0x461bd400, 0x41200000},
		{map[int]uint8{0*Grid + 399: 0}, 1, 9960, 10, 1, 0, 0, 0x461bb400, 0x41200000},
		{map[int]uint8{}, 1, 9998, 0, 1, 0, 0, 0x461c4000, 0x00000000},
		{map[int]uint8{}, 1, 100, 100, 1, 0, 1, 0x42c80000, 0x42c80000},
	}
	for i, tc := range cases {
		cells := make([]uint8, Grid*Grid)
		for j := range cells {
			cells[j] = tc.base
		}
		for cell, mask := range tc.cells {
			cells[cell] = mask
		}
		m := newMap(cells, 0xF, 0xF)
		nx, ny := m.Step(tc.x, tc.y, tc.dx, tc.dy, tc.layer)
		if got := math.Float32bits(nx); got != tc.wantX {
			t.Errorf("case %d x: got %08x (%v), want %08x", i, got, nx, tc.wantX)
		}
		if got := math.Float32bits(ny); got != tc.wantY {
			t.Errorf("case %d y: got %08x (%v), want %08x", i, got, ny, tc.wantY)
		}
	}
}

func TestGenerateValidates(t *testing.T) {
	for _, seed := range []uint64{0, 1, 42, 12345, 0xDEADBEEFCAFEBABE} {
		m := Generate(seed)
		if err := m.Validate(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		blocked := 0
		for i := 0; i < Grid; i++ {
			for r := 0; r < Grid; r++ {
				if m.Mask(i, r) == 0 {
					blocked++
				}
			}
		}
		if share := float64(blocked) / float64(Grid*Grid); share > 0.12 {
			t.Errorf("seed %d: %.2f%% blocked, want <= 12%%", seed, 100*share)
		}
		roof := 0
		for c := 0; c < Grid; c++ {
			for r := 0; r < Grid; r++ {
				if m.Mask(c, r)&8 != 0 {
					roof++
				}
			}
		}
		if share := float64(roof) / float64(Grid*Grid); share < 0.02 || share > 0.03 {
			t.Errorf("seed %d: %.2f%% rooftop, want 2-3%%", seed, 100*share)
		}
	}
}

func TestSewerStreetOpenings(t *testing.T) {
	m := Generate(1)
	for _, line := range []int{50, 150, 250, 350} {
		for i := 0; i < Grid; i++ {
			if m.Mask(line, i) != 5 || m.Mask(i, line) != 5 {
				t.Fatalf("sewer line %d blocks the street at offset %d", line, i)
			}
		}
	}
	for y := 11; y < Grid; y += 100 {
		for x := 50; x < Grid; x += 100 {
			if m.Mask(x, y) != 5 || m.Mask(x+5, y) != 12 || m.Mask(x+43, y) != 5 {
				t.Fatalf("sewer shortcut at (%d,%d) needs an underground section between manholes", x, y)
			}
		}
	}
}

func TestGenerateWindowsHaveLayer0(t *testing.T) {
	for _, seed := range []uint64{0, 1, 42} {
		m := Generate(seed)
		for wy := 0; wy*windowSize < Grid; wy++ {
			for wx := 0; wx*windowSize < Grid; wx++ {
				open := false
				for r := wy * windowSize; r < min((wy+1)*windowSize, Grid) && !open; r++ {
					for c := wx * windowSize; c < min((wx+1)*windowSize, Grid); c++ {
						if m.Mask(c, r)&1 != 0 {
							open = true
							break
						}
					}
				}
				if !open {
					t.Errorf("seed %d: 10x10 window at (%d, %d) has no Layer 0 ground", seed, wx*windowSize, wy*windowSize)
				}
			}
		}
	}
}

// TestHotspotCellsStayOpen guards the M4 hotspot fix: a 60 s jump must land
// where a crowd can spread, not in a pocket walled in by hedge and buildings.
func TestHotspotCellsStayOpen(t *testing.T) {
	m, err := Load(filepath.Join("..", "..", "terrain.txt"))
	if err != nil {
		t.Fatal(err)
	}
	const radius = 300.0
	const reach = int(radius / CellSize)
	standable := func(c, r int) float64 {
		cx := (float64(c) + 0.5) * CellSize
		cy := (float64(r) + 0.5) * CellSize
		total, open := 0, 0
		for rr := max(r-reach, 0); rr <= min(r+reach, Grid-1); rr++ {
			for cc := max(c-reach, 0); cc <= min(c+reach, Grid-1); cc++ {
				dx := (float64(cc)+0.5)*CellSize - cx
				dy := (float64(rr)+0.5)*CellSize - cy
				if dx*dx+dy*dy > radius*radius {
					continue
				}
				total++
				if m.Mask(cc, rr)&1 != 0 {
					open++
				}
			}
		}
		return float64(open) / float64(total)
	}

	tight, hot := 0, 0
	for r := 0; r < Grid; r++ {
		for c := 0; c < Grid; c++ {
			if m.Mask(c, r)&m.Hot == 0 {
				continue
			}
			hot++
			if standable(c, r) < 0.85 {
				tight++
			}
		}
	}
	if tight != 0 {
		t.Errorf("%d of %d hotspot cells have <85%% standable Layer 0 within %.0f units, want 0", tight, hot, radius)
	}
}

func TestGenerateDeterministic(t *testing.T) {
	a, b := Generate(42), Generate(42)
	if a.Format() != b.Format() {
		t.Fatal("same seed produced different maps")
	}
	if len(a.Hideouts) != len(b.Hideouts) || len(a.Dumpsters) != len(b.Dumpsters) {
		t.Fatal("same seed produced different landmarks")
	}
	for i := range a.Hideouts {
		if a.Hideouts[i] != b.Hideouts[i] {
			t.Fatalf("hideout %d differs", i)
		}
	}
	for i := range a.Dumpsters {
		if a.Dumpsters[i] != b.Dumpsters[i] {
			t.Fatalf("dumpster %d differs", i)
		}
	}
	if Generate(42).Format() == Generate(43).Format() {
		t.Fatal("different seeds produced the same map")
	}
}

func TestGenerateLandmarks(t *testing.T) {
	m := Generate(1)
	if len(m.Hideouts) != 10 {
		t.Fatalf("got %d hideouts, want 10", len(m.Hideouts))
	}
	districts := map[int]bool{}
	for _, h := range m.Hideouts {
		if h.Layer != 0 || !m.Allows(h.X, h.Y, 0) {
			t.Errorf("hideout %+v is not on a Layer 0 cell", h)
		}
		cell := cellOf(h.X, h.Y)
		districts[(cell/Grid/100)*4+(cell%Grid)/100] = true
	}
	if len(districts) != 10 {
		t.Errorf("hideouts span %d districts, want 10", len(districts))
	}
	if len(m.Dumpsters) != 40 {
		t.Fatalf("got %d dumpsters, want 40", len(m.Dumpsters))
	}
	perLayer := [4]int{}
	for _, d := range m.Dumpsters {
		if d.Layer >= 4 || !m.Allows(d.X, d.Y, d.Layer) {
			t.Errorf("dumpster %+v is not on a cell allowing its layer", d)
			continue
		}
		perLayer[d.Layer]++
	}
	if perLayer != [4]int{10, 10, 10, 10} {
		t.Errorf("dumpsters per layer = %v, want 10 each", perLayer)
	}

	// Every district has a manhole (0+2) and a launch ramp (0+3).
	for dy := 0; dy < 4; dy++ {
		for dx := 0; dx < 4; dx++ {
			manhole, ramp := false, false
			for r := dy * 100; r < (dy+1)*100; r++ {
				for c := dx * 100; c < (dx+1)*100; c++ {
					mask := m.Mask(c, r)
					manhole = manhole || mask == 5
					ramp = ramp || mask == 9
				}
			}
			if !manhole || !ramp {
				t.Errorf("district (%d, %d): manhole %v, ramp %v", dx, dy, manhole, ramp)
			}
		}
	}
}

func TestCommittedTerrain(t *testing.T) {
	m, err := Load(filepath.Join("..", "..", "terrain.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Format() != Generate(1).Format() {
		t.Fatal("committed terrain differs from generator seed 1")
	}
	if m.Free != 3 || m.Hot != 1 {
		t.Errorf("headers: free %X hotspot %X, want free 3 hotspot 1", m.Free, m.Hot)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("committed terrain.txt is invalid: %v", err)
	}
	if !m.IsFree(0) || !m.IsFree(1) || m.IsFree(2) || m.IsFree(3) {
		t.Errorf("free layers = %X, want 0 and 1 free only", m.Free)
	}
}

func TestLoadDerivesLandmarks(t *testing.T) {
	m, err := Load(filepath.Join("..", "..", "terrain.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Hideouts) != 10 {
		t.Fatalf("got %d hideouts, want 10", len(m.Hideouts))
	}
	if len(m.Dumpsters) != 40 {
		t.Fatalf("got %d dumpsters, want 40", len(m.Dumpsters))
	}
	perLayer := [4]int{}
	for _, d := range m.Dumpsters {
		if d.Layer >= 4 || !m.Allows(d.X, d.Y, d.Layer) {
			t.Errorf("dumpster %+v is not on a cell allowing its layer", d)
			continue
		}
		perLayer[d.Layer]++
	}
	if perLayer != [4]int{10, 10, 10, 10} {
		t.Errorf("dumpsters per layer = %v, want 10 each", perLayer)
	}
	again, err := Load(filepath.Join("..", "..", "terrain.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range m.Hideouts {
		if m.Hideouts[i] != again.Hideouts[i] || m.Dumpsters[i] != again.Dumpsters[i] {
			t.Fatalf("landmark %d differs between two loads", i)
		}
	}
}

func TestLoadFormatRoundTrip(t *testing.T) {
	m := Generate(7)
	back, err := parse(m.Format())
	if err != nil {
		t.Fatal(err)
	}
	if back.Format() != m.Format() {
		t.Fatal("Format -> parse -> Format changed the map")
	}
	if back.Free != m.Free || back.Hot != m.Hot {
		t.Fatal("headers changed in round trip")
	}
	// CRLF and a missing trailing newline are accepted.
	crlf := strings.ReplaceAll(m.Format(), "\n", "\r\n")
	if _, err := parse(strings.TrimSuffix(crlf, "\r\n")); err != nil {
		t.Fatalf("CRLF map rejected: %v", err)
	}
	// A `free`-only header defaults the hotspot to the free layers.
	freeOnly := "free 3\n" + strings.Repeat(strings.Repeat("1", Grid)+"\n", Grid)
	fm, err := parse(freeOnly)
	if err != nil {
		t.Fatal(err)
	}
	if fm.Free != 3 || fm.Hot != 3 {
		t.Fatalf("free-only header: free %X hotspot %X, want 3 and 3", fm.Free, fm.Hot)
	}
	back2, err := parse(fm.Format())
	if err != nil {
		t.Fatal(err)
	}
	if back2.Free != 3 || back2.Hot != 3 {
		t.Fatalf("free-only round trip: free %X hotspot %X, want 3 and 3", back2.Free, back2.Hot)
	}
}

func TestLoadRejectsBadFiles(t *testing.T) {
	good := strings.Repeat(strings.Repeat("1", Grid)+"\n", Grid)
	if _, err := parse(good); err != nil {
		t.Fatalf("plain map rejected: %v", err)
	}
	if _, err := parse(strings.Replace(good, "\n", "\r\n", -1)); err != nil {
		t.Fatalf("CRLF map rejected: %v", err)
	}
	bad := map[string]string{
		"short line":    good[:len(good)-2],
		"bad digit":     strings.Replace(good, "1", "g", 1),
		"long line":     strings.Replace(good, "1\n", "11\n", 1),
		"missing rows":  strings.Repeat(strings.Repeat("1", Grid)+"\n", Grid-1),
		"bad header":    "free 0\n" + good,
		"bad header 2":  "free 10\n" + good,
		"header no key": "hot 1\n" + good,
	}
	for name, text := range bad {
		if _, err := parse(text); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestValidateRejects(t *testing.T) {
	t.Run("blocked over 20%", func(t *testing.T) {
		m := Generate(1)
		for r := 0; r < 200; r++ {
			for c := 0; c < 200; c++ {
				m.Set(c, r, 0)
			}
		}
		err := m.Validate()
		if err == nil || !strings.Contains(err.Error(), "blocked") {
			t.Fatalf("got %v, want a blocked-cells error", err)
		}
	})
	t.Run("disconnected component", func(t *testing.T) {
		m := Generate(1)
		m.Set(5, 5, 2) // a Layer 1 island with no Layer 1 neighbour
		err := m.Validate()
		if err == nil || !strings.Contains(err.Error(), "not connected") {
			t.Fatalf("got %v, want a connectivity error", err)
		}
	})
	t.Run("empty 10x10 window", func(t *testing.T) {
		m := Generate(1)
		for r := 0; r < 10; r++ {
			for c := 0; c < 10; c++ {
				m.Set(c, r, 0)
			}
		}
		err := m.Validate()
		if err == nil || !strings.Contains(err.Error(), "windows") {
			t.Fatalf("got %v, want a window error", err)
		}
	})
	t.Run("free layers disconnected", func(t *testing.T) {
		m := Generate(1)
		m.Set(47, 5, 2) // Layer 1 island reachable only through the sewer
		m.Set(48, 5, 6)
		m.Set(49, 5, 4)
		err := m.Validate()
		if err == nil || !strings.Contains(err.Error(), "free layers not connected") {
			t.Fatalf("got %v, want a free-layer connectivity error", err)
		}
	})
	t.Run("hotspot layer locked", func(t *testing.T) {
		m := Generate(1)
		m.Hot = 8
		err := m.Validate()
		if err == nil || !strings.Contains(err.Error(), "locked layers") {
			t.Fatalf("got %v, want a locked hotspot error", err)
		}
	})
	t.Run("no layer 0 cell", func(t *testing.T) {
		cells := make([]uint8, Grid*Grid)
		for i := range cells {
			cells[i] = 2 // every cell is Layer 1 only
		}
		m := newMap(cells, 3, 2)
		err := m.Validate()
		if err == nil || !strings.Contains(err.Error(), "layer 0") {
			t.Fatalf("got %v, want a layer-0 error", err)
		}
	})
}

func TestRandomSpawn(t *testing.T) {
	m := Generate(1)
	rng := &SplitMix64{State: 123}
	const samples = 20000
	bins := make([]int, 16)
	for i := 0; i < samples; i++ {
		x, y := m.RandomSpawn(rng)
		if !m.Allows(x, y, 0) {
			t.Fatalf("spawn (%v, %v) is not on a Layer 0 cell", x, y)
		}
		bin := int(y/100/25)*4 + int(x/100/25)
		bins[bin]++
	}
	want := samples / 16
	for i, n := range bins {
		if n < want*7/10 || n > want*13/10 {
			t.Errorf("district %d got %d spawns, want about %d (bins %v)", i, n, want, bins)
		}
	}
}

func TestHotMethodsDoNotAllocate(t *testing.T) {
	m := Generate(1)
	rng := &SplitMix64{State: 9}
	x, y := m.RandomSpawn(rng)
	checks := []struct {
		name string
		f    func()
	}{
		{"Step", func() { m.Step(x, y, 0.6, 0.8, 0) }},
		{"Allows", func() { m.Allows(x, y, 0) }},
		{"IsFree", func() { m.IsFree(1) }},
		{"HotspotAt", func() { m.HotspotAt(42, 2) }},
		{"RandomSpawn", func() { m.RandomSpawn(rng) }},
	}
	for _, c := range checks {
		if n := testing.AllocsPerRun(1000, c.f); n != 0 {
			t.Errorf("%s allocates %v per call", c.name, n)
		}
	}
}

func BenchmarkStep(b *testing.B) {
	m := Generate(1)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		m.Step(5000, 5000, 0.6, 0.8, 0)
	}
}

func BenchmarkAllows(b *testing.B) {
	m := Generate(1)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		m.Allows(5000, 5000, 0)
	}
}

func BenchmarkHotspotAt(b *testing.B) {
	m := Generate(1)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		m.HotspotAt(42, 2)
	}
}

func BenchmarkRandomSpawn(b *testing.B) {
	m := Generate(1)
	rng := &SplitMix64{State: 1}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		m.RandomSpawn(rng)
	}
}
