// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"encoding/binary"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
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

// The applied head keeps its mark while siblings of it come and go before its
// certificate arrives: nothing announces it again, and the member must vote on
// its children. Without an unwind notice, and when the head came back by one.
func TestAppliedHeadKeepsItsMark(t *testing.T) {
	for _, back := range []bool{false, true} {
		setup := newTestSetup(t, 4)
		e, out := newP1Engine(t, setup, 0)
		e.SetTwoPhaseVote(true)
		parent, head := types.Hash{0xB0}, types.Hash{0xB1}
		p1Event(t, e, EventBlockImported, parent, types.Hash{})
		p1Event(t, e, EventBlockImported, head, parent)
		fail := func(kind byte, on types.Hash) {
			for i := byte(0); i < MaxImportedBlocks+10; i++ {
				if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: types.Hash{kind, i}, ParentHash: on, PrePersist: true, Executed: true}); err != nil {
					t.Fatal(err)
				}
			}
		}
		if back { // two blocks on top are applied and reverted again
			b2, b3 := types.Hash{0xB2}, types.Hash{0xB3}
			p1Event(t, e, EventBlockImported, b2, head)
			p1Event(t, e, EventBlockImported, b3, b2)
			fail(0xC0, b3) // takes the marks of all but b3
			e.DropUnwoundImports([]types.Hash{b3, b2})
			e.MarkUnwoundTo(head, parent)
			if e.importedBlocks[b2] || e.importedBlocks[b3] {
				t.Fatal("a reverted block kept its mark")
			}
		}
		p1Event(t, e, EventBlockImported, parent, types.Hash{}) // an old notice again
		fail(0xC1, parent)
		if !e.commitVoteAttested(head) {
			t.Fatalf("back %v: the applied head lost its mark", back)
		}
		const v = 6
		e.mu.Lock()
		err := e.advanceToView(v)
		e.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		drainOutputs(out)
		child := types.Hash{0xA1}
		leader := int(LeaderForViewWithTenure(v, setup.vs, 1))
		if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, v, child, p1VoteQC(t, setup, p1TestIdentity, 5, head), leader)); err != nil {
			t.Fatal(err)
		}
		p1Event(t, e, EventBlockChecked, child, head)
		p1Executed(t, e, child, head)
		if n := p1Votes(out, MsgVote); n != 1 {
			t.Fatalf("back %v: %d votes on a child of the applied head", back, n)
		}
	}
}

// The unwind hook finds the block below the reverted ones in the store and
// gives it its mark back, and a start marks the applied head, also when no
// certificate names it.
func TestAppliedHeadIsMarkedFromTheStore(t *testing.T) {
	setup := newTestSetup(t, 4)
	s, h := newTestServiceWithDB(t, setup)
	b9 := recWriteHeader(t, s.db, 9, types.Hash{}, 0x09, true)
	b10 := recWriteHeader(t, s.db, 10, b9, 0x10, true)
	b11 := recWriteHeader(t, s.db, 11, b10, 0x11, false)
	b12 := recWriteHeader(t, s.db, 12, b11, 0x12, false)
	b13 := recWriteHeader(t, s.db, 13, b12, 0x13, false)
	recSetApplied(t, s.db, 11, b11)
	recSaveState(t, s, &ConsensusState{
		View:            20,
		LockedQC:        QuorumCertificate{View: 11, BlockHash: b10},
		LastCommittedQC: QuorumCertificate{View: 11, BlockHash: b10},
	})
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	e := h.Engine()
	if !recImported(e, b11) || e.appliedHead != b11 {
		t.Fatal("the applied head is not marked at the start")
	}
	for _, order := range [][]types.Hash{{b13, b12}, {b12, b13}} {
		if base, parent := s.unwoundTo(order); base != b11 || parent != b10 {
			t.Fatalf("unwound to %x on %x", base, parent)
		}
	}
	// The hook: 12 and 13 were applied and are reverted; the mark of 11 is gone.
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	h.chainConfig = &params.ChainConfig{N42Profile: params.N42Profile1}
	e.rememberImported(b13, b12)
	e.appliedHead = b13 // no headers: the head is unknown, and not a reverted block
	if e.DropUnwoundImports([]types.Hash{b13}); e.appliedHead != (types.Hash{}) {
		t.Fatal("a reverted block stayed the applied head")
	}
	e.rememberImported(b13, b12)
	e.appliedHead = b13
	delete(e.importedBlocks, b11)
	s.NotifyBlocksUnwound([]types.Hash{b13, b12})
	if !recImported(e, b11) || recImported(e, b13) || e.appliedHead != b11 {
		t.Fatal("the unwind did not give the applied head its mark back")
	}
}
