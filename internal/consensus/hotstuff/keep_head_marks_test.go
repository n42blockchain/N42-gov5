// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"encoding/binary"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// A height at which one block after the other fails: the member goes on voting
// on children of the same parent, also when nothing tells the engine that the
// failed ones are gone (executed, and their write failed).
func TestManyChildrenOfOneParent(t *testing.T) {
	for _, unwind := range []bool{true, false} {
		setup := newTestSetup(t, 4)
		e, out := newP1Engine(t, setup, 0)
		e.SetTwoPhaseVote(true)
		parent := types.Hash{0xB0}
		justify := p1VoteQC(t, setup, p1TestIdentity, 4, parent)
		p1Event(t, e, EventBlockImported, parent, types.Hash{})
		var prev types.Hash
		votes, views := 0, 0
		for v := ViewNumber(5); v < 305; v++ {
			leader := int(LeaderForViewWithTenure(v, setup.vs, 1))
			e.mu.Lock()
			err := e.advanceToView(v)
			e.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			if leader == 0 {
				continue
			}
			views++
			drainOutputs(out)
			a := types.Hash{0xA1}
			binary.BigEndian.PutUint64(a[8:], v)
			if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, v, a, justify, leader)); err != nil {
				t.Fatalf("view %d: %v", v, err)
			}
			if unwind && prev != (types.Hash{}) {
				e.DropUnwoundImports([]types.Hash{prev})
			}
			p1Event(t, e, EventBlockChecked, a, parent)
			p1Executed(t, e, a, parent)
			votes += p1Votes(out, MsgVote)
			p1Event(t, e, EventBlockImported, a, parent)
			prev = a
		}
		if votes != views {
			t.Errorf("unwind notice %v: %d votes in %d views", unwind, votes, views)
		}
	}
}
