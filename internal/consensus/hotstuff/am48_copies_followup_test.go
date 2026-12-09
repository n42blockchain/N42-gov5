package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// n42-52 second review of the proposal copies, N1: with every root held
// once, the copy with the LOWEST justify view is the one evicted for a
// newcomer with a higher justify view; the higher justifies stay.
func TestAM48_CopiesSingleRootsEvictLowestJustify(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _, v := pcFollowerBelow(t, setup, 20)
	blk := types.Hash{0xc1}
	leader := int(LeaderForView(v, setup.vs))
	for i, jv := range []ViewNumber{v - 5, v - 4, v - 3, v - 2, v - 1} {
		p := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, jv, types.Hash{0xc2, byte(jv)}), leader)
		p.TxRootHash = types.Hash{0xc3, byte(i)} // one root per copy
		if err := p1Deliver(e, MsgProposal, p); err != nil {
			t.Fatal(err)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	got := map[ViewNumber]bool{}
	for _, fm := range e.futureMsgBuffer {
		got[fm.msg.Payload.(*Proposal).JustifyQC.View] = true
	}
	for _, w := range []ViewNumber{v - 4, v - 3, v - 2, v - 1} {
		if !got[w] || got[v-5] {
			t.Fatalf("kept justify views %v, want v-4..v-1 (the lowest, v-5, evicted)", got)
		}
	}
}

// Cost: a copy of a buffered verified Proposal that differs only in
// unsigned fields (here TxRootHash) carries the same signature bytes and
// skips the proposer pairing.
func TestAM48_FutureProposalCopySkipsProposerPairing(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _, v := pcFollowerBelow(t, setup, 10)
	blk := types.Hash{0xd1}
	leader := int(LeaderForView(v, setup.vs))
	p := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-1, types.Hash{0xd2}), leader)
	if err := p1Deliver(e, MsgProposal, p); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		c := *p
		c.TxRootHash = types.Hash{0xd3, byte(i)}
		if err := p1Deliver(e, MsgProposal, &c); err != nil {
			t.Fatal(err)
		}
	}
	// A forged signature on the same (view, proposer, block) is not
	// matched and still fails the pairing.
	f := *p
	f.TxRootHash = types.Hash{0xd4}
	f.Signature = append([]byte(nil), p.Signature...)
	f.Signature[len(f.Signature)-1] ^= 1
	if err := p1Deliver(e, MsgProposal, &f); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.futureSigSkips != 3 {
		t.Fatalf("proposer pairings skipped %d times, want 3", e.futureSigSkips)
	}
	if n := len(e.futureMsgBuffer); n != 4 {
		t.Fatalf("buffered %d copies, want 4 (the forged signature dropped)", n)
	}
}
