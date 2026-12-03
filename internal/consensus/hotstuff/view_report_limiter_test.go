// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
)

// limiterAt returns a limiter with a settable clock and the member "m".
func limiterAt(t *testing.T) (*viewReportLimiter, *time.Time) {
	t.Helper()
	now := time.Unix(1000, 0)
	l := newViewReportLimiter(time.Second, func(p peer.ID) bool { return p == "m" })
	l.now = func() time.Time { return now }
	return l, &now
}

// A flood of 100k distinct strangers inside one interval keeps the map at
// the cap, the member keeps its 1/s and is never evicted, and after the flood
// a new stranger is still answered (no global limit).
func TestViewReportLimiterFloodBounded(t *testing.T) {
	l, now := limiterAt(t)
	if !l.allow("m") {
		t.Fatal("member not answered")
	}
	start := *now
	memberReplies := 1
	for i := 0; i < 100_000; i++ {
		// 100k requests spread over 3 s: every stranger is fresh (inside one
		// interval of its own entry), so pruning alone cannot bound the map.
		*now = start.Add(time.Duration(i) * 30 * time.Microsecond)
		if !l.allow(peer.ID(fmt.Sprintf("s%d", i))) {
			t.Fatalf("stranger %d refused: there must be no global limit", i)
		}
		if s, _ := l.size(); s > viewReportStrangerCap {
			t.Fatalf("stranger map %d above cap %d", s, viewReportStrangerCap)
		}
		if l.allow("m") {
			memberReplies++
		}
	}
	// 3 s of flood: replies at 0, 1, 2 s (the clock ends just below 3 s). An
	// evicted member entry would let it through again early.
	if memberReplies != 3 {
		t.Fatalf("member answered %d times over 3 s, want 3 (evicted?)", memberReplies)
	}
	if _, ok := l.members["m"]; !ok {
		t.Fatal("member entry gone")
	}
	if s, m := l.size(); s > viewReportStrangerCap || m != 1 {
		t.Fatalf("after flood: %d strangers, %d members", s, m)
	}
	if !l.allow("new-stranger") {
		t.Fatal("a new stranger after the flood was refused")
	}
}

// The per-peer limit: one reply per second for a stranger and a member.
func TestViewReportLimiterPerPeer(t *testing.T) {
	l, now := limiterAt(t)
	for _, p := range []peer.ID{"a", "m"} {
		if !l.allow(p) {
			t.Fatalf("%s: first request refused", p)
		}
		if l.allow(p) {
			t.Fatalf("%s: second request in the same instant answered", p)
		}
	}
	*now = now.Add(999 * time.Millisecond)
	if l.allow("a") || l.allow("m") {
		t.Fatal("answered before a second passed")
	}
	*now = now.Add(time.Millisecond)
	if !l.allow("a") || !l.allow("m") {
		t.Fatal("refused after a second")
	}
}

// A stranger evicted by the cap is answered again early; that is the accepted
// cost of a bounded map (spec ruling 2026-12-03).
func TestViewReportLimiterEvictsOldestStranger(t *testing.T) {
	l, now := limiterAt(t)
	l.maxStrangers = 2
	l.allow("a")
	*now = now.Add(time.Millisecond)
	l.allow("b")
	*now = now.Add(time.Millisecond)
	l.allow("c") // evicts a, the oldest
	if s, _ := l.size(); s != 2 {
		t.Fatalf("%d strangers, want 2", s)
	}
	if l.allow("b") {
		t.Fatal("b was evicted instead of the oldest")
	}
	if !l.allow("a") {
		t.Fatal("evicted a not answered")
	}
}

// A peer learned as a member moves out of the stranger map.
func TestViewReportLimiterStrangerBecomesMember(t *testing.T) {
	known := false
	l := newViewReportLimiter(time.Second, func(p peer.ID) bool { return known && p == "x" })
	now := time.Unix(1000, 0)
	l.now = func() time.Time { return now }
	l.allow("x")
	known = true
	now = now.Add(time.Second)
	if !l.allow("x") {
		t.Fatal("member refused")
	}
	if s, m := l.size(); s != 0 || m != 1 {
		t.Fatalf("%d strangers, %d members, want 0 and 1", s, m)
	}
}

// nil member predicate: every peer is a stranger, still bounded.
func TestViewReportLimiterNilMembers(t *testing.T) {
	l := newViewReportLimiter(time.Second, nil)
	if !l.allow("m") || l.allow("m") {
		t.Fatal("nil predicate: per-peer limit broken")
	}
}

func TestRotorIsRegisteredPeer(t *testing.T) {
	var nilRotor *Rotor
	if nilRotor.IsRegisteredPeer("p") {
		t.Fatal("nil rotor knows a peer")
	}
	r := NewRotor(3)
	r.RegisterValidator(types.Address{1}, "p")
	if !r.IsRegisteredPeer("p") || r.IsRegisteredPeer("q") || r.IsRegisteredPeer("") {
		t.Fatal("IsRegisteredPeer wrong")
	}
}
