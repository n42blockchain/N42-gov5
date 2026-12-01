// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// v1.3.1 G4: a held Round-1 vote re-runs the safety rule against the
// CURRENT lock when it is cast. A lock adopted after the proposal arrived
// (here a late Decide's CommitQC above the justify) drops the vote.
func TestV131HeldPrepareVoteRechecksLock(t *testing.T) {
	for _, moved := range []bool{false, true} {
		setup := newTestSetup(t, 4)
		e, out, v := v131FollowerAt(t, setup, 4)
		blk, parent := types.Hash{0x91}, types.Hash{0x92}
		leader := int(LeaderForView(v, setup.vs))
		p := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-3, parent), leader)
		if err := p1Deliver(e, MsgProposal, p); err != nil {
			t.Fatal(err)
		}
		if moved {
			// A late Decide moves the lock to view v-2, above the justify (v-3).
			other := types.Hash{0x93}
			d := &Decide{View: v - 2, BlockHash: other, CommitQC: p1CommitQC(t, setup, p1TestIdentity, v-2, other)}
			if err := p1Deliver(e, MsgDecide, d); err != nil {
				t.Fatal(err)
			}
			if e.LockedQC().View != v-2 {
				t.Fatalf("lock view %d, want %d", e.LockedQC().View, v-2)
			}
		}
		p1Event(t, e, EventBlockImported, parent, types.Hash{})
		p1Executed(t, e, blk, parent) // executed locally
		p1Event(t, e, EventBlockChecked, blk, parent)
		want := 1
		if moved {
			want = 0
		}
		if n := p1Votes(out, MsgVote); n != want {
			t.Fatalf("lock moved=%v: %d prepare votes, want %d", moved, n, want)
		}
	}
}
