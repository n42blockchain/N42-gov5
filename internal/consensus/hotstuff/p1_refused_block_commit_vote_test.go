// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// A follower whose deferred proposal check refused a block (no
// EventBlockChecked: the sync service only notifies a pass) casts no Round-1
// vote for it. When the other members still form its PrepareQC, the refusal
// does not gate Round 2: the QC is held until the block imports and is
// durable (AM35), then the CommitVote is sent and the lock moves to it, as on
// n42-26 (commit vote after import).
func TestProfile1RefusedBlockStillCommitVotesAfterImport(t *testing.T) {
	setup := newTestSetup(t, 4)
	blk, parent := types.Hash{0xE1}, p1TestIdentity.GenesisHash
	e, ch := newP1Engine(t, setup, 0)
	if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, 1, blk, GenesisQC(), 1)); err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockHeaderKnown, blk, parent)
	if n := p1Votes(ch, MsgVote); n != 0 {
		t.Fatalf("refused block got %d prepare votes", n)
	}

	pqc := &PrepareQCMsg{View: 1, BlockHash: blk, QC: p1VoteQC(t, setup, p1TestIdentity, 1, blk)}
	if err := p1Deliver(e, MsgPrepareQC, pqc); err != nil {
		t.Fatal(err)
	}
	if n := p1Votes(ch, MsgCommitVote); n != 0 {
		t.Fatalf("commit vote before the block imported: %d", n)
	}
	e.mu.Lock()
	held := e.pendingCommitQC != nil && e.pendingCommitQC.BlockHash == blk
	lockBefore := e.roundState.LockedQC()
	e.mu.Unlock()
	if !held {
		t.Fatal("PrepareQC of the refused block was not held for its import")
	}
	if lockBefore != nil && lockBefore.BlockHash == blk {
		t.Fatal("lock moved to the block before the commit vote")
	}

	p1Event(t, e, EventBlockImported, blk, parent) // durable import
	if n := p1Votes(ch, MsgCommitVote); n != 1 {
		t.Fatalf("after the import: %d commit votes, want 1", n)
	}
	e.mu.Lock()
	lock := e.roundState.LockedQC()
	e.mu.Unlock()
	if lock == nil || lock.BlockHash != blk || lock.View != 1 {
		t.Fatalf("lock after the commit vote = %+v, want view 1 block %x", lock, blk[:2])
	}
	// The refusal still stands for Round 1.
	if n := p1Votes(ch, MsgVote); n != 0 {
		t.Fatalf("import released a prepare vote for the refused block: %d", n)
	}
}
