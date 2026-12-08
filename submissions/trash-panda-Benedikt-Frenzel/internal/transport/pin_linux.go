//go:build linux

package transport

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// cpuRoot is where Linux exposes per-CPU topology.
const cpuRoot = "/sys/devices/system/cpu"

var (
	pinOn        atomic.Bool // set by the production UDP adapter
	pinOnce      sync.Once
	pinTopo      topology
	pinSupported bool
)

// topology groups the online CPUs by physical core: the first (lowest) sibling
// of each core and every other sibling.
type topology struct {
	primary   []int
	secondary []int
}

func initPinning() {
	pinOnce.Do(func() { pinTopo, pinSupported = loadTopology(cpuRoot) })
}

// PinningEnabled reports whether the production adapter has enabled sibling
// pinning and this host exposes a usable SMT topology.
func PinningEnabled() bool {
	if !pinOn.Load() {
		return false
	}
	initPinning()
	return pinSupported
}

// PinFanWorker pins the calling thread to the primary sibling of core workerIdx.
func PinFanWorker(workerIdx int) {
	if !PinningEnabled() {
		return
	}
	if cpu, ok := pinTopo.fan(workerIdx); ok {
		pinThread(cpu)
	}
}

// PinRecvWorker spreads receive loops over the secondary siblings.
func PinRecvWorker(sockIdx int) {
	if !PinningEnabled() {
		return
	}
	if cpu, ok := pinTopo.recv(sockIdx); ok {
		pinThread(cpu)
	}
}

// fan is the primary sibling of core i.
func (t topology) fan(i int) (int, bool) {
	if i < 0 || i >= len(t.primary) {
		return 0, false
	}
	return t.primary[i], true
}

// recv spreads socket i over the secondary siblings.
func (t topology) recv(i int) (int, bool) {
	if i < 0 || len(t.secondary) == 0 {
		return 0, false
	}
	return t.secondary[i%len(t.secondary)], true
}

// pinThread moves the calling thread onto cpu. Any failure is a no-op: the
// server runs fine unpinned.
func pinThread(cpu int) {
	var set unix.CPUSet
	if cpu < 0 || cpu >= len(set)*64 {
		return
	}
	set.Set(cpu)
	_ = unix.SchedSetaffinity(0, &set)
}

// loadTopology reads every online CPU's thread_siblings_list and groups CPUs by
// physical core. It reports false when the host is not 2-way SMT or the
// topology cannot be read.
func loadTopology(root string) (topology, bool) {
	online, err := os.ReadFile(filepath.Join(root, "online"))
	if err != nil {
		return topology{}, false
	}
	cpus, ok := parseCPUList(string(online))
	if !ok {
		return topology{}, false
	}
	sort.Ints(cpus)
	var t topology
	seen := make(map[int]bool, len(cpus))
	for _, cpu := range cpus {
		b, err := os.ReadFile(filepath.Join(root, "cpu"+strconv.Itoa(cpu), "topology", "thread_siblings_list"))
		if err != nil {
			continue // offline or hot-unplugged
		}
		sibs, ok := parseCPUList(string(b))
		if !ok {
			continue
		}
		sort.Ints(sibs)
		if seen[sibs[0]] {
			continue
		}
		seen[sibs[0]] = true
		t.primary = append(t.primary, sibs[0])
		t.secondary = append(t.secondary, sibs[1:]...)
	}
	if len(t.secondary) == 0 {
		return topology{}, false
	}
	return t, true
}

// parseCPUList parses a Linux CPU list such as "0,4", "0-1" or "0-3,6".
func parseCPUList(s string) ([]int, bool) {
	var out []int
	for _, part := range strings.Split(strings.TrimSpace(s), ",") {
		lo, hi, isRange := strings.Cut(strings.TrimSpace(part), "-")
		a, err := strconv.Atoi(strings.TrimSpace(lo))
		if err != nil || a < 0 {
			return nil, false
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(strings.TrimSpace(hi)); err != nil || b < a {
				return nil, false
			}
		}
		for c := a; c <= b; c++ {
			out = append(out, c)
		}
	}
	return out, len(out) > 0
}
