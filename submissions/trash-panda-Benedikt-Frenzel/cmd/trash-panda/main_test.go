package main

import (
	"strings"
	"testing"
)

func TestParseConfigDefaultsAndEnv(t *testing.T) {
	t.Setenv("PORT", "")
	t.Setenv("HOTSPOT_SEED", "")
	cfg, err := parseConfig(nil)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if cfg.port != 7000 || cfg.seed != 42 || cfg.terrainPath != "terrain.txt" || cfg.maxPlayers != 65536 {
		t.Errorf("defaults = %+v, want port 7000 seed 42 terrain.txt max 65536", cfg)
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
	cfg, err := parseConfig([]string{"--port", "7200", "--seed", "7"})
	if err != nil {
		t.Fatalf("explicit flags did not override bad env: %v", err)
	}
	if cfg.port != 7200 || cfg.seed != 7 {
		t.Errorf("flags = port %d seed %d, want 7200 / 7", cfg.port, cfg.seed)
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
}
