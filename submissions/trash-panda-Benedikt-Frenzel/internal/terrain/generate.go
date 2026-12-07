package terrain

// Generate builds the 400x400 four-layer city map for `seed`:
//
//	Layer 0 (Street, free): roads, plazas and park grounds.
//	Layer 1 (Hedge, free): park hedges, walkable above the park's street ground.
//	Layer 2 (Sewer, locked): tunnels on a lattice under the streets, entered
//	                         through manholes (mask 5 = 0+2) in every district.
//	Layer 3 (Rooftop, locked): building roofs reached by launch ramps
//	                          (mask 9 = 0+3) in every district.
//
// The layout is a 4x4 grid of 100x100-cell districts. Sewer lines run along
// the half-district boundaries and branch under buildings without blocking
// street traffic. Every building keeps a ramp so its roof is reachable.
func Generate(seed uint64) *Map {
	rng := &SplitMix64{State: seed}
	cells := make([]uint8, Grid*Grid)
	for i := range cells {
		cells[i] = 1
	}

	// Parks in the north-west of every district: 30x30 of street-level hedge
	// (mask 3), so the hotspot crowd can spread through the park on Layer 0
	// while Layer 1 stays walkable above it. One 3x3 dense clump per park
	// keeps Layer 1-only cover beside the open ground.
	for dy := 0; dy < 4; dy++ {
		for dx := 0; dx < 4; dx++ {
			ox := dx*100 + 8 + int(rng.Below(5))
			oy := dy*100 + 8 + int(rng.Below(5))
			for r := oy; r < oy+30; r++ {
				for c := ox; c < ox+30; c++ {
					cells[r*Grid+c] = 3
				}
			}
			for r := oy + 13; r <= oy+15; r++ {
				for c := ox + 13; c <= ox+15; c++ {
					cells[r*Grid+c] = 2
				}
			}
		}
	}

	// Sixteen 4x4 rooftop buildings per district (~2.5% of the map), each with
	// one launch ramp. Wide streets between them keep the hotspot crowd open.
	for dy := 0; dy < 4; dy++ {
		for dx := 0; dx < 4; dx++ {
			for _, baseY := range [4]int{8, 20, 56, 68} {
				for _, baseX := range [4]int{55, 65, 75, 85} {
					ox := dx*100 + baseX
					oy := dy*100 + baseY
					for r := oy; r < oy+4; r++ {
						for c := ox; c < ox+4; c++ {
							cells[r*Grid+c] = 8
						}
					}
					cells[oy*Grid+ox] = 9
				}
			}
		}
	}

	// The lattice stays open on both layers, with shortcuts under the
	// first row of rooftops in each district.
	for _, at := range [...]int{50, 150, 250, 350} {
		for i := 0; i < Grid; i++ {
			cells[i*Grid+at] |= 4
			cells[at*Grid+i] |= 4
		}
	}
	for dy := 0; dy < 4; dy++ {
		for dx := 0; dx < 4; dx++ {
			r := dy*100 + 11
			for c := dx*100 + 51; c <= dx*100+93; c++ {
				cells[r*Grid+c] |= 4
			}
		}
	}

	m := newMap(cells, 3, 1)
	m.PlaceLandmarks()
	return m
}

// PlaceLandmarks fills Hideouts and Dumpsters on a map that carries none.
// terrain.txt has no room for landmarks, so a loaded map derives them from
// the cells alone; Generate uses the same derivation, so server, client and
// tests agree without carrying the generator's RNG state.
func (m *Map) PlaceLandmarks() {
	if len(m.Hideouts) > 0 || len(m.Dumpsters) > 0 {
		return
	}
	var park, alley, sewer, roof []int
	for i, c := range m.cells {
		switch {
		case c&2 != 0:
			park = append(park, i)
		case c == 1:
			alley = append(alley, i)
		case c&4 != 0:
			sewer = append(sewer, i)
		case c == 8:
			roof = append(roof, i)
		}
	}
	// Strided picks spread each kind over the map instead of clustering.
	add := func(cands []int, k int, layer uint8) {
		n := min(k, len(cands))
		for i := 0; i < n; i++ {
			m.Dumpsters = append(m.Dumpsters, landmark(cands[i*len(cands)/n], layer))
		}
	}
	add(park, 10, 1)
	add(alley, 10, 0)
	add(sewer, 10, 2)
	add(roof, 10, 3)

	// Ten hideouts spread over the districts, on open Layer 0 ground that no
	// Dumpster already occupies.
	used := make(map[int]bool, len(m.Dumpsters))
	for _, d := range m.Dumpsters {
		used[cellOf(d.X, d.Y)] = true
	}
	for i := 0; i < 10; i++ {
		d := i * 16 / 10
		ox, oy := d%4*100, d/4*100
		cell := -1
		// Start at the district's interior and wrap around it, so hideouts do
		// not hug the map edge.
		for k := 0; k < 100*100 && cell < 0; k++ {
			c := ox + (45+k)%100
			r := oy + (45+k/100)%100
			if idx := r*Grid + c; m.cells[idx]&1 != 0 && !used[idx] {
				cell = idx
				used[idx] = true
			}
		}
		if cell >= 0 {
			m.Hideouts = append(m.Hideouts, landmark(cell, 0))
		}
	}
}

func landmark(cell int, layer uint8) Landmark {
	x, y := cellCentre(cell)
	return Landmark{X: x, Y: y, Layer: layer}
}
