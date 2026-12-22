// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// keptAndFresh seals two different blocks for view on one parent.
func keptAndFresh(t *testing.T, setup *testSetup, e *ConsensusEngine, view ViewNumber) (f *p1Fixture, kept, fresh block.IBlock) {
	t.Helper()
	f = newP1Fixture(t)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	f.hs.Authorize(f.addrs[f.leader(view)], f.sks[f.leader(view)])
	parent := f.chainOf(1)[1]
	p1LockOnParent(t, setup, e, parent.Hash())
	var err error
	if kept, err = sealFor(t, f, f.child(parent, view, nil)); err != nil {
		t.Fatal(err)
	}
	hdrF := f.child(parent, view, nil)
	hdrF.Time++
	if fresh, err = sealFor(t, f, hdrF); err != nil {
		t.Fatal(err)
	}
	if kept.Hash() == fresh.Hash() {
		t.Fatal("test setup: want two different blocks for the view")
	}
	return f, kept, fresh
}

// The miner's kept-sibling path on a real journal: the first gate judges the
// fresh block F and reserves nothing, then the view is reserved for K, the
// first block sealed on the parent, and K is proposed. Reserving F first made
// every such view time out: the journal refuses a second hash for a view.
func TestP1KeptSiblingIsReservedOnce(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	e, out := p1LeaderAt(t, setup, view, 1)
	j := &dbVoteJournal{db: memdb.NewTestDB(t)}
	e.voteJournal = j
	f, kept, fresh := keptAndFresh(t, setup, e, view)

	if f.hs.SealedBlockRefused(fresh.Header()) {
		t.Fatal("the fresh block is refused at the first gate")
	}
	if j.calls != 0 || e.sealReservedView != 0 {
		t.Fatalf("the first gate reserved: %d journal writes, view %d", j.calls, e.sealReservedView)
	}
	for i := 0; i < 2; i++ { // the repeat is a no-op
		if f.hs.ReproposalPushRefused(fresh.Header(), kept.Hash()) {
			t.Fatalf("kept block refused, round %d", i)
		}
	}
	if st := j.load(t); st.SealReservedView != view || st.SealReservedHash != kept.Hash() {
		t.Fatalf("on disk: view %d block %x, want view %d block %x", st.SealReservedView, st.SealReservedHash, view, kept.Hash())
	}
	if !f.hs.SealedBlockRefused(fresh.Header()) || !f.hs.SealedPushRefused(fresh.Header()) {
		t.Fatal("the dropped block may still leave the node for the view")
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: kept.Hash()}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != kept.Hash() || p.View != view {
		t.Fatalf("kept block not proposed: %+v", p)
	}
}

// Once a block left for the view, no other block takes its reservation: not
// in the engine, not in the journal, and not after a restart.
func TestP1ReleasedBlockKeepsItsReservation(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	e, _ := p1LeaderAt(t, setup, view, 1)
	j := &dbVoteJournal{db: memdb.NewTestDB(t)}
	e.voteJournal = j
	f, kept, fresh := keptAndFresh(t, setup, e, view)
	if f.hs.SealedPushRefused(fresh.Header()) {
		t.Fatal("push of the released block refused")
	}
	before := productionRefusedCount("sealed_view_reserved", "repropose")
	if !f.hs.ReproposalPushRefused(fresh.Header(), kept.Hash()) {
		t.Fatal("another block took over the view of a released block")
	}
	if productionRefusedCount("sealed_view_reserved", "repropose")-before != 1 {
		t.Fatal("refusal not counted")
	}
	st := j.load(t)
	other := *st
	other.SealReservedHash = kept.Hash()
	if err := j.JournalVote(&other); err == nil {
		t.Fatal("the journal accepted a second block for the view")
	}
	e2, _ := p1LeaderAt(t, setup, view, 1)
	e2.RestoreSealReservation(st.SealReservedView, st.SealReservedHash)
	if r := e2.ReserveSealedBlock(view, kept.Hash()); r != "sealed_view_reserved" {
		t.Fatalf("after a restart: %q, want sealed_view_reserved", r)
	}
	if r := e2.ReserveSealedBlock(view, fresh.Hash()); r != "" {
		t.Fatalf("the released block itself is refused after a restart: %q", r)
	}
}

// A long stall: the record of the kept block's header is pushed out by the
// headers of other failed blocks, and the block is still proposed.
func TestP1KeptBlockProposedAfterManyHeaders(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	e, out := p1LeaderAt(t, setup, view, 1)
	f, kept, fresh := keptAndFresh(t, setup, e, view)
	for i := 0; i < 2*MaxImportedBlocks; i++ {
		e.noteProfile1Header(types.Hash{0xEE, byte(i), byte(i >> 8)}, view, types.Hash{0x01})
	}
	if _, known := e.profile1HeaderView(kept.Hash()); known {
		t.Fatal("test premise: the kept block's header is still recorded")
	}
	if f.hs.ReproposalSuperseded(kept.Header()) || f.hs.ReproposalPushRefused(fresh.Header(), kept.Hash()) {
		t.Fatal("kept block refused")
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: kept.Hash()}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != kept.Hash() {
		t.Fatalf("kept block not proposed: %+v", p)
	}
}

// The reservation judges again: a Timeout sent after the first gate lets
// neither block out.
func TestP1ReservationRefusedAfterTimeout(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	e, _ := p1LeaderAt(t, setup, view, 1)
	f, kept, fresh := keptAndFresh(t, setup, e, view)
	if f.hs.SealedBlockRefused(fresh.Header()) {
		t.Fatal("first gate refused")
	}
	if err := timeoutNow(e); err != nil {
		t.Fatal(err)
	}
	if !f.hs.ReproposalPushRefused(fresh.Header(), kept.Hash()) || !f.hs.SealedPushRefused(fresh.Header()) {
		t.Fatal("a block may leave for a view this member timed out")
	}
}
