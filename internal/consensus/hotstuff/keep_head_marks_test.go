// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// p1Applied is a durable notice of the block the applied marker names; its
// height is the first byte of the hash.
func p1Applied(t *testing.T, e *ConsensusEngine, h, parent types.Hash) {
	t.Helper()
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: h, ParentHash: parent, applied: appliedMark{uint64(h[0]), h, parent}}); err != nil {
		t.Fatal(err)
	}
}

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
		p1Applied(t, e, head, parent)
		fail := func(kind byte, on types.Hash) {
			for i := byte(0); i < MaxImportedBlocks+10; i++ {
				if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: types.Hash{kind, i}, ParentHash: on, PrePersist: true, Executed: true}); err != nil {
					t.Fatal(err)
				}
			}
		}
		if back { // two blocks on top are applied and reverted again
			b2, b3 := types.Hash{0xB2}, types.Hash{0xB3}
			p1Applied(t, e, b2, head)
			p1Applied(t, e, b3, b2)
			fail(0xC0, b3) // takes the marks of all but b3
			e.TakeUnwind([]types.Hash{b3, b2}, appliedMark{uint64(head[0]), head, parent})
			if e.importedBlocks[b2] || e.importedBlocks[b3] {
				t.Fatal("a reverted block kept its mark")
			}
		}
		p1Applied(t, e, parent, types.Hash{})                                 // a notice overtaken by the head's
		p1Event(t, e, EventBlockImported, types.Hash{0xAF}, types.Hash{0xAE}) // an old block, no known kin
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
	e := h.Engine()
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	h.chainConfig = &params.ChainConfig{N42Profile: params.N42Profile1}
	recSaveState(t, s, &ConsensusState{
		View:               20,
		LockedQC:           QuorumCertificate{View: 11, BlockHash: b10},
		LastCommittedQC:    QuorumCertificate{View: 11, BlockHash: b10},
		HighestTimeoutView: 1,
	})
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if !recImported(e, b11) || e.appliedHead != (appliedMark{11, b11, b10}) {
		t.Fatal("the applied head is not marked at the start")
	}
	for _, order := range [][]types.Hash{{b13, b12}, {b12, b13}} {
		if base := s.unwoundTo(order); base != (appliedMark{11, b11, b10}) {
			t.Fatalf("unwound to %+v", base)
		}
	}
	// The hook: 12 and 13 were applied and are reverted; the mark of 11 is gone.
	e.rememberImported(b13, b12)
	e.appliedHead = appliedMark{13, b13, b12} // no headers: the head is unknown, and not a reverted block
	if e.DropUnwoundImports([]types.Hash{b13}); e.appliedHead != (appliedMark{}) {
		t.Fatal("a reverted block stayed the applied head")
	}
	e.rememberImported(b13, b12)
	e.appliedHead = appliedMark{13, b13, b12}
	delete(e.importedBlocks, b11)
	s.NotifyBlocksUnwound([]types.Hash{b13, b12})
	if !recImported(e, b11) || recImported(e, b13) || e.appliedHead != (appliedMark{11, b11, b10}) {
		t.Fatal("the unwind did not give the applied head its mark back")
	}
}

// Lock, last commit and applied head are held in places of their own: far more
// commits than the bound go by while the applied head and the lock stand, then
// a child of the head comes, and many more blocks after it.
func TestAppliedHeadAndLastCommitAreKeptApart(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	head := types.Hash{0xB1}
	p1Applied(t, e, head, types.Hash{0xB0})
	lock := types.Hash{0xBB} // not committed yet
	p1Event(t, e, EventBlockImported, lock, types.Hash{0xB0})
	e.mu.Lock()
	e.roundState.UpdateLockedQC(&QuorumCertificate{View: 1 << 20, BlockHash: lock})
	e.mu.Unlock()
	var last types.Hash
	for i := 1; i <= 4*MaxImportedBlocks; i++ {
		h := types.Hash{0xC0}
		binary.BigEndian.PutUint64(h[8:], uint64(i))
		p1Event(t, e, EventBlockImported, h, last)
		e.mu.Lock()
		e.roundState.setCommitted(QuorumCertificate{View: ViewNumber(i), BlockHash: h})
		e.mu.Unlock()
		last = h
		if !e.commitVoteAttested(head) || !e.commitVoteAttested(last) || !e.commitVoteAttested(lock) {
			t.Fatalf("after %d commits: head %v, last commit %v, lock %v", i, e.commitVoteAttested(head), e.commitVoteAttested(last), e.commitVoteAttested(lock))
		}
	}
	child := types.Hash{0xB2}
	p1Applied(t, e, child, head)
	for i := byte(0); i < MaxImportedBlocks+10; i++ {
		p1Event(t, e, EventBlockImported, types.Hash{0xD0, i}, types.Hash{0xD1})
	}
	if !e.commitVoteAttested(child) || !e.commitVoteAttested(last) || !e.commitVoteAttested(lock) {
		t.Fatalf("child of the head %v, last commit %v, lock %v", e.commitVoteAttested(child), e.commitVoteAttested(last), e.commitVoteAttested(lock))
	}
}

// The Service names the applied head from the marker, not from the order of
// the notices: a notice of an old applied block, no kin of which is known,
// leaves it, and a late notice of a reverted block does not take it.
func TestAppliedHeadComesFromTheMarker(t *testing.T) {
	l := newLateNotice(t, true)
	set := func(n uint64, h types.Hash) { recSetApplied(t, l.s.db, n, h) }
	old := recWriteHeader(t, l.s.db, 1, types.Hash{0x77}, 0x01, true)
	set(2, l.a)
	l.s.NotifyBlockImported(l.a, types.Hash{})
	if l.e.appliedHead.hash != l.a {
		t.Fatal("the block of the marker is not the applied head")
	}
	l.e.importedParents = map[types.Hash]types.Hash{}
	l.s.NotifyBlockImported(old, types.Hash{})
	if l.e.appliedHead.hash != l.a || !l.e.importedBlocks[old] {
		t.Fatal("an old block took the place of the applied head")
	}
	// a is reverted to old while its own notice is under way.
	for _, own := range []bool{false, true} {
		b := hsTWriteHeader(t, l.s, &block.Header{Number: uint256.NewInt(2), Difficulty: uint256.NewInt(0), ParentHash: old, Time: 1})
		set(2, b)
		l.f.applied = true
		l.f.then = func() {
			l.f.applied = false
			set(1, old)
			l.s.NotifyBlocksUnwound([]types.Hash{b})
		}
		if own {
			l.s.engine.NotifyBlockPersisted(b, types.Hash{}, old)
		} else {
			first := l.f.then
			l.f.then = func() { l.f.then = first }
			l.s.NotifyBlockImported(b, types.Hash{})
		}
		if l.e.appliedHead.hash != old || !l.e.commitVoteAttested(old) || l.e.importedBlocks[b] {
			t.Fatalf("own %v: head %x, mark of the reverted block %v", own, l.e.appliedHead.hash[:4], l.e.importedBlocks[b])
		}
	}
}

// An unwind below the committed head (a realign) takes the committed block too:
// its mark goes and the block below it is the applied head.
func TestUnwindBaseBelowTheCommittedHead(t *testing.T) {
	l := newLateNotice(t, true)
	b9 := recWriteHeader(t, l.s.db, 9, types.Hash{0x08}, 0x09, true)
	b10 := recWriteHeader(t, l.s.db, 10, b9, 0x10, true)
	b11 := recWriteHeader(t, l.s.db, 11, b10, 0x11, false)
	if err := l.s.db.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteHotStuffCommittedHead(tx, b10)
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: b10, ParentHash: b9, applied: appliedMark{10, b10, b9}}); err != nil {
		t.Fatal(err)
	}
	l.s.NotifyBlocksUnwound([]types.Hash{b11, b10})
	if l.e.appliedHead.hash != b9 || l.e.importedBlocks[b10] || !l.e.commitVoteAttested(b9) {
		t.Fatalf("applied head %x, want block 9; mark of 10 %v", l.e.appliedHead.hash[:4], l.e.importedBlocks[b10])
	}
}

// Notices come in any order: the highest marker wins, also when the block
// between is unknown to the engine, and after an unwind a lower one does.
func TestAppliedHeadIsTheHighestReading(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	b1, b2, b3 := types.Hash{0xB1}, types.Hash{0xB2}, types.Hash{0xB3}
	p1Applied(t, e, b3, b2) // b2's own notice is still under way
	p1Applied(t, e, b1, types.Hash{0xB0})
	p1Event(t, e, EventBlockImported, b2, b1) // its marker could not be read
	if e.appliedHead.hash != b3 {
		t.Fatalf("applied head %x, want the highest", e.appliedHead.hash[:4])
	}
	e.TakeUnwind([]types.Hash{b3}, appliedMark{uint64(b2[0]), b2, b1})
	if e.appliedHead.hash != b2 {
		t.Fatalf("applied head %x after the unwind", e.appliedHead.hash[:4])
	}
	// The list was cut short and the base is not known: the next reading wins.
	e.DropUnwoundImports([]types.Hash{b3})
	p1Applied(t, e, b1, types.Hash{0xB0})
	if e.appliedHead.hash != b1 {
		t.Fatalf("applied head %x, want the reading after the unwind", e.appliedHead.hash[:4])
	}
}

// Whatever block a durable notice is for, it carries the applied marker: a head
// that was never named, or whose mark is gone, gets it.
func TestEveryDurableNoticeCarriesTheMarker(t *testing.T) {
	l := newLateNotice(t, true)
	b8 := recWriteHeader(t, l.s.db, 8, types.Hash{0x07}, 0x08, true)
	b9 := recWriteHeader(t, l.s.db, 9, b8, 0x09, true)
	recSetApplied(t, l.s.db, 9, b9)
	l.s.NotifyBlockImported(b8, types.Hash{})
	if l.e.appliedHead != (appliedMark{9, b9, b8}) || !l.e.commitVoteAttested(b9) {
		t.Fatalf("applied head %+v, marked %v", l.e.appliedHead, l.e.commitVoteAttested(b9))
	}
	// A marker without a header tells nothing and takes nothing away.
	recSetApplied(t, l.s.db, 12, types.Hash{0x12})
	l.s.NotifyBlockImported(l.a, types.Hash{})
	if l.e.appliedHead.hash != b9 || !l.attested() {
		t.Fatalf("applied head %+v, notice taken %v", l.e.appliedHead, l.attested())
	}
}
