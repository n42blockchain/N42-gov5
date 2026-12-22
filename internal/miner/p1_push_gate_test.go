// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/params"
)

// pushGateEngine refuses the push of the listed blocks (profile 1: the
// member may not vote in their view).
type pushGateEngine struct {
	am38GateEngine
	refused  map[types.Hash]bool
	reserved []types.Hash // blocks the push gate was asked to reserve
	noPush   bool         // the push gate refuses everything
}

func (e *pushGateEngine) SealedBlockRefused(h block.IHeader) bool { return e.refused[h.Hash()] }

func (e *pushGateEngine) SealedPushRefused(h block.IHeader) bool {
	e.reserved = append(e.reserved, h.Hash())
	return e.noPush
}

// A sealed block whose view this member may not vote in is neither pushed
// nor proposed, and no other block is re-proposed in its place.
func TestSealedPushRefusedDropsBlock(t *testing.T) {
	w, base, kept, fresh := am38TwoSiblings(t)
	eng := &pushGateEngine{am38GateEngine: *base, refused: map[types.Hash]bool{fresh.Hash(): true}}
	w.engine = eng
	w.handleSealed(fresh)
	if len(eng.proposed) != 0 {
		t.Fatalf("proposed %x for a refused view", eng.proposed)
	}
	if got := w.firstSealedOnParent(fresh.ParentHash()); got == nil || got.Hash() != kept.Hash() {
		t.Fatal("a refused block changed the parent's candidate")
	}
	// Control: the gate letting it through re-proposes as before.
	eng.refused = nil
	w.handleSealed(fresh)
	if len(eng.proposed) != 1 {
		t.Fatalf("proposed %d blocks with the gate open, want 1", len(eng.proposed))
	}
}

// reproposalGateEngine also implements the kept-sibling gate: it records the
// (suppressed, kept) pairs it is asked about and refuses when told to.
type reproposalGateEngine struct {
	pushGateEngine
	refuseReproposal bool
	asked            [][2]types.Hash
}

func (e *reproposalGateEngine) ReproposalPushRefused(sealed block.IHeader, kept types.Hash) bool {
	e.asked = append(e.asked, [2]types.Hash{sealed.Hash(), kept})
	return e.refuseReproposal
}

// The kept-sibling path reserves the view for the kept block only, before
// re-pushing it; a refusal re-pushes and proposes nothing.
func TestKeptSiblingReproposalPassesReservationGate(t *testing.T) {
	w, base, kept, fresh := am38TwoSiblings(t)
	eng := &reproposalGateEngine{pushGateEngine: pushGateEngine{am38GateEngine: *base}, refuseReproposal: true}
	w.engine = eng
	w.handleSealed(fresh)
	if len(eng.asked) != 1 || eng.asked[0] != [2]types.Hash{fresh.Hash(), kept.Hash()} {
		t.Fatalf("gate asked %x, want once for (fresh %x, kept %x)", eng.asked, fresh.Hash(), kept.Hash())
	}
	if len(eng.proposed) != 0 {
		t.Fatalf("proposed %x after the reservation was refused", eng.proposed)
	}
	if got := w.firstSealedOnParent(fresh.ParentHash()); got == nil || got.Hash() != kept.Hash() {
		t.Fatal("a refused reservation changed the parent's candidate")
	}
	eng.refuseReproposal = false
	w.handleSealed(fresh)
	if len(eng.proposed) != 1 || eng.proposed[0] != kept.Hash() {
		t.Fatalf("proposed %x with the gate open, want only the kept block %x", eng.proposed, kept.Hash())
	}
	if len(eng.reserved) != 0 {
		t.Fatalf("the dropped block was reserved: %x", eng.reserved)
	}
}

// A block that is the only candidate for its parent is reserved exactly once
// before it leaves; when the reservation fails it does not become the
// parent's candidate and is not proposed.
func TestSoleCandidateIsReservedBeforeItLeaves(t *testing.T) {
	w, base, _, fresh := am38TwoSiblings(t)
	w.mu.Lock()
	delete(w.sealedOnParent, fresh.ParentHash())
	w.mu.Unlock()
	eng := &pushGateEngine{am38GateEngine: *base, noPush: true}
	w.engine = eng
	w.handleSealed(fresh)
	if len(eng.reserved) != 1 || eng.reserved[0] != fresh.Hash() {
		t.Fatalf("reserved %x, want once %x", eng.reserved, fresh.Hash())
	}
	if len(eng.proposed) != 0 || w.firstSealedOnParent(fresh.ParentHash()) != nil {
		t.Fatal("a block without a reservation was released")
	}
}

// The gates are found by type assertion: a renamed method would switch one
// off without a word.
var (
	_ sealedBlockGate    = (*hotstuff.HotStuff)(nil)
	_ sealedPushGate     = (*hotstuff.HotStuff)(nil)
	_ reproposalPushGate = (*hotstuff.HotStuff)(nil)
	_ reproposalGate     = (*hotstuff.HotStuff)(nil)
)

// leaderDrivenGateEngine is pushGateEngine with HotStuff's sealing type.
type leaderDrivenGateEngine struct{ pushGateEngine }

func (*leaderDrivenGateEngine) Type() params.ConsensusType { return params.HotStuffConsensus }

// A rebuild that equals a block already in the chain is reserved before it is
// pushed and proposed again, and stays here when the reservation fails.
func TestHasBlockReproposalIsReserved(t *testing.T) {
	w, base, _, _ := am38TwoSiblings(t)
	held := w.chain.CurrentBlock()
	eng := &leaderDrivenGateEngine{pushGateEngine{am38GateEngine: *base, noPush: true}}
	w.engine = eng
	if usesTimerDrivenSealing(eng) || !w.chain.HasBlock(held.Hash(), held.Number64().Uint64()) {
		t.Fatal("test premise: want a leader-driven engine and a block the chain holds")
	}
	w.handleSealed(held)
	if len(eng.reserved) != 1 || eng.reserved[0] != held.Hash() || len(eng.proposed) != 0 {
		t.Fatalf("refused: reserved %x, proposed %x", eng.reserved, eng.proposed)
	}
	eng.noPush = false
	w.handleSealed(held)
	if len(eng.reserved) != 2 || len(eng.proposed) != 1 || eng.proposed[0] != held.Hash() {
		t.Fatalf("allowed: reserved %x, proposed %x", eng.reserved, eng.proposed)
	}
}
