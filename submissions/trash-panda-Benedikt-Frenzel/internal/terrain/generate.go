package terrain

// Generate builds the 400x400 four-layer city map for `seed`:
//
//	Layer 0 (Street, free): roads, plazas and park entryways.
//	Layer 1 (Hedge, free): park hedges, dense inside and walkable at the rim.
//	Layer 2 (Sewer, locked): tunnels on a lattice under the streets, entered
//	                         through manholes (mask 5 = 0+2) in every district.
//	Layer 3 (Rooftop, locked): building roofs reached by launch ramps
//	                          (mask 9 = 0+3) in every district.
//
// The layout is a 4x4 grid of 100x100-cell districts. Sewer lines run along
// the half-district boundaries with a manhole every few cells so Layer 0
// stays connected, and every building keeps a ramp so its roof is reachable.
func Generate(seed uint64) *Map {
	rng := &SplitMix64{State: seed}
	cells := make([]uint8, Grid*Grid)
	for i := range cells {
		cells[i] = 1
	}

	// Parks in the north-west of every district: 30x30, hedge rim, dense core
	// crossed by paths every ten cells so every 10x10 window keeps Layer 0 ground.
	for dy := 0; dy < 4; dy++ {
		for dx := 0; dx < 4; dx++ {
			ox := dx*100 + 8 + int(rng.Below(5))
			oy := dy*100 + 8 + int(rng.Below(5))
			for r := oy; r < oy+30; r++ {
				for c := ox; c < ox+30; c++ {
					switch {
					case r == oy || r == oy+29 || c == ox || c == ox+29:
						cells[r*Grid+c] = 3
					case (r-oy)%10 == 5 || (c-ox)%10 == 5:
						cells[r*Grid+c] = 3
					default:
						cells[r*Grid+c] = 2
					}
				}
			}
		}
	}

	// Sixteen 8x8 rooftop buildings per district (~10% of the map), each with
	// one launch ramp. Two-cell streets between them keep Layer 0 open.
	for dy := 0; dy < 4; dy++ {
		for dx := 0; dx < 4; dx++ {
			for _, baseY := range [4]int{8, 20, 56, 68} {
				for _, baseX := range [4]int{55, 65, 75, 85} {
					ox := dx*100 + baseX
					oy := dy*100 + baseY
					for r := oy; r < oy+8; r++ {
						for c := ox; c < ox+8; c++ {
							cells[r*Grid+c] = 8
						}
					}
					cells[oy*Grid+ox] = 9
				}
			}
		}
	}

	// Sewer lattice along the half-district boundaries. Manholes keep Layer 0
	// passable across each line and connect the tunnels to the streets.
	for _, at := range []int{50, 150, 250, 350} {
		for _, vertical := range []bool{true, false} {
			phase := int(rng.Below(8))
			for i := 0; i < Grid; i++ {
				c, r := i, at
				if vertical {
					c, r = at, i
				}
				if (i+phase)%8 == 0 {
					cells[r*Grid+c] = 5
				} else {
					cells[r*Grid+c] = 4
				}
			}
		}
	}
	// A manhole at a crossing would be walled in by four sewer cells on
	// Layer 0, so crossings stay plain tunnel.
	for _, c := range []int{50, 150, 250, 350} {
		for _, r := range []int{50, 150, 250, 350} {
			cells[r*Grid+c] = 4
		}
	}

	m := newMap(cells, 3, 1)

	// Candidate cells per landmark kind, picked without replacement.
	var park, alley, sewer, roof []int
	for i, c := range cells {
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
	pick := func(cands []int, k int) []int {
		for i := 0; i < k; i++ {
			j := i + int(rng.Below(uint32(len(cands)-i)))
			cands[i], cands[j] = cands[j], cands[i]
		}
		return cands[:k]
	}
	for _, i := range pick(park, 10) {
		m.Dumpsters = append(m.Dumpsters, landmark(i, 1))
	}
	for _, i := range pick(alley, 10) {
		m.Dumpsters = append(m.Dumpsters, landmark(i, 0))
	}
	for _, i := range pick(sewer, 10) {
		m.Dumpsters = append(m.Dumpsters, landmark(i, 2))
	}
	for _, i := range pick(roof, 10) {
		m.Dumpsters = append(m.Dumpsters, landmark(i, 3))
	}

	// Ten Trash King Hideouts, one in each of ten distinct districts.
	districts := make([]int, 16)
	for i := range districts {
		districts[i] = i
	}
	used := make(map[int]bool, len(m.Dumpsters))
	for _, d := range m.Dumpsters {
		used[cellOf(d.X, d.Y)] = true
	}
	for _, d := range pick(districts, 10) {
		dx, dy := d%4, d/4
		cell := -1
		for tries := 0; tries < 1000; tries++ {
			c := dx*100 + int(rng.Below(100))
			r := dy*100 + int(rng.Below(100))
			i := r*Grid + c
			if cells[i]&1 != 0 && !used[i] {
				cell = i
				break
			}
		}
		for i := dx * 100; i < (dx+1)*100 && cell < 0; i++ {
			for r := dy * 100; r < (dy+1)*100 && cell < 0; r++ {
				if idx := r*Grid + i; cells[idx]&1 != 0 && !used[idx] {
					cell = idx
				}
			}
		}
		m.Hideouts = append(m.Hideouts, landmark(cell, 0))
		used[cell] = true
	}
	return m
}

func landmark(cell int, layer uint8) Landmark {
	x, y := cellCentre(cell)
	return Landmark{X: x, Y: y, Layer: layer}
}
