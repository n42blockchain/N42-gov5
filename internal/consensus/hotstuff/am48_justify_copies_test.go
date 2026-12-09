package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// AM48 step 2, second review, finding 1: copies of the leader's signed
// Proposal relayed with another justify (unsigned) must not stop the node
// from voting for the genuine proposal.

// Current view: a copy with a valid but stale justify arrives first and is
// kept by G3; the genuine copy's justify (the block's parent) replaces it
// once the parent is known, and the node votes.
func TestAM48_StaleJustifyCopyFirstGenuineStillVoted(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, v := v131FollowerAt(t, setup, 3)
	blk, parent, other := types.Hash{0xa1}, types.Hash{0xa2}, types.Hash{0xa3}
	leader := int(LeaderForView(v, setup.vs))
	genuine := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-1, parent), leader)
	stale := *genuine
	stale.JustifyQC = p1VoteQC(t, setup, p1TestIdentity, v-2, other)
	if err := p1Deliver(e, MsgProposal, &stale); err != nil {
		t.Fatal(err)
	}
	if err := p1Deliver(e, MsgProposal, genuine); err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	p1Executed(t, e, blk, parent)
	p1Event(t, e, EventBlockChecked, blk, parent)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("votes for the genuine proposal after a stale-justify copy: %d, want 1", n)
	}
}

// Future view: two copies with a garbage JustifyQC (same justify view and
// block as the genuine one, bad aggregate) and two with a valid stale
// justify arrive while the node is still in v-1; the genuine copy is still
// buffered, replayed on entering v and voted.
func TestAM48_FutureBufferBadAndStaleJustifyCopiesFirstGenuineVoted(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := ViewNumber(4)
	for LeaderForView(v, setup.vs) == 0 {
		v++
	}
	e, out := newP1Engine(t, setup, 0)
	e.mu.Lock()
	err := e.advanceToView(v - 1)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	drainOutputs(out)
	blk, parent := types.Hash{0xb1}, types.Hash{0xb2}
	leader := int(LeaderForView(v, setup.vs))
	genuine := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-1, parent), leader)
	var copies []*Proposal
	for i := byte(0); i < 2; i++ {
		bad := *genuine
		bad.JustifyQC = genuine.JustifyQC
		bad.JustifyQC.AggregateSignature = append([]byte(nil), genuine.JustifyQC.AggregateSignature...)
		bad.JustifyQC.AggregateSignature[len(bad.JustifyQC.AggregateSignature)-1] ^= 1 + i
		copies = append(copies, &bad)
	}
	for i := byte(0); i < 2; i++ {
		stale := *genuine
		stale.JustifyQC = p1VoteQC(t, setup, p1TestIdentity, v-2-ViewNumber(i), types.Hash{0xc0, i})
		copies = append(copies, &stale)
	}
	copies = append(copies, genuine)
	for _, p := range copies {
		if err := p1Deliver(e, MsgProposal, p); err != nil {
			t.Fatal(err)
		}
	}
	e.mu.Lock()
	err = e.advanceToView(v)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	p1Executed(t, e, blk, parent)
	p1Event(t, e, EventBlockChecked, blk, parent)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("votes for the genuine proposal after bad and stale copies: %d, want 1", n)
	}
}
