// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Liveness T1, sync half: what CatchUpTo and the catch-up tick do when the
// chain's CurrentBlock() (the canonical committed head on a HotStuff chain)
// is above a block this node never applied. internal/zz_liveness_commit_hole_test.go
// shows when that state is reachable: never on a QMDB chain (the applied-
// lineage guard refuses the commit), and on a non-QMDB HotStuff chain when a
// committed block is stored without executing (header only, or a skipped
// body).

package sync

import (
	"testing"

	"github.com/n42blockchain/N42/common/block"
)

// ltCanonAhead is the harness chain with its canonical head (CurrentBlock)
// pinned above the applied head, the state the non-QMDB commit walk leaves.
type ltCanonAhead struct {
	*harnessChain
	canon block.IBlock
}

func (c *ltCanonAhead) CurrentBlock() block.IBlock { return c.canon }

func TestLivenessCatchUpToEarlyReturnLeavesHoleBelowCanonical(t *testing.T) {
	all := harnessBase(20)
	applied := newHarnessChain(all[:9]...) // applied through 8
	for _, b := range all[10:11] {
		applied.store(b) // 10 stored; 9 missing entirely
	}
	chain := &ltCanonAhead{harnessChain: applied, canon: all[10]} // canonical 10
	net := newHarnessNet(t, applied)
	net.svc.cfg.chain = chain

	// Case 1: the network is quiet at the canonical height (peers advertise
	// and store 10). This is the state a member reaches when the commit walk
	// skipped its unexecuted block and no newer block is committed.
	quiet := []*harnessPeer{}
	for i := 0; i < 3; i++ {
		quiet = append(quiet, net.addPeer(10, harnessHonest, all[:11]...))
	}
	net.svc.CatchUpTo(10)
	for round := 0; round < 3; round++ {
		net.svc.CatchUp() // the 8 s tick
	}
	asked := 0
	for _, p := range quiet {
		asked += p.askedCount()
	}
	t.Logf("quiet network at 10: CatchUpTo(10) + 3 ticks -> peers asked %d times, applied head %d, canonical %d",
		asked, applied.appliedNumber(), chain.CurrentBlock().Number64().Uint64())
	// DOCUMENTS A GAP (reachable only where the canonical head can pass an
	// unexecuted block, i.e. non-QMDB HotStuff chains): with CurrentBlock at
	// 10 nothing asks for 9. CatchUpTo returns early (target <= CurrentBlock)
	// and the tick sees no peer above 10. The hole stays open until a peer
	// advertises, or a CommitQC names, a height above 10 (case 2).
	if asked != 0 || applied.appliedNumber() != 8 {
		t.Fatalf("behaviour changed: asked=%d applied=%d (was 0, 8)", asked, applied.appliedNumber())
	}

	// Case 2: the network moves on to 20.
	for i := 0; i < 3; i++ {
		net.addPeer(20, harnessHonest, all...)
	}
	net.svc.CatchUpTo(20)
	for round := 0; round < 3; round++ {
		net.svc.CatchUp()
	}
	var ranges [][2]uint64
	for _, p := range net.peers {
		p.mu.Lock()
		ranges = append(ranges, p.ranges...)
		p.mu.Unlock()
	}
	below := false
	for _, r := range ranges {
		if r[0] <= 9 {
			below = true
		}
	}
	t.Logf("network at 20: CatchUpTo(20) + 3 ticks -> ranges asked %v; any range covering 9: %v; applied head %d",
		ranges, below, applied.appliedNumber())
	// Recovers: range catch-up starts AT CurrentBlock (10), lands on an
	// unknown ancestor, steps the start back (attempt 1 from 9) and imports
	// the hole with everything above it. The early return only matters
	// while no peer advertises, and no CommitQC names, a height above the
	// canonical head.
	if !below || applied.appliedNumber() != 20 {
		t.Fatalf("behaviour changed: range covering the hole=%v applied=%d (was true, 20)", below, applied.appliedNumber())
	}
}

// A deeper hole (canonical 10, applied 3): how many catch-up rounds (8 s
// ticks or CommitQC targets) the step-back needs before the hole is filled.
func TestLivenessCatchUpDeepHoleBelowCanonical(t *testing.T) {
	all := harnessBase(20)
	applied := newHarnessChain(all[:4]...) // applied through 3
	chain := &ltCanonAhead{harnessChain: applied, canon: all[10]}
	net := newHarnessNet(t, applied)
	net.svc.cfg.chain = chain
	for i := 0; i < 3; i++ {
		net.addPeer(20, harnessHonest, all...)
	}
	rounds := 0
	for ; rounds < 20 && applied.appliedNumber() < 20; rounds++ {
		net.svc.CatchUp()
	}
	var ranges [][2]uint64
	for _, p := range net.peers {
		p.mu.Lock()
		ranges = append(ranges, p.ranges...)
		p.mu.Unlock()
	}
	t.Logf("hole 4..10 below canonical 10, peers at 20: applied %d after %d catch-up rounds; ranges asked %v",
		applied.appliedNumber(), rounds, ranges)
	if applied.appliedNumber() != 20 {
		t.Fatalf("deep hole not filled after %d rounds (applied %d)", rounds, applied.appliedNumber())
	}
}
