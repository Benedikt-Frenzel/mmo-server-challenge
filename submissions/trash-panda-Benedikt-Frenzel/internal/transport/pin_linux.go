//go:build linux

package transport

import (
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// cpuRoot is where Linux exposes per-CPU topology.
const cpuRoot = "/sys/devices/system/cpu"

// topology groups the online, allowed CPUs by physical core: the first
// (lowest) sibling of each core and every other sibling.
type topology struct {
	primary   []int
	secondary []int
}

// adapterTopology loads the topology this adapter may pin on: online CPUs
// intersected with the process's current affinity mask. An empty topology
// disables pinning.
func adapterTopology() topology {
	var allowed unix.CPUSet
	if err := unix.SchedGetaffinity(0, &allowed); err != nil {
		return topology{}
	}
	t, ok := loadTopology(cpuRoot, &allowed)
	if !ok {
		return topology{}
	}
	return t
}

// PinFanWorker pins the calling goroutine to workerIdx's primary sibling. The
// returned function restores the original affinity and must be deferred.
func (a *LinuxUDPAdapter) PinFanWorker(workerIdx int) func() {
	if cpu, ok := a.pin.fan(workerIdx); ok {
		return pinThread(cpu)
	}
	return func() {}
}

// pinRecvWorker spreads receive loop sockIdx over the secondary siblings.
func (a *LinuxUDPAdapter) pinRecvWorker(sockIdx int) func() {
	if cpu, ok := a.pin.recv(sockIdx); ok {
		return pinThread(cpu)
	}
	return func() {}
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

// pinThread narrows the calling goroutine's OS thread to cpu and returns a
// cleanup that restores the original mask. Any impossible pin is a no-op: the
// server runs fine unpinned.
func pinThread(cpu int) func() {
	runtime.LockOSThread()
	var orig unix.CPUSet
	if err := unix.SchedGetaffinity(0, &orig); err != nil {
		runtime.UnlockOSThread()
		return func() {}
	}
	if cpu < 0 || cpu >= maxCPUs() || !orig.IsSet(cpu) {
		runtime.UnlockOSThread()
		return func() {}
	}
	var target unix.CPUSet
	target.Set(cpu)
	if err := unix.SchedSetaffinity(0, &target); err != nil {
		runtime.UnlockOSThread()
		return func() {}
	}
	return func() {
		if err := unix.SchedSetaffinity(0, &orig); err != nil {
			// Leaving the goroutine locked makes the runtime retire this
			// poisoned thread when the goroutine exits.
			return
		}
		runtime.UnlockOSThread()
	}
}

// maxCPUs is the largest CPU ID a unix.CPUSet can hold on this architecture.
func maxCPUs() int {
	var set unix.CPUSet
	return len(set) * bits.UintSize
}

// loadTopology reads every online CPU's thread_siblings_list and groups the
// allowed CPUs by physical core. It reports false when no allowed SMT pair
// remains or the topology cannot be read.
func loadTopology(root string, allowed *unix.CPUSet) (topology, bool) {
	onlineRaw, err := os.ReadFile(filepath.Join(root, "online"))
	if err != nil {
		return topology{}, false
	}
	cpus, ok := parseCPUList(string(onlineRaw), maxCPUs())
	if !ok {
		return topology{}, false
	}
	online := make(map[int]bool, len(cpus))
	var usable []int
	for _, cpu := range cpus {
		online[cpu] = true
		if allowed == nil || allowed.IsSet(cpu) {
			usable = append(usable, cpu)
		}
	}
	sort.Ints(usable)

	var t topology
	assigned := make(map[int]bool, len(usable))
	for _, cpu := range usable {
		b, err := os.ReadFile(filepath.Join(root, "cpu"+strconv.Itoa(cpu), "topology", "thread_siblings_list"))
		if err != nil {
			continue // offline or hot-unplugged
		}
		sibs, ok := parseCPUList(string(b), maxCPUs())
		if !ok {
			continue
		}
		var group []int
		for _, s := range dedupeCPUs(sibs) {
			if online[s] && (allowed == nil || allowed.IsSet(s)) {
				group = append(group, s)
			}
		}
		if len(group) < 2 {
			continue // a singleton core or no allowed sibling
		}
		sort.Ints(group)
		overlap := false
		for _, c := range group {
			if assigned[c] {
				overlap = true
				break
			}
		}
		if overlap {
			continue // inconsistent sibling groups claiming the same CPU
		}
		for _, c := range group {
			assigned[c] = true
		}
		t.primary = append(t.primary, group[0])
		t.secondary = append(t.secondary, group[1:]...)
	}
	if len(t.secondary) == 0 {
		return topology{}, false
	}
	return t, true
}

func dedupeCPUs(cpus []int) []int {
	if len(cpus) == 0 {
		return nil
	}
	sort.Ints(cpus)
	out := cpus[:1]
	for _, c := range cpus[1:] {
		if c != out[len(out)-1] {
			out = append(out, c)
		}
	}
	return out
}

// parseCPUList parses a Linux CPU list such as "0,4", "0-1" or "0-3,6".
// Ranges are bounded before expansion, so a corrupt range cannot exhaust memory.
func parseCPUList(s string, max int) ([]int, bool) {
	var out []int
	for _, part := range strings.Split(strings.TrimSpace(s), ",") {
		lo, hi, isRange := strings.Cut(strings.TrimSpace(part), "-")
		a, err := strconv.Atoi(strings.TrimSpace(lo))
		if err != nil || a < 0 || a >= max {
			return nil, false
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(strings.TrimSpace(hi)); err != nil || b < a || b >= max {
				return nil, false
			}
		}
		for c := a; c <= b; c++ {
			out = append(out, c)
		}
	}
	return out, len(out) > 0
}
