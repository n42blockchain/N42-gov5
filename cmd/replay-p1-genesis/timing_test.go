package main

import (
	"encoding/json"
	"testing"
)

func timingMap(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(`{"blockIntervalMs":2000,"baseTimeoutMs":6000,"maxTimeoutMs":30000}`), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestApplyTimingKeepsStandardTimeouts(t *testing.T) {
	m := timingMap(t)
	got, err := applyTiming(m, 8000, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got != (hotstuffTiming{interval: 8000, base: 6000, max: 30000}) {
		t.Fatalf("got %+v", got)
	}
}

func TestApplyTimingOverrides(t *testing.T) {
	m := timingMap(t)
	got, err := applyTiming(m, 4000, 12000, 60000)
	if err != nil {
		t.Fatal(err)
	}
	if got != (hotstuffTiming{interval: 4000, base: 12000, max: 60000}) {
		t.Fatalf("got %+v", got)
	}
	// The values must land in the map that the configDigest is computed from.
	raw, _ := json.Marshal(m)
	var back struct{ BlockIntervalMs, BaseTimeoutMs, MaxTimeoutMs uint64 }
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.BlockIntervalMs != 4000 || back.BaseTimeoutMs != 12000 || back.MaxTimeoutMs != 60000 {
		t.Fatalf("map holds %+v", back)
	}
}

func TestApplyTimingRefusals(t *testing.T) {
	for _, c := range []struct {
		name                 string
		interval, base, max uint64
	}{
		{"zero interval", 0, 0, 0},
		{"sub-second interval", 2500, 0, 0},
		{"max below base", 8000, 12000, 10000},
		{"max below standard base", 8000, 0, 5000},
	} {
		if _, err := applyTiming(timingMap(t), c.interval, c.base, c.max); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
}
