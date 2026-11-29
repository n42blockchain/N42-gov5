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
