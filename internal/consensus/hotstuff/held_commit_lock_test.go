// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// The commit vote waits for the header of a verified commit. Its PrepareQC is the lock all the
// same, and the Timeout of that view carries it.
func TestHeldCommitVoteRaisesTheLock(t *testing.T) {
	r := newWaitingRig(t)
	const v ViewNumber = 5000
	r.commit(types.Hash{0xCC}, 4000)
	q := r.a.prepareQC(v)
	r.a.e.mu.Lock()
	r.a.e.holdCommittedHeadCommit(&PrepareQCMsg{View: v, BlockHash: q.BlockHash, QC: q})
	err := r.a.e.sendTimeout(v, timeoutCauseTimer)
	r.a.e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if s := r.a.state(); s.Lock != v || s.View != v {
		t.Fatalf("lock %d in view %d", s.Lock, s.View)
	}
	var sent bool
	for _, o := range r.a.outs() {
		if o.Message == nil {
			continue
		}
		switch o.Message.Type {
		case MsgTimeout:
			sent = true
			if got := o.Message.Payload.(*TimeoutMessage).HighQC.View; got != v {
				t.Fatalf("the Timeout carries view %d", got)
			}
		case MsgCommitVote:
			t.Fatal("a commit vote left")
		}
	}
	if !sent {
		t.Fatal("no Timeout")
	}
}

// Nothing else changes for the held vote: it is not cast while it waits, and is cast once when
// the headers show the block on the commit.
func TestHeldCommitVoteIsCastOnceItsPlaceIsKnown(t *testing.T) {
	was := chRetryInterval
	chRetryInterval = time.Hour
	t.Cleanup(func() { chRetryInterval = was })
	const v ViewNumber = 5000
	idx := (aaNew(t, 0, v, 1).leader(v) + 1) % 4
	r := &waitingRig{t, aaNew(t, idx, v, 1), newFakeCommittedChain(p1TestIdentity.GenesisHash)}
	r.grow(0xA0, p1TestIdentity.GenesisHash, 1, 1)
	r.chain.commit(wcBlock(0xA0, 1))
	r.a.e.SetCommittedChain(r.chain)
	r.commit(wcBlock(0xA0, 2), 4000)
	q, parent := r.a.prepareQC(v), wcBlock(0xA0, 3) // the header of parent is missing
	p1Event(t, r.a.e, EventBlockHeaderKnown, q.BlockHash, parent)
	p1Event(t, r.a.e, EventBlockChecked, q.BlockHash, parent)
	_ = r.a.e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: q.BlockHash, ParentHash: parent, Executed: true})
	if err := p1Deliver(r.a.e, MsgPrepareQC, &PrepareQCMsg{View: v, BlockHash: q.BlockHash, QC: q}); err != nil {
		t.Fatal(err)
	}
	if n := r.a.signed(MsgCommitVote); n != 0 || r.a.state().Lock != v {
		t.Fatalf("while it waits: %d commit votes, lock %d", n, r.a.state().Lock)
	}
	r.grow(0xA0, wcBlock(0xA0, 1), 2, 3)
	for range 2 {
		r.a.e.RecheckCommittedHeadWaits()
	}
	if n := r.a.signed(MsgCommitVote); n != 1 {
		t.Fatalf("its place is known: %d commit votes", n)
	}
}
