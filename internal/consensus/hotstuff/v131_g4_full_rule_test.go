// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// v1.3.1c (AM44 item 3): the cast-time re-check of a held Round-1 vote is
// the paper's full voting rule -- justify.view >= lock.view OR the block
// extends the lock block, by hash links only.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// v131G4Pending delivers view v's proposal of block (justified by
// QC(justifyView, parent)) to follower validator 0 at view >= atLeast.
func v131G4Pending(t *testing.T, setup *testSetup, atLeast ViewNumber, block, parent types.Hash, justifyView func(ViewNumber) ViewNumber) (*ConsensusEngine, chan EngineOutput, ViewNumber) {
	t.Helper()
	e, out, v := v131FollowerAt(t, setup, atLeast)
	p := p1Proposal(setup, p1TestIdentity, v, block, p1VoteQC(t, setup, p1TestIdentity, justifyView(v), parent), int(LeaderForView(v, setup.vs)))
	if err := p1Deliver(e, MsgProposal, p); err != nil {
		t.Fatal(err)
	}
	drainOutputs(out)
	return e, out, v
}

// v131MoveLock raises the lock to qc through a current-view Timeout from
// validator sender carrying it as its high QC (AM38 item 1).
func v131MoveLock(t *testing.T, setup *testSetup, e *ConsensusEngine, sender int, qc QuorumCertificate) {
	t.Helper()
	_ = am38Deliver(t, e, am38Timeout(setup, e, e.CurrentView(), sender, qc))
	if l := e.LockedQC(); l.View != qc.View || l.BlockHash != qc.BlockHash {
		t.Fatalf("lock not moved: view %d", l.View)
	}
}

// The round2_gate shape (V6 vector): the block's own PrepareQC reaches the
// lock before the deferred Round-1 vote. The block trivially extends the
// lock block (it IS the lock block), so the vote is still cast, once.
func TestV131G4LockOnVotedBlockStillVotes(t *testing.T) {
	setup := newTestSetup(t, 4)
	blk, parent := types.Hash{0xC1}, types.Hash{0xC0}
	e, out, v := v131G4Pending(t, setup, 4, blk, parent, func(v ViewNumber) ViewNumber { return v - 2 })
	v131MoveLock(t, setup, e, 2, p1VoteQC(t, setup, p1TestIdentity, v, blk))
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	p1Event(t, e, EventBlockChecked, blk, parent)
	p1Executed(t, e, blk, parent)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("prepare votes %d, want 1", n)
	}
}

// A PrepareQC for the voted block itself arrives before the import (and
// before the check); the deferred vote is still cast, exactly once.
func TestV131G4PrepareQCBeforeImportStillVotesOnce(t *testing.T) {
	setup := newTestSetup(t, 4)
	blk, parent := types.Hash{0xC2}, types.Hash{0xC0}
	e, out, v := v131G4Pending(t, setup, 4, blk, parent, func(v ViewNumber) ViewNumber { return v - 2 })
	pqc := &PrepareQCMsg{View: v, BlockHash: blk, QC: p1VoteQC(t, setup, p1TestIdentity, v, blk)}
	if err := p1Deliver(e, MsgPrepareQC, pqc); err != nil {
		t.Fatal(err)
	}
	v131MoveLock(t, setup, e, 3, pqc.QC) // as a peer's timeout would spread it
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	p1Event(t, e, EventBlockChecked, blk, parent)
	p1Executed(t, e, blk, parent) // executed locally: the vote
	p1Event(t, e, EventBlockChecked, blk, parent)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("prepare votes %d, want 1", n)
	}
}

// The lock moved to an ANCESTOR of the justify block at a view above the
// justify (hash-linked through importedParents): the block extends it, vote.
func TestV131G4LockOnAncestorStillVotes(t *testing.T) {
	setup := newTestSetup(t, 4)
	blk, parent, grand := types.Hash{0xC3}, types.Hash{0xC0}, types.Hash{0xCF}
	e, out, v := v131G4Pending(t, setup, 5, blk, parent, func(v ViewNumber) ViewNumber { return v - 3 })
	p1Event(t, e, EventBlockImported, parent, grand)
	v131MoveLock(t, setup, e, 2, p1VoteQC(t, setup, p1TestIdentity, v-2, grand))
	p1Executed(t, e, blk, parent) // executed locally
	p1Event(t, e, EventBlockChecked, blk, parent)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("prepare votes %d, want 1", n)
	}
}

// The lock moved to a CONFLICTING block above the justify: dropped.
func TestV131G4LockOnConflictingBlockDrops(t *testing.T) {
	setup := newTestSetup(t, 4)
	blk, parent, grand, other := types.Hash{0xC4}, types.Hash{0xC0}, types.Hash{0xCF}, types.Hash{0xCE}
	e, out, v := v131G4Pending(t, setup, 5, blk, parent, func(v ViewNumber) ViewNumber { return v - 3 })
	p1Event(t, e, EventBlockImported, parent, grand) // ancestry known, other not on it
	v131MoveLock(t, setup, e, 2, p1VoteQC(t, setup, p1TestIdentity, v-2, other))
	p1Executed(t, e, blk, parent) // executed locally
	p1Event(t, e, EventBlockChecked, blk, parent)
	if n := p1Votes(out, MsgVote); n != 0 {
		t.Fatalf("prepare votes %d, want 0", n)
	}
}

// Ancestry unknown (the justify block's parent is not recorded) and the
// justify below the lock: refused, never defaulted to a vote.
func TestV131G4UnknownAncestryBelowLockRefuses(t *testing.T) {
	setup := newTestSetup(t, 4)
	blk, parent, other := types.Hash{0xC5}, types.Hash{0xC0}, types.Hash{0xCD}
	e, out, v := v131G4Pending(t, setup, 5, blk, parent, func(v ViewNumber) ViewNumber { return v - 3 })
	p1Event(t, e, EventBlockImported, parent, types.Hash{}) // parent of the justify block unknown
	v131MoveLock(t, setup, e, 2, p1VoteQC(t, setup, p1TestIdentity, v-2, other))
	p1Executed(t, e, blk, parent) // executed locally
	p1Event(t, e, EventBlockChecked, blk, parent)
	if n := p1Votes(out, MsgVote); n != 0 {
		t.Fatalf("prepare votes %d, want 0", n)
	}
	e.mu.Lock()
	safe := e.deferredVoteSafe(v)
	e.mu.Unlock()
	if safe {
		t.Fatal("deferredVoteSafe passed with unknown ancestry and the justify below the lock")
	}
}
