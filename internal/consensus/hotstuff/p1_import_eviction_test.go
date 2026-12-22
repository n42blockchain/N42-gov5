// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// A long stall at one height: more blocks fail there than the bounded import
// record holds. The justify block, on which every further proposal at the
// height builds, must stay in the record, or this member never votes there
// again until it is restarted.
func TestP1VotesAfterManyFailedBlocksAtOneHeight(t *testing.T) {
	setup := newTestSetup(t, 4)
	const (
		v1 ViewNumber = 5
		v2 ViewNumber = 9 // n = 4, tenure 1: same leader as view 5
	)
	leader := int(LeaderForViewWithTenure(v1, setup.vs, 1))
	e, out := newP1Engine(t, setup, (leader+1)%int(setup.vs.Len()))
	e.SetTwoPhaseVote(true)
	parent := types.Hash{0xB0}
	justify := p1VoteQC(t, setup, p1TestIdentity, v1-1, parent)
	p1Event(t, e, EventBlockImported, parent, types.Hash{})

	propose := func(v ViewNumber, h types.Hash) int {
		t.Helper()
		e.mu.Lock()
		err := e.advanceToView(v)
		e.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		drainOutputs(out)
		if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, v, h, justify, leader)); err != nil {
			t.Fatal(err)
		}
		p1Event(t, e, EventBlockChecked, h, parent)
		p1Executed(t, e, h, parent)
		return p1Votes(out, MsgVote)
	}
	if n := propose(v1, types.Hash{0xA1}); n != 1 {
		t.Fatalf("view %d: %d Round-1 votes, want 1", v1, n)
	}
	for i := 0; i < 2*MaxImportedBlocks; i++ {
		sibling := types.Hash{0xEE, byte(i), byte(i >> 8)}
		p1Executed(t, e, sibling, parent)
		p1Event(t, e, EventBlockImported, sibling, parent)
	}
	if n := propose(v2, types.Hash{0xA2}); n != 1 {
		t.Fatalf("view %d after %d failed siblings: %d Round-1 votes, want 1", v2, 2*MaxImportedBlocks, n)
	}
}

// Both bounded records pass over the locked and the committed block, keep
// their size, and otherwise evict in insertion order.
func TestP1EvictionKeepsLockedAndCommitted(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	committed, locked, old := types.Hash{0xC0}, types.Hash{0xB0}, types.Hash{0x0D}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.roundState.Commit(QuorumCertificate{View: 3, BlockHash: committed})
	e.roundState.UpdateLockedQC(&QuorumCertificate{View: 4, BlockHash: locked})
	add := func(h types.Hash) {
		e.rememberImported(h, types.Hash{0x01})
		e.rememberExecuted(h)
	}
	add(committed)
	add(old)
	add(locked)
	for i := 0; i < 2*MaxImportedBlocks; i++ {
		add(types.Hash{0xEE, byte(i), byte(i >> 8)})
	}
	for _, h := range []types.Hash{committed, locked} {
		if !e.importedBlocks[h] || e.importedParents[h] == (types.Hash{}) || !e.executedBlocks[h] {
			t.Fatalf("record of %x evicted", h[:2])
		}
	}
	if e.importedBlocks[old] || e.executedBlocks[old] {
		t.Fatal("an ordinary old block was kept")
	}
	if len(e.importedFIFO) != MaxImportedBlocks || len(e.importedBlocks) != MaxImportedBlocks ||
		len(e.executedFIFO) != MaxImportedBlocks || len(e.executedBlocks) != MaxImportedBlocks {
		t.Fatalf("sizes %d/%d and %d/%d, want %d", len(e.importedFIFO), len(e.importedBlocks),
			len(e.executedFIFO), len(e.executedBlocks), MaxImportedBlocks)
	}
	// What is left besides the two is the newest part, in insertion order.
	next := 2*MaxImportedBlocks - (MaxImportedBlocks - 2)
	for _, h := range e.importedFIFO {
		if h == committed || h == locked {
			continue
		}
		if want := (types.Hash{0xEE, byte(next), byte(next >> 8)}); h != want {
			t.Fatalf("FIFO holds %x, want %x", h[:3], want[:3])
		}
		next++
	}
}

// Protection is only against eviction by size: a lock that moves on frees
// the old block, an unwind still withdraws a locked block's records, and a
// kept block keeps its "not durable" mark.
func TestP1EvictionProtectionEnds(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	l1, l2 := types.Hash{0xB1}, types.Hash{0xB2}
	n := 0
	fill := func(k int) {
		for i := 0; i < k; i++ {
			n++
			e.rememberImported(types.Hash{0xEE, byte(n), byte(n >> 8)}, types.Hash{0x01})
		}
	}
	e.mu.Lock()
	e.roundState.UpdateLockedQC(&QuorumCertificate{View: 4, BlockHash: l1})
	e.rememberImportedAt(l1, types.Hash{0x01}, true)
	fill(2 * MaxImportedBlocks)
	if !e.importedBlocks[l1] || !e.notDurable[l1] {
		t.Fatal("locked block or its not-durable mark lost")
	}
	e.rememberImported(l2, l1)
	e.roundState.UpdateLockedQC(&QuorumCertificate{View: 5, BlockHash: l2})
	fill(1)
	if e.importedBlocks[l1] || e.notDurable[l1] {
		t.Fatal("the former lock is not the next one evicted")
	}
	e.mu.Unlock()
	if dropped := e.DropUnwoundImports([]types.Hash{l2}); dropped != 1 || e.importedBlocks[l2] {
		t.Fatalf("unwound locked block kept its import mark (dropped %d)", dropped)
	}
}

// A leader keeps one block of its own and proposes it again views later,
// while the height stalls and more blocks than the bounded records hold are
// checked in between. This member must vote for it again once the sync layer
// reports that the block, which passed before, has arrived again.
func TestP1VotesForAReproposedBlockAfterEviction(t *testing.T) {
	setup := newTestSetup(t, 4)
	const (
		v1 ViewNumber = 5
		v2 ViewNumber = 9 // n = 4, tenure 1: same leader as view 5
	)
	leader := int(LeaderForViewWithTenure(v1, setup.vs, 1))
	h := New(nil, nil)
	e, out := newP1Engine(t, setup, (leader+1)%int(setup.vs.Len()))
	e.SetTwoPhaseVote(true)
	h.engine = e
	s := &Service{engine: h}
	parent := types.Hash{0xB0}
	justify := p1VoteQC(t, setup, p1TestIdentity, v1-1, parent)
	p1Event(t, e, EventBlockImported, parent, types.Hash{})

	extra, err := BuildHeaderExtra(v1, nil)
	if err != nil {
		t.Fatal(err)
	}
	hdr := &block.Header{
		ParentHash: parent, Number: uint256.NewInt(7), Difficulty: uint256.NewInt(0),
		Extra: extra,
	}
	if v, _, _, err := decodeProfile1Extra(hdr.Extra); err != nil || v != v1 {
		t.Fatalf("header view %d, err %v", v, err)
	}
	kept := hdr.Hash()
	propose := func(v ViewNumber) {
		t.Helper()
		e.mu.Lock()
		err := e.advanceToView(v)
		e.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		drainOutputs(out)
		if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, v, kept, justify, leader)); err != nil {
			t.Fatal(err)
		}
		p1Executed(t, e, kept, parent)
	}
	e.noteProfile1HeaderView(kept, v1)
	propose(v1)
	s.NotifyBlockChecked(kept, parent)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("view %d: %d Round-1 votes, want 1", v1, n)
	}
	for i := 0; i < 2*MaxImportedBlocks; i++ {
		other := types.Hash{0xEE, byte(i), byte(i >> 8)}
		e.noteProfile1HeaderView(other, v1+1)
		s.NotifyBlockChecked(other, parent)
	}
	propose(v2)
	if n := p1Votes(out, MsgVote); n != 0 {
		t.Fatalf("view %d: %d votes without a record of the check, want 0", v2, n)
	}
	s.NotifyBlockPassedEarlier(hdr)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("view %d after the repeated notice: %d Round-1 votes, want 1", v2, n)
	}
	s.NotifyBlockPassedEarlier(hdr)
	if n := p1Votes(out, MsgVote); n != 0 {
		t.Fatalf("view %d: %d more votes after a second notice, want 0", v2, n)
	}
}
