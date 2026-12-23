package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// F2 (review of d5887d374..702c7aff): TxRootHash is not covered by the
// proposer's signature. Copies with a bad root must neither shut out the
// genuine copy nor change what happens to its block: the engine does not read it.

func f2Imported(t *testing.T, e *ConsensusEngine, blk, parent, root types.Hash) error {
	t.Helper()
	return e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: blk, ParentHash: parent, TxRootHash: root})
}

// Future view: four copies with the genuine justify, a bad root and
// varied PrepareQCs arrive first; the genuine copy (true root, no
// PrepareQC, the lowest-ranked) still enters, the block imports without a
// DA failure and is voted.
func TestAM48_FutureBufferBadRootCopiesKeepGenuine(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, v := pcFollowerBelow(t, setup, 10)
	blk, parent := types.Hash{0x81}, types.Hash{0x82}
	good, bad := types.Hash{0x83}, types.Hash{0x84}
	leader := int(LeaderForView(v, setup.vs))
	genuine := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-1, parent), leader)
	genuine.TxRootHash = good
	for i := 0; i < maxFutureProposalCopies; i++ {
		c := *genuine
		c.TxRootHash = bad
		if i > 0 {
			q := p1VoteQC(t, setup, p1TestIdentity, v-1-ViewNumber(i), types.Hash{0x85, byte(i)})
			c.PrepareQC = &q
		}
		if err := p1Deliver(e, MsgProposal, &c); err != nil {
			t.Fatal(err)
		}
	}
	if err := p1Deliver(e, MsgProposal, genuine); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	err := e.advanceToView(v)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: blk, ParentHash: parent,
		TxRootHash: good, PrePersist: true, Executed: true}); err != nil {
		t.Fatalf("executed notice: %v", err)
	}
	if err := f2Imported(t, e, blk, parent, good); err != nil {
		t.Fatalf("genuine block failed at import after bad-root copies: %v", err)
	}
	p1Event(t, e, EventBlockChecked, blk, parent)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("votes for the genuine proposal after bad-root copies: %d, want 1", n)
	}
}

// Current view: a copy with a bad root after the genuine one cancels the
// DA expectation instead of replacing it.
func TestAM48_BadRootCopyAfterGenuineNoDAFailure(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _, v := v131FollowerAt(t, setup, 3)
	blk, parent := types.Hash{0x91}, types.Hash{0x92}
	good := types.Hash{0x93}
	leader := int(LeaderForView(v, setup.vs))
	genuine := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-1, parent), leader)
	genuine.TxRootHash = good
	bad := *genuine
	bad.TxRootHash = types.Hash{0x94}
	for _, p := range []*Proposal{genuine, &bad} {
		if err := p1Deliver(e, MsgProposal, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := f2Imported(t, e, blk, parent, good); err != nil {
		t.Fatalf("genuine block failed at import after a bad-root copy: %v", err)
	}
}

// Variant preference by certificates: a full group keeps the copies with
// the highest justify views; a copy ranking below all of them is dropped
// and one ranking above evicts the lowest.
func TestAM48_FutureProposalCopiesKeepHighestJustify(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _, v := pcFollowerBelow(t, setup, 20)
	blk := types.Hash{0xa5}
	leader := int(LeaderForView(v, setup.vs))
	send := func(jv ViewNumber) {
		t.Helper()
		p := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, jv, types.Hash{0xa6, byte(jv)}), leader)
		if err := p1Deliver(e, MsgProposal, p); err != nil {
			t.Fatal(err)
		}
	}
	for _, jv := range []ViewNumber{v - 5, v - 4, v - 3, v - 2, v - 1, v - 9} {
		send(jv)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	got := map[ViewNumber]bool{}
	for _, fm := range e.futureMsgBuffer {
		got[fm.msg.Payload.(*Proposal).JustifyQC.View] = true
	}
	want := []ViewNumber{v - 4, v - 3, v - 2, v - 1}
	if len(got) != len(want) {
		t.Fatalf("kept justify views %v, want %v", got, want)
	}
	for _, w := range want {
		if !got[w] {
			t.Fatalf("kept justify views %v, want %v", got, want)
		}
	}
}

// The reviewer's probe (review of d5887d374..ac34ac4a, B1): the genuine
// copy (no PrepareQC, as the leader's own copy usually is) arrives first,
// then four copies with the genuine justify, one bad root and different
// valid PrepareQCs. The genuine root's last copy is never evicted; the
// block imports without a DA failure and is voted.
func TestAM48_FutureBufferGenuineFirstThenBadRootCopies(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, v := pcFollowerBelow(t, setup, 10)
	blk, parent := types.Hash{0x81}, types.Hash{0x82}
	good, bad := types.Hash{0x83}, types.Hash{0x84}
	leader := int(LeaderForView(v, setup.vs))
	genuine := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-1, parent), leader)
	genuine.TxRootHash = good
	if err := p1Deliver(e, MsgProposal, genuine); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxFutureProposalCopies; i++ {
		c := *genuine
		c.TxRootHash = bad
		q := p1VoteQC(t, setup, p1TestIdentity, v-1-ViewNumber(i), types.Hash{0x85, byte(i)})
		c.PrepareQC = &q
		if err := p1Deliver(e, MsgProposal, &c); err != nil {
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
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: blk, ParentHash: parent,
		TxRootHash: good, PrePersist: true, Executed: true}); err != nil {
		t.Fatalf("executed notice: %v", err)
	}
	if err := f2Imported(t, e, blk, parent, good); err != nil {
		t.Fatalf("genuine block failed at import: %v", err)
	}
	p1Event(t, e, EventBlockChecked, blk, parent)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("votes: %d, want 1", n)
	}
}

// PrepareQC ranks copies only within one root: the genuine copy (no
// PrepareQC) is not evicted for a copy of another root with a PrepareQC.
func TestAM48_FutureProposalCopyNilPrepareNotOutrankedAcrossRoots(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _, v := pcFollowerBelow(t, setup, 10)
	blk, parent := types.Hash{0xb1}, types.Hash{0xb2}
	good, bad := types.Hash{0xb3}, types.Hash{0xb4}
	leader := int(LeaderForView(v, setup.vs))
	genuine := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-1, parent), leader)
	genuine.TxRootHash = good
	copyWith := func(root types.Hash, i int) *Proposal {
		c := *genuine
		c.TxRootHash = root
		q := p1VoteQC(t, setup, p1TestIdentity, v-1-ViewNumber(i), types.Hash{0xb5, byte(i)})
		c.PrepareQC = &q
		return &c
	}
	for _, p := range []*Proposal{genuine, copyWith(good, 1), copyWith(bad, 2), copyWith(bad, 3), copyWith(bad, 4)} {
		if err := p1Deliver(e, MsgProposal, p); err != nil {
			t.Fatal(err)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, fm := range e.futureMsgBuffer {
		if p := fm.msg.Payload.(*Proposal); p.TxRootHash == good && p.PrepareQC == nil {
			return
		}
	}
	t.Fatal("the genuine copy was evicted for a copy of another root")
}

// The transaction root beside a proposal is not read: one vote and a good
// import notice with any roots in any order, also between the executed and the
// durable notice.
func TestTxRootBesideProposalNotRead(t *testing.T) {
	good, bad := types.Hash{0x83}, types.Hash{0x84}
	for name, roots := range map[string][]types.Hash{
		"genuine only": {good}, "changed only": {bad}, "changed first": {bad, good},
		"changed last": {good, bad}, "both sides": {bad, good, bad},
	} {
		t.Run(name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			e, out, v := v131FollowerAt(t, setup, 3)
			blk, parent := types.Hash{0x81}, types.Hash{0x82}
			genuine := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-1, parent), int(LeaderForView(v, setup.vs)))
			send := func(root types.Hash) {
				c := *genuine
				c.TxRootHash = root
				if err := p1Deliver(e, MsgProposal, &c); err != nil {
					t.Fatal(err)
				}
			}
			p1Event(t, e, EventBlockImported, parent, types.Hash{})
			for _, root := range roots {
				send(root)
			}
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: blk, ParentHash: parent,
				TxRootHash: good, PrePersist: true, Executed: true}); err != nil {
				t.Fatalf("executed notice: %v", err)
			}
			send(bad)
			if err := f2Imported(t, e, blk, parent, good); err != nil {
				t.Fatalf("durable notice: %v", err)
			}
			p1Event(t, e, EventBlockChecked, blk, parent)
			if n := p1Votes(out, MsgVote); n != 1 {
				t.Fatalf("%d votes, want 1", n)
			}
		})
	}
}
