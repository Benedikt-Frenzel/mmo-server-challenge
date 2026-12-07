package main

import "testing"

func TestEnvOverrides(t *testing.T) {
	t.Setenv("PORT", "")
	t.Setenv("HOTSPOT_SEED", "")
	if got := envInt("PORT", 7000); got != 7000 {
		t.Errorf("envInt default = %d, want 7000", got)
	}
	if got := envUint64("HOTSPOT_SEED", 42); got != 42 {
		t.Errorf("envUint64 default = %d, want 42", got)
	}

	t.Setenv("PORT", "7100")
	t.Setenv("HOTSPOT_SEED", "12345")
	if got := envInt("PORT", 7000); got != 7100 {
		t.Errorf("envInt override = %d, want 7100", got)
	}
	if got := envUint64("HOTSPOT_SEED", 42); got != 12345 {
		t.Errorf("envUint64 override = %d, want 12345", got)
	}
}
