package main

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"trash-panda/internal/engine"
	"trash-panda/internal/game"
	"trash-panda/internal/terrain"
	"trash-panda/internal/transport"
)

func TestParseConfigDefaultsAndEnv(t *testing.T) {
	t.Setenv("PORT", "")
	t.Setenv("HOTSPOT_SEED", "")
	cfg, err := parseConfig(nil)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if cfg.port != 7000 || cfg.seed != 42 || cfg.terrainPath != "terrain.txt" || cfg.maxPlayers != 65536 || cfg.pprofAddr != "" {
		t.Errorf("defaults = %+v, want port 7000 seed 42 terrain.txt max 65536 pprof off", cfg)
	}

	t.Setenv("PORT", "7100")
	t.Setenv("HOTSPOT_SEED", "12345")
	cfg, err = parseConfig(nil)
	if err != nil {
		t.Fatalf("parseConfig with env: %v", err)
	}
	if cfg.port != 7100 || cfg.seed != 12345 {
		t.Errorf("env = port %d seed %d, want 7100 / 12345", cfg.port, cfg.seed)
	}
}

func TestParseConfigRejectsBadEnv(t *testing.T) {
	t.Setenv("HOTSPOT_SEED", "")
	t.Setenv("PORT", "not-a-number")
	if _, err := parseConfig(nil); err == nil || !strings.Contains(err.Error(), "PORT") {
		t.Fatalf("bad PORT: err = %v, want a PORT error", err)
	}

	t.Setenv("PORT", "")
	t.Setenv("HOTSPOT_SEED", "also-bad")
	if _, err := parseConfig(nil); err == nil || !strings.Contains(err.Error(), "HOTSPOT_SEED") {
		t.Fatalf("bad HOTSPOT_SEED: err = %v, want a HOTSPOT_SEED error", err)
	}
}

func TestParseConfigFlagsOverrideEnv(t *testing.T) {
	t.Setenv("PORT", "not-a-number")
	t.Setenv("HOTSPOT_SEED", "also-bad")
	cfg, err := parseConfig([]string{"--port", "7200", "--seed", "7", "--pprof", "localhost:6060"})
	if err != nil {
		t.Fatalf("explicit flags did not override bad env: %v", err)
	}
	if cfg.port != 7200 || cfg.seed != 7 || cfg.pprofAddr != "localhost:6060" {
		t.Errorf("flags = port %d seed %d pprof %q, want 7200 / 7 / localhost:6060", cfg.port, cfg.seed, cfg.pprofAddr)
	}
}

func TestParseConfigRejectsZeroPortAndWorkers(t *testing.T) {
	t.Setenv("PORT", "")
	t.Setenv("HOTSPOT_SEED", "")
	if _, err := parseConfig([]string{"--port", "0"}); err == nil || !strings.Contains(err.Error(), "port must be >= 1") {
		t.Errorf("--port 0: err = %v, want a port error", err)
	}
	if _, err := parseConfig([]string{"--workers", "0"}); err == nil || !strings.Contains(err.Error(), "workers must be >= 1") {
		t.Errorf("--workers 0: err = %v, want a workers error", err)
	}
	if _, err := parseConfig([]string{"--max-players", "0"}); err == nil || !strings.Contains(err.Error(), "max-players must be >= 1") {
		t.Errorf("--max-players 0: err = %v, want a max-players error", err)
	}
}

// TestParseConfigWorkersDefaultAndOverride pins the NumCPU default (capped at
// MaxPorts) and checks that an explicit --workers flag still wins.
func TestParseConfigWorkersDefaultAndOverride(t *testing.T) {
	t.Setenv("PORT", "")
	t.Setenv("HOTSPOT_SEED", "")
	cfg, err := parseConfig(nil)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if want := min(max(1, runtime.NumCPU()), transport.MaxPorts); cfg.workers != want {
		t.Errorf("default workers = %d, want %d", cfg.workers, want)
	}
	cfg, err = parseConfig([]string{"--workers", "4"})
	if err != nil {
		t.Fatalf("parseConfig --workers 4: %v", err)
	}
	if cfg.workers != 4 {
		t.Errorf("--workers 4 = %d, want 4", cfg.workers)
	}
}

// TestGameWiredTickDoesNotAllocate guards the whole server tick with the game
// rules wired in: the extension seam must stay allocation-free in steady state.
func TestGameWiredTickDoesNotAllocate(t *testing.T) {
	m := terrain.Generate(1)
	a := transport.NewInMemoryAdapter(1)
	e := engine.New(engine.Config{MaxPlayers: 8, Workers: 1, HotspotSeed: 42}, m, a, game.New(m, 8))
	defer e.Close()
	now := time.Unix(1_000_000, 0)
	n := testing.AllocsPerRun(1000, func() {
		e.StepTick(now)
		now = now.Add(50 * time.Millisecond)
	})
	if n != 0 {
		t.Fatalf("game-wired StepTick allocates %v per tick, want 0", n)
	}
}
