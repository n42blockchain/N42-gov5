// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

func TestCheckLineWaitsOnlyInDebt(t *testing.T) {
	const member, stranger, other = peer.ID("member"), peer.ID("stranger"), peer.ID("other")
	b := newCheckBudget([]peer.ID{member}, time.Now())

	// Within the budget nobody waits, however many there are.
	var leaves []func()
	for range waitStrangers {
		leave, ok := b.enter(context.Background(), stranger)
		if !ok {
			t.Fatal("refused within the budget")
		}
		leaves = append(leaves, leave)
	}
	if !b.full(stranger) || !b.full(other) || b.full(member) {
		t.Error("strangers share one line, a configured peer has its own")
	}
	for _, leave := range leaves {
		leave()
	}
	if b.full(stranger) {
		t.Error("the line is empty again")
	}

	// In debt: strangers wait, the member does not.
	b.failed(stranger, checkBurst+10*time.Millisecond, time.Now())
	start := time.Now()
	if leave, ok := b.enter(context.Background(), member); !ok || time.Since(start) > 20*time.Millisecond {
		t.Error("the member paid for a stranger")
	} else {
		leave()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if _, ok := b.enter(ctx, other); ok {
		t.Error("a stranger in debt was let in")
	}
	leave, ok := b.enter(context.Background(), other)
	if waited := time.Since(start); !ok || waited < 40*time.Millisecond { // 10 ms at a fifth is 50 ms
		t.Errorf("let in after %v", waited)
	}
	leave()
	if l, _, _ := b.line(stranger); l.inside.Load() != 0 || len(l.turn) != 0 {
		t.Error("the line leaks")
	}
}

// A crowd in debt fails one after the other: the cost stays near the share.
func TestCheckLineCrowdFailsOneByOne(t *testing.T) {
	const stranger = peer.ID("stranger")
	b := newCheckBudget(nil, time.Now())
	b.failed(stranger, checkBurst+time.Millisecond, time.Now())
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	var checked, together, most atomic.Int64
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			leave, ok := b.enter(ctx, stranger)
			if !ok {
				return
			}
			n := together.Add(1)
			for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
			}
			b.failed(stranger, 10*time.Millisecond, time.Now()) // what the check cost
			checked.Add(1)
			together.Add(-1)
			leave()
		}()
	}
	wg.Wait()
	// 300 ms at a fifth pay for 60 ms: six checks and the one in debt.
	if n := checked.Load(); n < 2 || n > 8 || most.Load() != 1 {
		t.Errorf("%d checks in 300 ms, %d at once", n, most.Load())
	}
}

// A Service made for a node has all three limits; the nil forms are for tests.
func TestNewServiceHasMessageLimits(t *testing.T) {
	s := NewService(nil, nil, nil, "gossip", "rpc")
	if s.checkCost == nil || s.passed == nil || s.far == nil {
		t.Fatalf("budget %v, passed %v, far %v: want all set", s.checkCost, s.passed, s.far)
	}
	s.SetConfiguredPeers(nil)
	if s.checkCost == nil || s.far == nil {
		t.Fatal("no limits after SetConfiguredPeers(nil)")
	}
}
