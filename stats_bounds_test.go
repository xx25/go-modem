package modem

import (
	"testing"
	"time"
)

// TestStatsBoundsFuncSupersedesConfig pins the live half of the capture
// configuration: a supplier installed in the Config wins over the
// per-line Config fields, which are only the fallback.
func TestStatsBoundsFuncSupersedesConfig(t *testing.T) {
	m := &Modem{config: Config{
		StatsTimeout:  9 * time.Second,
		StatsBudget:   19 * time.Second,
		StatsMaxPages: 3,
		StatsMaxBytes: 111,
		StatsBoundsFunc: func() StatsBounds {
			return StatsBounds{
				Timeout:  42 * time.Second,
				Budget:   77 * time.Second,
				MaxPages: 5,
				MaxBytes: 4096,
			}
		},
	}}

	got := m.statsBounds()
	want := StatsBounds{Timeout: 42 * time.Second, Budget: 77 * time.Second, MaxPages: 5, MaxBytes: 4096}
	if got != want {
		t.Fatalf("statsBounds() = %+v, want %+v", got, want)
	}

	// statsTuning must read through the same resolver, or the per-command
	// timeout and the page/byte caps would silently keep serving the
	// startup values while only the budget tracked the setting.
	tune := m.statsTuning()
	if tune.timeout != 42*time.Second || tune.maxPages != 5 || tune.maxBytes != 4096 {
		t.Fatalf("statsTuning did not take the live bounds: %+v", tune)
	}
}

// TestStatsBoundsFuncZeroFieldsFallBack pins that a partially-filled or
// all-zero live struct degrades to the Config value and then to the
// package default, rather than clamping a capture to zero.
func TestStatsBoundsFuncZeroFieldsFallBack(t *testing.T) {
	m := &Modem{config: Config{
		StatsTimeout:    9 * time.Second,
		StatsBoundsFunc: func() StatsBounds { return StatsBounds{MaxPages: 5} },
	}}

	got := m.statsBounds()
	if got.Timeout != 9*time.Second {
		t.Fatalf("zero live Timeout should fall back to Config, got %v", got.Timeout)
	}
	if got.MaxPages != 5 {
		t.Fatalf("live MaxPages = %d, want 5", got.MaxPages)
	}
	// Neither layer set these, so the package defaults must still apply.
	tune := m.statsTuning()
	if tune.maxBytes != defaultStatsMaxBytes {
		t.Fatalf("maxBytes = %d, want package default %d", tune.maxBytes, defaultStatsMaxBytes)
	}
}
