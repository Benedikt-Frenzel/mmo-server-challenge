//go:build linux

package transport

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

// writeTopology lays out a fake /sys/devices/system/cpu tree.
func writeTopology(t *testing.T, root, online string, siblings map[int]string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "online"), []byte(online), 0o644); err != nil {
		t.Fatal(err)
	}
	for cpu, sibs := range siblings {
		dir := filepath.Join(root, "cpu"+strconv.Itoa(cpu), "topology")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "thread_siblings_list"), []byte(sibs), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func mask(cpus ...int) *unix.CPUSet {
	var set unix.CPUSet
	for _, cpu := range cpus {
		set.Set(cpu)
	}
	return &set
}

func allCPUs(n int) *unix.CPUSet {
	var set unix.CPUSet
	for cpu := 0; cpu < n; cpu++ {
		set.Set(cpu)
	}
	return &set
}

func TestParseCPUList(t *testing.T) {
	cases := []struct {
		in   string
		want []int
		ok   bool
	}{
		{"0", []int{0}, true},
		{"0,4", []int{0, 4}, true},
		{"0-1", []int{0, 1}, true},
		{"0-3,6,8-9", []int{0, 1, 2, 3, 6, 8, 9}, true},
		{" 0 - 1 \n", []int{0, 1}, true},
		{"", nil, false},
		{"x", nil, false},
		{"3-1", nil, false},
		{"0,,4", nil, false},
		{"0-1-2", nil, false},
		{"-1", nil, false},
		{"0-999999999", nil, false},
		{"64", nil, false},
	}
	for _, tc := range cases {
		got, ok := parseCPUList(tc.in, 64)
		if ok != tc.ok || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseCPUList(%q) = %v, %v; want %v, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestDedupeCPUs(t *testing.T) {
	cases := []struct {
		in, want []int
	}{
		{[]int{0, 0}, []int{0}},
		{[]int{4, 0, 4}, []int{0, 4}},
		{nil, nil},
	}
	for _, tc := range cases {
		if got := dedupeCPUs(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("dedupeCPUs(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestLoadTopologyAWSSiblings covers the c6in layout: CPU 0 and 4 are the two
// threads of core 0, CPU 1 and 5 of core 1, and so on.
func TestLoadTopologyAWSSiblings(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-7", map[int]string{
		0: "0,4", 4: "0,4",
		1: "1,5", 5: "1,5",
		2: "2,6", 6: "2,6",
		3: "3,7", 7: "3,7",
	})
	got, ok := loadTopology(root, allCPUs(8))
	if !ok {
		t.Fatal("loadTopology rejected a 2-way SMT tree")
	}
	want := topology{primary: []int{0, 1, 2, 3}, secondary: []int{4, 5, 6, 7}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("topology = %+v, want %+v", got, want)
	}
}

// TestLoadTopologySiblingOmitsSelf covers a cpu0 whose thread_siblings_list
// names only its sibling: the pair is still detected from cpu4's list.
func TestLoadTopologySiblingOmitsSelf(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-7", map[int]string{
		0: "4", 4: "0,4",
		1: "1,5", 5: "1,5",
		2: "2,6", 6: "2,6",
		3: "3,7", 7: "3,7",
	})
	got, ok := loadTopology(root, allCPUs(8))
	if !ok {
		t.Fatal("loadTopology rejected a sibling list that omits its own CPU")
	}
	if len(got.primary) != 4 || len(got.secondary) != 4 {
		t.Fatalf("topology = %+v, want 4 primary and 4 secondary CPUs", got)
	}
	seen := make(map[int]int, 8)
	for _, cpu := range got.primary {
		seen[cpu]++
	}
	for _, cpu := range got.secondary {
		seen[cpu]++
	}
	if len(seen) != 8 {
		t.Fatalf("topology = %+v, want disjoint primary/secondary covering all 8 CPUs", got)
	}
	for cpu := 0; cpu < 8; cpu++ {
		if seen[cpu] != 1 {
			t.Fatalf("cpu %d appears %d times in %+v, want exactly once", cpu, seen[cpu], got)
		}
	}
}

func TestLoadTopologyRanges(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-1", map[int]string{0: "0-1", 1: "0-1"})
	got, ok := loadTopology(root, allCPUs(2))
	if !ok {
		t.Fatal("loadTopology rejected a range sibling list")
	}
	want := topology{primary: []int{0}, secondary: []int{1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("topology = %+v, want %+v", got, want)
	}
}

func TestLoadTopologyNonSMT(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-3", map[int]string{0: "0", 1: "1", 2: "2", 3: "3"})
	if got, ok := loadTopology(root, allCPUs(4)); ok {
		t.Fatalf("topology = %+v, want a no-op on a non-SMT host", got)
	}
}

// TestLoadTopologyDuplicateSibling makes sure "0,0" is one CPU, not a pair.
func TestLoadTopologyDuplicateSibling(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-1", map[int]string{0: "0,0", 1: "1"})
	if got, ok := loadTopology(root, allCPUs(2)); ok {
		t.Fatalf("topology = %+v, want a no-op for a duplicate sibling", got)
	}
}

// TestLoadTopologyOverlap discards a later group that claims a CPU an earlier
// core already owns.
func TestLoadTopologyOverlap(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-2", map[int]string{0: "0,1", 1: "1,2", 2: "1,2"})
	got, ok := loadTopology(root, allCPUs(3))
	if !ok {
		t.Fatal("loadTopology rejected the first valid pair")
	}
	want := topology{primary: []int{0}, secondary: []int{1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("topology = %+v, want %+v", got, want)
	}
}

// TestLoadTopologyOfflineSibling drops an offline CPU from a sibling list.
func TestLoadTopologyOfflineSibling(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-8", map[int]string{0: "0,9"})
	if got, ok := loadTopology(root, allCPUs(10)); ok {
		t.Fatalf("topology = %+v, want a no-op: CPU 9 is offline", got)
	}
}

func TestLoadTopologyMixedPairsAndSingletons(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-5", map[int]string{
		0: "0,4", 4: "0,4",
		1: "1,5", 5: "1,5",
		2: "2", 3: "3",
	})
	got, ok := loadTopology(root, allCPUs(6))
	if !ok {
		t.Fatal("loadTopology rejected a mixed tree")
	}
	want := topology{primary: []int{0, 1}, secondary: []int{4, 5}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("topology = %+v, want %+v", got, want)
	}
}

func TestLoadTopologyMalformedGroup(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-5", map[int]string{
		0: "bad", 1: "1,5", 5: "1,5",
	})
	got, ok := loadTopology(root, allCPUs(6))
	if !ok {
		t.Fatal("loadTopology rejected the valid pair next to a malformed group")
	}
	want := topology{primary: []int{1}, secondary: []int{5}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("topology = %+v, want %+v", got, want)
	}
}

func TestLoadTopologyCorruptRange(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-1", map[int]string{0: "0-999999999", 1: "1"})
	if got, ok := loadTopology(root, allCPUs(2)); ok {
		t.Fatalf("topology = %+v, want a no-op for a corrupt range", got)
	}
}

func TestLoadTopologyMissingRoot(t *testing.T) {
	if got, ok := loadTopology(t.TempDir(), allCPUs(2)); ok {
		t.Fatalf("topology = %+v, want a no-op with no sysfs tree", got)
	}
}

// TestLoadTopologyAllowedMask respects the process's launch affinity: on a
// hybrid tree, a mask over E-cores only cannot pin, and a mask over one SMT
// pair stays inside that mask.
func TestLoadTopologyAllowedMask(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-15", map[int]string{
		0: "0,4", 4: "0,4",
		1: "1,5", 5: "1,5",
		2: "2,6", 6: "2,6",
		3: "3,7", 7: "3,7",
		8: "8", 9: "9", 10: "10", 11: "11",
		12: "12", 13: "13", 14: "14", 15: "15",
	})
	if got, ok := loadTopology(root, mask(12, 13, 14, 15)); ok {
		t.Fatalf("topology = %+v, want pinning disabled on an E-core-only mask", got)
	}
	got, ok := loadTopology(root, mask(0, 4, 1, 5, 12, 13, 14, 15))
	if !ok {
		t.Fatal("loadTopology dropped the allowed SMT pairs")
	}
	want := topology{primary: []int{0, 1}, secondary: []int{4, 5}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("topology = %+v, want %+v", got, want)
	}
}

// TestLoadTopologyMissingAndOffline skips CPUs with no siblings file and CPUs
// missing from the online list.
func TestLoadTopologyMissingAndOffline(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-3", map[int]string{
		0: "0,1",
		2: "2,3",
		5: "5,9", // not online: must be ignored
	})
	got, ok := loadTopology(root, allCPUs(10))
	if !ok {
		t.Fatal("loadTopology rejected a partly offline tree")
	}
	want := topology{primary: []int{0, 2}, secondary: []int{1, 3}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("topology = %+v, want %+v", got, want)
	}
}

func TestTopologySelectionOutOfRange(t *testing.T) {
	tp := topology{primary: []int{0, 2, 4}, secondary: []int{1, 3}}
	for i, want := range []int{0, 2, 4} {
		if got, ok := tp.fan(i); !ok || got != want {
			t.Errorf("fan(%d) = %d, %v; want %d, true", i, got, ok, want)
		}
	}
	for _, i := range []int{-1, 3, 1 << 20} {
		if got, ok := tp.fan(i); ok {
			t.Errorf("fan(%d) = %d, want an out-of-range no-op", i, got)
		}
	}
	for i, want := range []int{1, 3, 1} {
		if got, ok := tp.recv(i); !ok || got != want {
			t.Errorf("recv(%d) = %d, %v; want %d, true", i, got, ok, want)
		}
	}
	if got, ok := tp.recv(-1); ok {
		t.Errorf("recv(-1) = %d, want a no-op", got)
	}
	if got, ok := (topology{primary: []int{0}}).recv(0); ok {
		t.Errorf("recv without secondary siblings = %d, want a no-op", got)
	}
}

// TestPinThreadRestoresAffinity pins to one allowed CPU and checks the cleanup
// restores the thread's original mask before unlocking it.
func TestPinThreadRestoresAffinity(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var orig unix.CPUSet
	if err := unix.SchedGetaffinity(0, &orig); err != nil {
		t.Skipf("SchedGetaffinity: %v", err)
	}
	cpu := -1
	for c := 0; c < maxCPUs(); c++ {
		if orig.IsSet(c) {
			cpu = c
			break
		}
	}
	if cpu < 0 {
		t.Skip("no CPU in the current affinity mask")
	}

	unpin := pinThread(cpu)
	var pinned unix.CPUSet
	if err := unix.SchedGetaffinity(0, &pinned); err != nil {
		unpin()
		t.Fatalf("SchedGetaffinity while pinned: %v", err)
	}
	if pinned.Count() != 1 || !pinned.IsSet(cpu) {
		unpin()
		t.Fatalf("pinned mask = %v, want only CPU %d", pinned, cpu)
	}
	unpin()

	var after unix.CPUSet
	if err := unix.SchedGetaffinity(0, &after); err != nil {
		t.Fatalf("SchedGetaffinity after unpin: %v", err)
	}
	if after != orig {
		t.Fatalf("mask after unpin = %v, want the original %v", after, orig)
	}
}

// TestPinThreadRejectsUnavailableCPU keeps the thread's mask intact when the
// target CPU is not allowed.
func TestPinThreadRejectsUnavailableCPU(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var orig unix.CPUSet
	if err := unix.SchedGetaffinity(0, &orig); err != nil {
		t.Skipf("SchedGetaffinity: %v", err)
	}
	bad := -1
	for c := 0; c < maxCPUs(); c++ {
		if !orig.IsSet(c) {
			bad = c
			break
		}
	}
	if bad < 0 {
		t.Skip("every CPU is allowed")
	}

	pinThread(bad)()
	for _, cpu := range []int{-1, maxCPUs()} {
		pinThread(cpu)()
	}
	var after unix.CPUSet
	if err := unix.SchedGetaffinity(0, &after); err != nil {
		t.Fatalf("SchedGetaffinity: %v", err)
	}
	if after != orig {
		t.Fatalf("mask = %v, want the original %v", after, orig)
	}
}
