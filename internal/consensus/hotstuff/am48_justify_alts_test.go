package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// Two stale alternatives kept before the genuine copy arrives last: the
// swap takes the alternative whose block is the parent, not the first one.
func TestAM48_TwoStaleAlternativesGenuineLastVoted(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, v := v131FollowerAt(t, setup, 5)
	blk, parent := types.Hash{0xf1}, types.Hash{0xf2}
	leader := int(LeaderForView(v, setup.vs))
	genuine := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-1, parent), leader)
	s1, s2 := *genuine, *genuine
	s1.JustifyQC = p1VoteQC(t, setup, p1TestIdentity, v-3, types.Hash{0xf3})
	s2.JustifyQC = p1VoteQC(t, setup, p1TestIdentity, v-2, types.Hash{0xf4})
	for _, p := range []*Proposal{&s1, &s2, genuine} {
		if err := p1Deliver(e, MsgProposal, p); err != nil {
			t.Fatal(err)
		}
	}
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	p1Executed(t, e, blk, parent)
	p1Event(t, e, EventBlockChecked, blk, parent)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("votes after two stale alternatives: %d, want 1", n)
	}
}
