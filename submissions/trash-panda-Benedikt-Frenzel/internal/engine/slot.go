package engine

// slotTable maps a transport session id to its player slot: open addressing
// with linear probing over preallocated arrays, so joins and leaves never
// allocate. Session ids are never 0, which marks an empty entry.
type slotTable struct {
	mask uint32
	keys []uint32
	vals []int32
}

const slotHash = 2654435761

func newSlotTable(n int) *slotTable {
	size := 1
	for size < 2*n {
		size <<= 1
	}
	return &slotTable{
		mask: uint32(size - 1),
		keys: make([]uint32, size),
		vals: make([]int32, size),
	}
}

func (t *slotTable) home(k uint32) uint32 { return (k * slotHash) & t.mask }

func (t *slotTable) get(k uint32) (int32, bool) {
	for i := t.home(k); ; i = (i + 1) & t.mask {
		switch t.keys[i] {
		case 0:
			return 0, false
		case k:
			return t.vals[i], true
		}
	}
}

func (t *slotTable) put(k uint32, v int32) {
	i := t.home(k)
	for t.keys[i] != 0 && t.keys[i] != k {
		i = (i + 1) & t.mask
	}
	t.keys[i] = k
	t.vals[i] = v
}

// del removes k with backward-shift deletion, keeping probe chains intact.
func (t *slotTable) del(k uint32) {
	i := t.home(k)
	for t.keys[i] != k {
		if t.keys[i] == 0 {
			return
		}
		i = (i + 1) & t.mask
	}
	hole := i
	for {
		i = (i + 1) & t.mask
		if t.keys[i] == 0 {
			break
		}
		home := t.home(t.keys[i])
		if i > hole && (home <= hole || home > i) || i < hole && home <= hole && home > i {
			t.keys[hole] = t.keys[i]
			t.vals[hole] = t.vals[i]
			hole = i
		}
	}
	t.keys[hole] = 0
}
