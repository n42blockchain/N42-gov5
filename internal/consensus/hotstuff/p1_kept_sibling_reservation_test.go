// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// The miner's kept-sibling path: the push gate reserved the view for a fresh
// block F, then the miner suppressed F (before any write or push) and
// re-proposes K, the first block it sealed on the same parent. Without the
// reservation moving to K, K's proposal in the view is refused
// (sealed_view_reserved) and the view can only time out; with it, K is
// proposed, and F can no longer leave the node for that view.
func TestP1KeptSiblingReproposalMovesReservation(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	e, out := p1LeaderAt(t, setup, view, 1)
	f := newP1Fixture(t)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	f.hs.Authorize(f.addrs[f.leader(view)], f.sks[f.leader(view)])
	parent := f.chainOf(1)[1]
	p1LockOnParent(t, setup, e, parent.Hash())

	kept, err := sealFor(t, f, f.child(parent, view, nil))
	if err != nil {
		t.Fatal(err)
	}
	hdrF := f.child(parent, view, nil)
	hdrF.Time++
	fresh, err := sealFor(t, f, hdrF)
	if err != nil {
		t.Fatal(err)
	}
	if kept.Hash() == fresh.Hash() {
		t.Fatal("test setup: want two different blocks for the view")
	}
	if f.hs.SealedPushRefused(fresh.Header()) {
		t.Fatal("push of the fresh block refused")
	}
	// The defect: K is refused at propose while the view is reserved for F.
	if r := e.ProductionRefusedForBlock(view, kept.Hash()); r != "sealed_view_reserved" {
		t.Fatalf("test premise: kept block at propose before the move: %q, want sealed_view_reserved", r)
	}

	if f.hs.ReproposalPushRefused(fresh.Header(), kept.Hash()) {
		t.Fatal("kept-sibling re-proposal refused")
	}
	if f.hs.ReproposalPushRefused(fresh.Header(), kept.Hash()) {
		t.Fatal("repeating the same move refused")
	}
	if r := e.ProductionRefusedForBlock(view, kept.Hash()); r != "" {
		t.Fatalf("kept block refused at propose after the move: %q", r)
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: kept.Hash()}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != kept.Hash() || p.View != view {
		t.Fatalf("kept block not proposed: %+v", p)
	}
	if !f.hs.SealedPushRefused(fresh.Header()) {
		t.Fatal("the suppressed block may still leave the node for the view")
	}
}

// The move is refused unless the reservation is still exactly (view, the
// suppressed block): another block for the view, or a later view, may
// already have left the node.
func TestP1KeptSiblingReservationMoveRefused(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	e, _ := p1LeaderAt(t, setup, view, 1)
	f := newP1Fixture(t)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	f.hs.Authorize(f.addrs[f.leader(view)], f.sks[f.leader(view)])
	parent := f.chainOf(1)[1]

	kept, err := sealFor(t, f, f.child(parent, view, nil))
	if err != nil {
		t.Fatal(err)
	}
	hdrF := f.child(parent, view, nil)
	hdrF.Time++
	fresh, err := sealFor(t, f, hdrF)
	if err != nil {
		t.Fatal(err)
	}
	// Nothing reserved yet: F never passed the push gate.
	if r := e.RedirectSealReservation(view, fresh.Hash(), kept.Hash()); r != "sealed_view_reserved" {
		t.Fatalf("move without a reservation for the suppressed block: %q", r)
	}
	if f.hs.SealedPushRefused(kept.Header()) {
		t.Fatal("push of the kept block refused")
	}
	// Reserved for K already (K left the node): moving "from F" is refused,
	// but naming K as the target is a no-op that passes.
	if r := e.RedirectSealReservation(view, fresh.Hash(), types.Hash{0xEE}); r != "sealed_view_reserved" {
		t.Fatalf("move away from a block that left the node: %q", r)
	}
	if r := e.RedirectSealReservation(view, fresh.Hash(), kept.Hash()); r != "" {
		t.Fatalf("move onto the block already reserved: %q", r)
	}
	before := productionRefusedCount("sealed_view_reserved", "repropose")
	if !f.hs.ReproposalPushRefused(fresh.Header(), f.child(parent, view, nil).Hash()) {
		t.Fatal("re-proposal of a third block accepted while the view is reserved for another")
	}
	if productionRefusedCount("sealed_view_reserved", "repropose")-before != 1 {
		t.Fatal("re-proposal refusal not counted")
	}
}

// With a real journal the move is always refused: the push gate journalled
// (view, F), and the record merge never renames a reservation it holds
// (conflicting durable seal reservation; L1a y17, node 0, views 1156-1166).
// F keeps the view, so the miner proposes F instead (worker.go,
// keptReproposalRefused); K stays refused for the view, so one view never
// gets two blocks.
func TestP1KeptSiblingMoveRefusedByJournal(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	e, out := p1LeaderAt(t, setup, view, 1)
	j := &dbVoteJournal{db: memdb.NewTestDB(t)}
	e.SetVoteJournal(j)
	f := newP1Fixture(t)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	f.hs.Authorize(f.addrs[f.leader(view)], f.sks[f.leader(view)])
	parent := f.chainOf(1)[1]
	p1LockOnParent(t, setup, e, parent.Hash())

	kept, err := sealFor(t, f, f.child(parent, view, nil))
	if err != nil {
		t.Fatal(err)
	}
	hdrF := f.child(parent, view, nil)
	hdrF.Time++
	fresh, err := sealFor(t, f, hdrF)
	if err != nil {
		t.Fatal(err)
	}
	if f.hs.SealedPushRefused(fresh.Header()) {
		t.Fatal("push of the fresh block refused")
	}
	if !f.hs.ReproposalPushRefused(fresh.Header(), kept.Hash()) {
		t.Fatal("the journal renamed a reservation it holds")
	}
	if st := j.load(t); st.SealReservedView != view || st.SealReservedHash != fresh.Hash() {
		t.Fatalf("journalled reservation (%d, %x), want (%d, fresh %x)", st.SealReservedView, st.SealReservedHash, view, fresh.Hash())
	}
	if r := e.ProductionRefusedForBlock(view, kept.Hash()); r != "sealed_view_reserved" {
		t.Fatalf("kept block at propose after the refused move: %q, want sealed_view_reserved", r)
	}
	// The miner's fallback: F passes the push gate again and is proposed.
	if f.hs.SealedPushRefused(fresh.Header()) {
		t.Fatal("the fresh block lost its own reservation")
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: fresh.Hash()}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != fresh.Hash() || p.View != view {
		t.Fatalf("fresh block not proposed: %+v", p)
	}
}
