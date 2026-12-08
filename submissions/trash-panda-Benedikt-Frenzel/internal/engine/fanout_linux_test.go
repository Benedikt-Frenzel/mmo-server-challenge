//go:build linux

package engine

import (
	"testing"
	"time"

	"trash-panda/internal/terrain"
	"trash-panda/internal/transport"
)

// TestLinuxAdapterDoesNotPinInMemoryEngine guards the pinning scope: building
// and closing a real adapter must not leave process-wide state that makes an
// in-memory engine pin its fan-out workers.
func TestLinuxAdapterDoesNotPinInMemoryEngine(t *testing.T) {
	real := transport.NewLinuxUDPAdapter(4)
	var _ fanPinner = real
	if err := real.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	tx := transport.NewInMemoryAdapter(4)
	if _, ok := any(tx).(fanPinner); ok {
		t.Fatal("in-memory transport implements fanPinner")
	}
	e := New(Config{MaxPlayers: 8, Workers: 4, HotspotSeed: 42}, terrain.Generate(1), tx, nil)
	e.StepTick(time.Unix(1_000_000, 0))
	e.Close()
}
