//go:build linux

package transport

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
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
	}
	for _, tc := range cases {
		got, ok := parseCPUList(tc.in)
		if ok != tc.ok || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseCPUList(%q) = %v, %v; want %v, %v", tc.in, got, ok, tc.want, tc.ok)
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
	got, ok := loadTopology(root)
	if !ok {
		t.Fatal("loadTopology rejected a 2-way SMT tree")
	}
	want := topology{primary: []int{0, 1, 2, 3}, secondary: []int{4, 5, 6, 7}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("topology = %+v, want %+v", got, want)
	}
}

func TestLoadTopologyRanges(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-1", map[int]string{0: "0-1", 1: "0-1"})
	got, ok := loadTopology(root)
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
	if got, ok := loadTopology(root); ok {
		t.Fatalf("topology = %+v, want a no-op on a non-SMT host", got)
	}
}

// TestLoadTopologyOfflineAndMissing skips CPUs with no siblings file (offline
// or hot-unplugged) and CPUs missing from the online list.
func TestLoadTopologyOfflineAndMissing(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-3", map[int]string{
		0: "0,6",
		2: "2,3",
		5: "5,9", // not online: must be ignored
	})
	got, ok := loadTopology(root)
	if !ok {
		t.Fatal("loadTopology rejected a partly offline tree")
	}
	want := topology{primary: []int{0, 2}, secondary: []int{6, 3}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("topology = %+v, want %+v", got, want)
	}
}

func TestLoadTopologyMissingRoot(t *testing.T) {
	if got, ok := loadTopology(t.TempDir()); ok {
		t.Fatalf("topology = %+v, want a no-op with no sysfs tree", got)
	}
}

func TestLoadTopologyMalformed(t *testing.T) {
	root := t.TempDir()
	writeTopology(t, root, "0-2", map[int]string{0: "bad", 1: "", 2: "2"})
	if got, ok := loadTopology(root); ok {
		t.Fatalf("topology = %+v, want a no-op on malformed data", got)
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

// TestPinHelpersIgnoreBadIndex makes sure the exported seam never panics on an
// index no topology can satisfy.
func TestPinHelpersIgnoreBadIndex(t *testing.T) {
	PinFanWorker(-1)
	PinFanWorker(1 << 20)
	PinRecvWorker(-1)
}
