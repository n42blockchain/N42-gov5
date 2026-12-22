// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/params"
)

// p1Backoff is the profile-1 ladder for base 12 s / max 60 s with g = 1.
var p1Backoff = []time.Duration{12 * time.Second, 24 * time.Second, 48 * time.Second, 60 * time.Second, 60 * time.Second}

func feedLatencies(p *Pacemaker, d time.Duration, n int) {
	for i := 0; i < n; i++ {
		p.ObserveCommitLatency(d)
	}
}

func checkLadder(t *testing.T, p *Pacemaker, want []time.Duration) {
	t.Helper()
	for k, w := range want {
		if got := p.TimeoutDuration(uint32(k)); got != w {
			t.Errorf("c=%d: %v, want %v", k, got, w)
		}
	}
}

// TestPacemakerFixedBaseIgnoresLatency: with the base fixed (profile 1),
// 8 s commit latencies (slot wait included) leave the first-view timeout at
// the genesis base 12 s, and backoff still doubles up to max 60 s.
func TestPacemakerFixedBaseIgnoresLatency(t *testing.T) {
	p := NewPacemaker(12000, 60000)
	p.SetFixedBase(true)
	feedLatencies(p, 8*time.Second, 2*latencyWindow)
	checkLadder(t, p, p1Backoff)
}

// TestPacemakerFixedBaseDropsEarlierSamples: samples collected before the
// base is fixed no longer count.
func TestPacemakerFixedBaseDropsEarlierSamples(t *testing.T) {
	p := NewPacemaker(12000, 60000)
	feedLatencies(p, 8*time.Second, latencyWindow)
	if got := p.TimeoutDuration(0); got != 16*time.Second {
		t.Fatalf("adaptive before fixing: %v, want 16s", got)
	}
	p.SetFixedBase(true)
	checkLadder(t, p, p1Backoff)
}

// TestPacemakerAdaptiveBaseUnchanged: without the option the adaptive base
// max(base, 2*p95) still applies (legacy behaviour).
func TestPacemakerAdaptiveBaseUnchanged(t *testing.T) {
	p := NewPacemaker(12000, 60000)
	feedLatencies(p, 8*time.Second, 2*latencyWindow)
	checkLadder(t, p, []time.Duration{16 * time.Second, 32 * time.Second, 60 * time.Second, 60 * time.Second})
}

// TestSetProfile1FixesPacemakerBase: SetProfile1 fixes the pacemaker base; a
// legacy engine keeps the adaptive base.
func TestSetProfile1FixesPacemakerBase(t *testing.T) {
	setup := newTestSetup(t, 4)
	p1, _ := newP1Engine(t, setup, 0)
	feedLatencies(p1.Pacemaker(), 3*time.Second, latencyWindow)
	if got := p1.Pacemaker().TimeoutDuration(0); got != time.Second {
		t.Fatalf("profile 1: first-view timeout %v, want the base 1s", got)
	}
	legacy, _ := newTestEngine(t, setup, 0)
	feedLatencies(legacy.Pacemaker(), 3*time.Second, latencyWindow)
	if got := legacy.Pacemaker().TimeoutDuration(0); got != 6*time.Second {
		t.Fatalf("legacy: first-view timeout %v, want adaptive 6s", got)
	}
}

// TestInitEngineProfile1ArmsGenesisBase: the adapter's profile-1 wiring arms
// the genesis baseTimeoutMs/maxTimeoutMs with the adaptive base off.
func TestInitEngineProfile1ArmsGenesisBase(t *testing.T) {
	setup := newTestSetup(t, 4)
	cfg := &params.HotStuffConfig{
		BaseTimeout: 1000, MaxTimeout: 10000,
		BaseTimeoutMs: 12000, MaxTimeoutMs: 60000,
	}
	h := New(cfg, &params.ChainConfig{N42Profile: params.N42Profile1, HotStuff: cfg})
	h.Authorize(setup.validators[0].Address, setup.keys[0])
	if err := h.InitEngine(setup.validators, setup.f); err != nil {
		t.Fatal(err)
	}
	p := h.Engine().Pacemaker()
	feedLatencies(p, 8*time.Second, 2*latencyWindow)
	// n = 4: g = 2.
	checkLadder(t, p, []time.Duration{12 * time.Second, 12 * time.Second, 24 * time.Second, 24 * time.Second, 48 * time.Second, 48 * time.Second, 60 * time.Second})
}
