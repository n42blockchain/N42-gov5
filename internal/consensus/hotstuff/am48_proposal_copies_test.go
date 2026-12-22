package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// Follow-up to AM48 step 2 (n42-52, D1/D2): copies of one signed Proposal
// differ only in the unsigned justify. Per (view, block) up to four
// verified justifies are kept, the highest justify views; Round 1 votes
// with the one the block's parent matches; a swap happens only before any
// Round-1 vote and the full vote rule runs at cast time.

func pcFollowerBelow(t *testing.T, setup *testSetup, atLeast ViewNumber) (*ConsensusEngine, chan EngineOutput, ViewNumber) {
	t.Helper()
	v := atLeast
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
	return e, out, v
}

// D1 probe: 32 copies of the leader's Proposal(v) with different valid old
// justifies before the genuine one and one after, all while the node is in
// v-1. The genuine copy is still buffered and voted on entering v.
func TestAM48_ProposalCopiesCannotEvictGenuine(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, v := pcFollowerBelow(t, setup, 40)
	blk, parent := types.Hash{0xd1}, types.Hash{0xd2}
	leader := int(LeaderForView(v, setup.vs))
	genuine := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-1, parent), leader)
	stale := func(i int) *Proposal {
		c := *genuine
		c.JustifyQC = p1VoteQC(t, setup, p1TestIdentity, v-2-ViewNumber(i), types.Hash{0xd3, byte(i)})
		return &c
	}
	var msgs []*Proposal
	for i := 0; i < MaxFutureMessagesPerSender; i++ {
		msgs = append(msgs, stale(i))
	}
	msgs = append(msgs, genuine, stale(MaxFutureMessagesPerSender))
	for _, p := range msgs {
		if err := p1Deliver(e, MsgProposal, p); err != nil {
			t.Fatal(err)
		}
	}
	e.mu.Lock()
	err := e.advanceToView(v)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	p1Executed(t, e, blk, parent)
	p1Event(t, e, EventBlockChecked, blk, parent)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("votes for the genuine proposal after %d stale copies: %d, want 1", MaxFutureMessagesPerSender+1, n)
	}
}

// D1: a future Proposal whose justify is below the lock is not buffered.
func TestAM48_FutureProposalJustifyBelowLockDropped(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _, v := pcFollowerBelow(t, setup, 10)
	lock := p1VoteQC(t, setup, p1TestIdentity, v-2, types.Hash{0xe1})
	e.mu.Lock()
	e.roundState.UpdateLockedQC(&lock)
	e.mu.Unlock()
	leader := int(LeaderForView(v, setup.vs))
	p := p1Proposal(setup, p1TestIdentity, v, types.Hash{0xe2}, p1VoteQC(t, setup, p1TestIdentity, v-3, types.Hash{0xe3}), leader)
	if err := p1Deliver(e, MsgProposal, p); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if n := len(e.futureMsgBuffer); n != 0 {
		t.Fatalf("buffered %d proposal(s) with a justify below the lock, want 0", n)
	}
}
