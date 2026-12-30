// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// pushGateEngine refuses the push of the listed blocks (profile 1: the
// member may not vote in their view).
type pushGateEngine struct {
	am38GateEngine
	refused map[types.Hash]bool
}

func (e *pushGateEngine) SealedPushRefused(h block.IHeader) bool { return e.refused[h.Hash()] }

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

// The kept-sibling path asks the engine to move the view reservation from
// the suppressed block to the kept one before re-pushing the kept block.
// A refused move must not cost the view: the fresh block, which still holds
// the reservation, becomes the parent's candidate and is proposed (L1a y17:
// node 0 proposed nothing in views 1156-1166, each a view timeout, because
// the journal refused every move).
func TestKeptSiblingReproposalPassesReservationGate(t *testing.T) {
	w, base, kept, fresh := am38TwoSiblings(t)
	eng := &reproposalGateEngine{pushGateEngine: pushGateEngine{am38GateEngine: *base}, refuseReproposal: true}
	w.engine = eng
	w.handleSealed(fresh)
	if len(eng.asked) != 1 || eng.asked[0] != [2]types.Hash{fresh.Hash(), kept.Hash()} {
		t.Fatalf("gate asked %x, want once for (fresh %x, kept %x)", eng.asked, fresh.Hash(), kept.Hash())
	}
	if len(eng.proposed) != 1 || eng.proposed[0] != fresh.Hash() {
		t.Fatalf("proposed %x after the reservation move was refused, want only the fresh block %x", eng.proposed, fresh.Hash())
	}
	if got := w.firstSealedOnParent(fresh.ParentHash()); got == nil || got.Hash() != fresh.Hash() {
		t.Fatal("the fresh block did not become the parent's candidate")
	}
}

// Control: with the move allowed the kept block is re-proposed.
func TestKeptSiblingReproposalMoveAllowed(t *testing.T) {
	w, base, kept, fresh := am38TwoSiblings(t)
	eng := &reproposalGateEngine{pushGateEngine: pushGateEngine{am38GateEngine: *base}}
	w.engine = eng
	w.handleSealed(fresh)
	if len(eng.proposed) != 1 || eng.proposed[0] != kept.Hash() {
		t.Fatalf("proposed %x with the gate open, want only the kept block %x", eng.proposed, kept.Hash())
	}
}

// lateRefusalEngine refuses the move and, from then on, the push of the
// fresh block too (the member timed out in its view in between).
type lateRefusalEngine struct{ reproposalGateEngine }

func (e *lateRefusalEngine) ReproposalPushRefused(sealed block.IHeader, kept types.Hash) bool {
	e.refused = map[types.Hash]bool{sealed.Hash(): true}
	return e.reproposalGateEngine.ReproposalPushRefused(sealed, kept)
}

// A refused move falls back to the fresh block only while the push gate
// still lets it leave the node.
func TestKeptSiblingRefusedMoveFreshRefusedToo(t *testing.T) {
	w, base, kept, fresh := am38TwoSiblings(t)
	eng := &lateRefusalEngine{reproposalGateEngine{pushGateEngine: pushGateEngine{am38GateEngine: *base}, refuseReproposal: true}}
	w.engine = eng
	w.handleSealed(fresh)
	if len(eng.proposed) != 0 {
		t.Fatalf("proposed %x though neither block may leave the node", eng.proposed)
	}
	if got := w.firstSealedOnParent(fresh.ParentHash()); got == nil || got.Hash() != kept.Hash() {
		t.Fatal("a dropped block changed the parent's candidate")
	}
}

// siblingGateEngine is the convergence fixture (off profile 1) with the
// kept-sibling gate.
type siblingGateEngine struct {
	ownViewEngine
	refuseReproposal bool
	asked            int
}

func (e *siblingGateEngine) ReproposalPushRefused(block.IHeader, types.Hash) bool {
	e.asked++
	return e.refuseReproposal
}

// The lowest-hash sibling path re-proposes another block in the fresh
// block's view too, so it needs the same move (view 1158 of the run above:
// refused at propose, sealed_view_reserved). Refused, the fresh block is
// proposed; allowed, the lower-hash sibling.
func TestLowestSiblingReproposalPassesReservationGate(t *testing.T) {
	w, base, low, high := p1SiblingPair(t, false)
	eng := &siblingGateEngine{ownViewEngine: *base, refuseReproposal: true}
	w.engine = eng
	w.handleSealed(high)
	if eng.asked != 1 {
		t.Fatalf("gate asked %d times, want 1", eng.asked)
	}
	if len(eng.proposed) != 1 || eng.proposed[0] != high.Hash() {
		t.Fatalf("proposed %x after the move was refused, want the fresh block %x", eng.proposed, high.Hash())
	}

	w, base, low, high = p1SiblingPair(t, false)
	eng = &siblingGateEngine{ownViewEngine: *base}
	w.engine = eng
	w.handleSealed(high)
	if len(eng.proposed) != 1 || eng.proposed[0] != low.Hash() {
		t.Fatalf("proposed %x with the move allowed, want the lower-hash sibling %x", eng.proposed, low.Hash())
	}
}
