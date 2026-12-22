package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// D2: on the non-profile-1 immediate path (block already imported), a G3
// swap to an earlier copy's justify accepted while the lock was lower is
// re-checked by G4 at cast time: the lock has since moved to a block the
// proposal does not extend, so no vote.
func TestAM48_SwapOnImmediatePathRechecksG4(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out := newTestEngine(t, setup, 0)
	v := ViewNumber(8)
	for LeaderForView(v, setup.vs) == 0 {
		v++
	}
	e.mu.Lock()
	err := e.advanceToView(v)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	drainOutputs(out)
	blk, parent := types.Hash{0x71}, types.Hash{0x72}
	leader := ValidatorIndex(LeaderForView(v, setup.vs))
	e.mu.Lock()
	e.importedBlocks[blk] = true // imported, parent not reported yet
	sig := setup.keys[leader].Sign(e.proposalSigningMessage(v, blk)).Marshal()
	e.mu.Unlock()
	mk := func(qv ViewNumber, qb types.Hash) *Proposal {
		return &Proposal{View: v, BlockHash: blk, Proposer: leader, Signature: sig, JustifyQC: *buildRealQC(t, setup, qv, qb)}
	}
	third := mk(v-2, types.Hash{0x74})
	for _, p := range []*Proposal{mk(v-4, types.Hash{0x73}), mk(v-3, parent), third} {
		if err := p1Deliver(e, MsgProposal, p); err != nil {
			t.Fatal(err)
		}
	}
	if l := e.LockedQC().View; l != v-2 {
		t.Fatalf("lock %d, want %d", l, v-2)
	}
	e.mu.Lock()
	e.importedParents[blk] = parent
	e.mu.Unlock()
	drainOutputs(out)
	// A repeat swaps in the justify of view v-3 (the parent) on the
	// immediate path; the lock (v-2, another block) refuses it.
	if err := p1Deliver(e, MsgProposal, third); err != nil {
		t.Fatal(err)
	}
	outs := drainOutputs(out)
	if n := countOutputs(outs, OutputSendToValidator, MsgVote) + countOutputs(outs, OutputBroadcast, MsgVote); n != 0 {
		t.Fatalf("voted %d time(s) on a justify below a lock it does not extend", n)
	}
	e.mu.Lock()
	jb := e.pendingJustifyBlocks[v]
	e.mu.Unlock()
	if jb != parent {
		t.Fatalf("kept justify block %x, want the swapped-in parent %x", jb[:2], parent[:2])
	}
}
