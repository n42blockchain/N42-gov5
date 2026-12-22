// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile 1: the leader's block for view v is its Round-1 commitment in v.
// A node that restarts into a view it already proposed in (the journal
// restores LastVotedView/LastVotedHash) must not seal, push or propose a
// second, different block for that view. The same block is still allowed
// (a re-push or re-proposal of the committed block).

package hotstuff

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

// The production gate: a hash-less stage (trigger, speculative, retry)
// is refused in a voted view, a known block only when it is not the one
// voted for.
func TestP1ProductionRefusedInVotedView(t *testing.T) {
	defer SetSignJournalAllForTest(false)() // the profile-1 gate alone
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	h1, h2 := types.Hash{0xC1}, types.Hash{0xC2}
	e, _ := p1LeaderAt(t, setup, view, 1)
	if r := e.ProductionRefused(view); r != "" {
		t.Fatalf("fresh leader refused: %q", r)
	}
	e.RestoreVoteCommitments(view, h1, 0, types.Hash{})
	if r := e.ProductionRefused(view); r != "already_voted_view" {
		t.Fatalf("unknown block in a voted view: %q, want already_voted_view", r)
	}
	if r := e.ProductionRefusedForBlock(view, h2); r != "already_voted_view" {
		t.Fatalf("second block in a voted view: %q, want already_voted_view", r)
	}
	if r := e.ProductionRefusedForBlock(view, h1); r != "" {
		t.Fatalf("the voted block itself refused: %q", r)
	}
	if r := e.ProductionRefused(view + 1); r != "" {
		t.Fatalf("next view refused: %q", r)
	}
	plain, _ := newTestEngine(t, setup, 0)
	plain.RestoreVoteCommitments(view, h1, 0, types.Hash{})
	if r := plain.ProductionRefusedForBlock(view, h2); r != "" {
		t.Fatalf("non-profile-1 engine refused production: %q", r)
	}
}

// The propose path after a restart into view v with a journalled proposal
// of h1: a sealed h2 for v is not proposed; h1 is.
func TestP1NoSecondProposalInRestoredView(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	h1, h2 := types.Hash{0xC1}, types.Hash{0xC2}
	e, out := p1LeaderAt(t, setup, view, 1)
	e.RestoreVoteCommitments(view, h1, 0, types.Hash{})
	p1NoteOwnSeal(e, h1, view)
	p1NoteOwnSeal(e, h2, view)

	before := productionRefusedCount("already_voted_view", "propose")
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h2}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p != nil {
		t.Fatalf("proposed a second block %x in view %d after committing to %x", p.BlockHash[:2], view, h1[:2])
	}
	if productionRefusedCount("already_voted_view", "propose")-before != 1 {
		t.Fatal("propose refusal not counted")
	}
	if voted, _ := e.roundState.VotedHashInView(view); voted != h1 {
		t.Fatalf("vote record moved to %x", voted[:2])
	}

	// The committed block itself is still proposed (same signature, no
	// equivocation).
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h1}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != h1 || p.View != view {
		t.Fatalf("the committed block was not proposed: %+v", p)
	}
}

// A fresh view proposes as before.
func TestP1ProposalInFreshViewUnaffected(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	e, out := p1LeaderAt(t, setup, view, 1)
	e.RestoreVoteCommitments(view-1, types.Hash{0xC0}, 0, types.Hash{}) // an older view
	own := types.Hash{0xC3}
	p1NoteOwnSeal(e, own, view)
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: own}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != own {
		t.Fatalf("own block for a fresh view not proposed: %+v", p)
	}
	if voted, ok := e.roundState.VotedHashInView(view); !ok || voted != own {
		t.Fatal("proposal not recorded as the Round-1 commitment")
	}
}

// The propose-path check also holds off profile 1: a node never signs a
// second block in a view it holds a vote in.
func TestProposeRefusesOtherBlockInVotedView(t *testing.T) {
	defer SetSignJournalAllForTest(false)() // the profile-1 gate alone
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	probe, _ := newTestEngine(t, setup, 0)
	leader := int(probe.LeaderForView(view, setup.vs))
	e, out := newTestEngine(t, setup, leader)
	e.mu.Lock()
	if err := e.advanceToView(view); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	drainOutputs(out)
	h1, h2 := types.Hash{0xD1}, types.Hash{0xD2}
	e.RestoreVoteCommitments(view, h1, 0, types.Hash{})

	before := productionRefusedCount("voted_other_block", "propose")
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h2}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p != nil {
		t.Fatalf("proposed %x in a view voted for %x", p.BlockHash[:2], h1[:2])
	}
	if productionRefusedCount("voted_other_block", "propose")-before != 1 {
		t.Fatal("refusal not counted")
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h1}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != h1 {
		t.Fatalf("the voted block was not proposed: %+v", p)
	}
}

// Seal and push: after the restore of a proposal of block A in view v, a
// different block B for v is neither sealed nor pushed; A is sealed again
// (deterministic) and pushed.
func TestP1SealAndPushRefusedForSecondBlockInVotedView(t *testing.T) {
	f := newP1Fixture(t)
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	const view = 3
	f.hs.Authorize(f.addrs[f.leader(view)], f.sks[f.leader(view)])
	parent := f.chainOf(1)[1]

	results := make(chan block.IBlock, 2)
	stop := make(chan struct{})
	hdrA := f.child(parent, view, nil)
	if err := f.hs.Seal(f.chain, block.NewBlock(hdrA, nil), results, stop); err != nil {
		t.Fatal(err)
	}
	sealedA := <-results
	e.RestoreVoteCommitments(view, sealedA.Hash(), 0, types.Hash{})

	hdrB := f.child(parent, view, nil)
	hdrB.Time++
	before := productionRefusedCount("already_voted_view", "seal")
	if err := f.hs.Seal(f.chain, block.NewBlock(hdrB, nil), results, stop); err == nil {
		t.Fatal("sealed a second block for a view already committed to another")
	}
	if productionRefusedCount("already_voted_view", "seal")-before != 1 {
		t.Fatal("seal refusal not counted")
	}
	if !f.hs.SealedPushRefused(f.sealBy(hdrB, f.leader(view))) {
		t.Fatal("a second block for a voted view not refused at push")
	}

	if err := f.hs.Seal(f.chain, block.NewBlock(f.child(parent, view, nil), nil), results, stop); err != nil {
		t.Fatalf("the committed block not sealed again: %v", err)
	}
	if again := <-results; again.Hash() != sealedA.Hash() {
		t.Fatalf("re-seal of the same block gave %x, want %x", again.Hash(), sealedA.Hash())
	}
	if f.hs.SealedPushRefused(sealedA.Header()) {
		t.Fatal("re-push of the committed block refused")
	}
	if f.hs.SealedPushRefused(f.child(parent, view+1, nil)) {
		t.Fatal("next view refused at push")
	}
}

// sealFor seals hdr through the adapter and returns the sealed block.
func sealFor(t *testing.T, f *p1Fixture, hdr *block.Header) (block.IBlock, error) {
	t.Helper()
	results := make(chan block.IBlock, 1)
	if err := f.hs.Seal(f.chain, block.NewBlock(hdr, nil), results, make(chan struct{})); err != nil {
		return nil, err
	}
	return <-results, nil
}

// Kill between push and propose: the push gate journals the view and hash
// before the block leaves; a node rebuilt from the journal seals and pushes
// no other block for that view, while the same block is still re-sealed and
// re-pushed.
func TestP1SealReservationSurvivesCrashBeforePropose(t *testing.T) {
	setup := newTestSetup(t, 4)
	s, e, _ := qcEntryNode(t, setup)
	f := newP1Fixture(t)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	const view = 3
	f.hs.Authorize(f.addrs[f.leader(view)], f.sks[f.leader(view)])
	parent := f.chainOf(1)[1]

	sealedA, err := sealFor(t, f, f.child(parent, view, nil))
	if err != nil {
		t.Fatal(err)
	}
	if f.hs.SealedPushRefused(sealedA.Header()) {
		t.Fatal("first block for the view refused at push")
	}
	// Crash: the block was pushed, the proposal (and its vote journal) never
	// ran. The journal must already hold the reservation.
	st := am43Load(t, s)
	if st.SealReservedView != view || st.SealReservedHash != sealedA.Hash() {
		t.Fatalf("journal after the push: reservation (%d, %x), want (%d, %x)",
			st.SealReservedView, st.SealReservedHash[:4], view, sealedA.Hash().Bytes()[:4])
	}
	if st.LastVotedView == view {
		t.Fatal("test premise: the proposal vote must not be journalled yet")
	}

	s2, e2, _ := e7aService(t, setup, s)
	e2.EnableH2V4(p1TestIdentity)
	e2.SetProfile1(setup.vs)
	if err := s2.recoverState(); err != nil {
		t.Fatal(err)
	}
	f.hs.lock.Lock()
	f.hs.engine = e2
	f.hs.lock.Unlock()

	if r := e2.ProductionRefused(view); r != "sealed_view_reserved" {
		t.Fatalf("restarted node may build for the reserved view: %q", r)
	}
	hdrB := f.child(parent, view, nil)
	hdrB.Time++
	before := productionRefusedCount("sealed_view_reserved", "seal")
	if _, err := sealFor(t, f, hdrB); err == nil {
		t.Fatal("restarted node sealed a second block for a view whose block already left it")
	}
	if productionRefusedCount("sealed_view_reserved", "seal")-before != 1 {
		t.Fatal("seal refusal not counted")
	}
	if !f.hs.SealedPushRefused(f.sealBy(hdrB, f.leader(view))) {
		t.Fatal("restarted node pushes a second block for the reserved view")
	}
	again, err := sealFor(t, f, f.child(parent, view, nil))
	if err != nil || again.Hash() != sealedA.Hash() {
		t.Fatalf("same block not re-sealed after the restart: %v", err)
	}
	if f.hs.SealedPushRefused(again.Header()) {
		t.Fatal("re-push of the reserved block refused")
	}
	if r := e2.ProductionRefusedForBlock(view, sealedA.Hash()); r != "" {
		t.Fatalf("propose of the reserved block refused: %q", r)
	}
	if f.hs.SealedPushRefused(f.seal(f.child(parent, view+1, nil))) {
		t.Fatal("next view refused after the restart")
	}
}

// The ordinary flow: seal, push (reserves), propose the same block, then
// build the next view.
func TestP1SealPushProposeSameBlockUnaffected(t *testing.T) {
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

	if r := e.ProductionRefused(view); r != "" {
		t.Fatalf("trigger refused: %q", r)
	}
	sealed, err := sealFor(t, f, f.child(parent, view, nil))
	if err != nil {
		t.Fatal(err)
	}
	if f.hs.SealedPushRefused(sealed.Header()) {
		t.Fatal("push refused")
	}
	if f.hs.SealedPushRefused(sealed.Header()) {
		t.Fatal("second push of the same block refused")
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: sealed.Hash()}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != sealed.Hash() || p.View != view {
		t.Fatalf("pushed block not proposed: %+v", p)
	}
	if f.hs.SealedPushRefused(sealed.Header()) {
		t.Fatal("re-push after the proposal refused")
	}
	if r := e.ProductionRefused(view + 1); r != "" {
		t.Fatalf("next view refused: %q", r)
	}
	if _, err := sealFor(t, f, f.child(parent, view+1, nil)); err != nil {
		t.Fatalf("next view not sealed: %v", err)
	}
}

// The seal reservation round-trips, is monotonic, refuses a conflicting
// hash in one view, and leaves records without it in the earlier layout.
func TestSealReservationPersistence(t *testing.T) {
	db := memdb.NewTestDB(t)
	save := func(st *ConsensusState) error {
		return db.Update(context.Background(), func(tx kv.RwTx) error { return SaveConsensusState(tx, st) })
	}
	load := func() *ConsensusState {
		var st *ConsensusState
		if err := db.View(context.Background(), func(tx kv.Tx) error {
			var err error
			st, err = LoadConsensusState(tx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return st
	}
	raw := func() []byte {
		var v []byte
		if err := db.View(context.Background(), func(tx kv.Tx) error {
			got, err := tx.GetOne(modules.HotStuffState, hotstuffStateKey)
			v = append([]byte(nil), got...)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return v
	}
	base := func() *ConsensusState {
		return &ConsensusState{View: 7, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()}
	}

	if err := save(base()); err != nil {
		t.Fatal(err)
	}
	plain := len(raw())
	if st := load(); st.SealReservedView != 0 {
		t.Fatalf("reservation from nowhere: %d", st.SealReservedView)
	}

	h := types.Hash{0xE1}
	st := base()
	st.SealReservedView, st.SealReservedHash = 7, h
	if err := save(st); err != nil {
		t.Fatal(err)
	}
	if got := load(); got.SealReservedView != 7 || got.SealReservedHash != h {
		t.Fatalf("round trip: (%d, %x)", got.SealReservedView, got.SealReservedHash[:2])
	}
	// Layout: entry section with empty tc/jc/qc, then the reservation slot.
	if n := len(raw()); n != plain+4+4+4+4+40 {
		t.Fatalf("record size %d, want %d", n, plain+56)
	}
	// A stale snapshot without the reservation does not erase it.
	if err := save(base()); err != nil {
		t.Fatal(err)
	}
	if got := load(); got.SealReservedView != 7 || got.SealReservedHash != h {
		t.Fatal("reservation withdrawn by a stale write")
	}
	// A second block reserved for the same view is refused.
	st = base()
	st.SealReservedView, st.SealReservedHash = 7, types.Hash{0xE2}
	if err := save(st); err == nil {
		t.Fatal("two different blocks reserved for one view")
	}
	// A truncated reservation is corruption.
	full := raw()
	if _, err := decodeConsensusStateV2(full[:len(full)-1]); err == nil {
		t.Fatal("truncated reservation decoded")
	}
	// Without the trailing reservation slot the record still decodes (the
	// layout an earlier writer produces), as zero.
	if got, err := decodeConsensusStateV2(full[:len(full)-44]); err != nil || got.SealReservedView != 0 {
		t.Fatalf("record without the reservation: %v, view %d", err, got.SealReservedView)
	}
}

// TestP1PushRefusedForUndecodableView: an own sealed block whose header view
// does not decode cannot be reserved, so the push gate refuses it.
func TestP1PushRefusedForUndecodableView(t *testing.T) {
	f := newP1Fixture(t)
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	parent := f.chainOf(1)[1]
	hdr := f.child(parent, 3, nil)
	hdr.Extra = []byte{0x01, 0x02}
	before := productionRefusedCount("view_undecodable", "push")
	if !f.hs.SealedPushRefused(hdr) {
		t.Fatal("pushed an own block whose view does not decode")
	}
	if productionRefusedCount("view_undecodable", "push")-before != 1 {
		t.Fatal("refusal not counted")
	}
}
