// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package txtailcap

import (
	"testing"
	"time"
)

func TestMaxTxFromEnv(t *testing.T) {
	for _, c := range []struct {
		v    string
		want int
		bad  bool
	}{{"", 0, false}, {"0", 0, false}, {"64000000", 64_000_000, false}, {"64M", 0, true}, {"-1", 0, true}} {
		t.Setenv(EnvMaxTx, c.v)
		n, err := MaxTxFromEnv()
		if n != c.want || (err != nil) != c.bad {
			t.Errorf("%q: %d, %v", c.v, n, err)
		}
	}
}

func TestGateOffChangesNothing(t *testing.T) {
	g := New(0)
	if g != nil {
		t.Fatal("0 must be off")
	}
	g.Observe(func() int { t.Fatal("size read with the switch off"); return 0 })
	g.Close()
	if Limited() {
		t.Fatal("limited with the switch off")
	}
}

func TestGateHysteresis(t *testing.T) {
	g := New(100)
	defer g.Close()
	if g.Resume() != 75 {
		t.Fatalf("resume %d", g.Resume())
	}
	step := func(n int, want bool) {
		t.Helper()
		g.Observe(func() int { return n })
		if Limited() != want || g.State().Limited != want {
			t.Fatalf("size %d: limited %v, want %v", n, Limited(), want)
		}
	}
	step(99, false)
	step(100, true)
	step(90, true)
	step(76, true)
	time.Sleep(2 * time.Millisecond)
	if s := g.State(); s.Current <= 0 || s.Total < s.Current || s.Entries != 1 {
		t.Fatalf("state while limited: %+v", s)
	}
	step(75, false)
	first := g.State()
	if first.Current != 0 || first.Total < 2*time.Millisecond {
		t.Fatalf("state after leaving: %+v", first)
	}
	step(90, false) // between the marks, coming from below
	step(150, true)
	time.Sleep(2 * time.Millisecond)
	step(0, false)
	if s := g.State(); s.Total <= first.Total || s.Entries != 2 {
		t.Fatalf("cumulative time: %+v after %+v", s, first)
	}
}

func TestGateCloseClearsAndStaysClear(t *testing.T) {
	g := New(10)
	g.Observe(func() int { return 10 })
	g.Close()
	g.Observe(func() int { return 1000 })
	g.Close()
	if Limited() {
		t.Fatal("limited after Close")
	}
}
