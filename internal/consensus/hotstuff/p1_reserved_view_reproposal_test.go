// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// A block B sealed and pushed for view h (reservation (h, B)) may be
// proposed in a later view v of the same tenure (AM38 item 6: justify.view <
// header.view <= view, same proposer); onBlockReady gates on the current
// view, not on the reserved one. That is still one block per view: whichever
// of B and a block C sealed for v commits to v first, the other is refused
// in v -- at the push gate and at propose -- so v never gets two proposals.
func TestP1ReservedBlockReproposedInLaterViewOneProposalPerView(t *testing.T) {
	const (
		tenure uint64     = 4 // views 4-7 have one leader
		h      ViewNumber = 5 // B's header view, reserved
		v      ViewNumber = 6 // the later view of the same tenure
		lockV  ViewNumber = 3
	)
	setup := newTestSetup(t, 4)
	parent := types.Hash{0x0A}
	b, c := types.Hash{0x0B}, types.Hash{0x0C}

	start := func(t *testing.T) (*ConsensusEngine, chan EngineOutput) {
		leader := int(LeaderForViewWithTenure(v, setup.vs, tenure))
		e, out := newP1Engine(t, setup, leader)
		e.leaderTenure = tenure
		if int(e.LeaderForView(h, setup.vs)) != leader {
			t.Fatal("test setup: h is not in the leader's tenure")
		}
		e.mu.Lock()
		if err := e.advanceToView(h); err != nil {
			t.Fatal(err)
		}
		e.roundState.lockedQC = p1VoteQC(t, setup, p1TestIdentity, lockV, parent)
		e.mu.Unlock()
		e.noteProfile1HeaderView(b, h)
		e.noteProfile1HeaderView(c, v)
		e.rememberImported(b, parent)
		e.rememberImported(c, parent)
		// B passes the push gate in h, then the view moves to v before B is
		// proposed.
		if r := e.ReserveSealedBlock(h, b); r != "" {
			t.Fatalf("push of B in view %d refused: %q", h, r)
		}
		e.mu.Lock()
		if err := e.advanceToView(v); err != nil {
			t.Fatal(err)
		}
		e.mu.Unlock()
		drainOutputs(out)
		return e, out
	}
	proposals := func(out chan EngineOutput) []*Proposal {
		var ps []*Proposal
		for _, o := range drainOutputs(out) {
			if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgProposal {
				ps = append(ps, o.Message.Payload.(*Proposal))
			}
		}
		return ps
	}
	ready := func(t *testing.T, e *ConsensusEngine, hash types.Hash) {
		if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: hash}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("B proposed first", func(t *testing.T) {
		e, out := start(t)
		ready(t, e, b)
		if ps := proposals(out); len(ps) != 1 || ps[0].View != v || ps[0].BlockHash != b {
			t.Fatalf("proposals %+v, want B in view %d", ps, v)
		}
		// C, sealed for v, may not leave the node nor be proposed in v.
		if r := e.ReserveSealedBlock(v, c); r != "already_voted_view" {
			t.Fatalf("push of C in view %d after B's proposal: %q, want already_voted_view", v, r)
		}
		ready(t, e, c)
		if ps := proposals(out); len(ps) != 0 {
			t.Fatalf("second proposal in view %d: %+v", v, ps)
		}
	})

	t.Run("C reserved first", func(t *testing.T) {
		e, out := start(t)
		if r := e.ReserveSealedBlock(v, c); r != "" {
			t.Fatalf("push of C in view %d refused: %q", v, r)
		}
		ready(t, e, b)
		if ps := proposals(out); len(ps) != 0 {
			t.Fatalf("B proposed in view %d after C was reserved for it: %+v", v, ps)
		}
		if r := e.ProductionRefusedForBlock(v, b); r != "sealed_view_reserved" {
			t.Fatalf("B at propose in view %d: %q, want sealed_view_reserved", v, r)
		}
		ready(t, e, c)
		if ps := proposals(out); len(ps) != 1 || ps[0].View != v || ps[0].BlockHash != c {
			t.Fatalf("proposals %+v, want C in view %d", ps, v)
		}
	})
}
