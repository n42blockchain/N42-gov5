// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM43 (MIXED_PRODUCTION_STANDARD): a validator that starts without its
// consensus journal casts no vote until it knows W0 (the highest verified
// certificate view from 2f+1 distinct other members), then none at or below
// W0+2. Timeouts are still sent. The operator floor sets it directly.

package hotstuff

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// am43Start recovers validator 0 behind a Service over base's db, applying
// the operator floor first when operatorFloor >= 0, as node start does.
func am43Start(t *testing.T, setup *testSetup, base *Service, operatorFloor int64) (*ConsensusEngine, chan EngineOutput) {
	t.Helper()
	s, e, out := e7aService(t, setup, base)
	if operatorFloor >= 0 {
		if err := s.SetOperatorVoteFloor(uint64(operatorFloor)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.recoverState(); err != nil {
		t.Fatalf("recoverState: %v", err)
	}
	return e, out
}

func am43Load(t *testing.T, base *Service) *ConsensusState {
	t.Helper()
	var st *ConsensusState
	if err := base.db.View(context.Background(), func(tx kv.Tx) error {
		var err error
		st, err = LoadConsensusState(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return st
}

// am43VotesAt moves e to view and delivers a proposal justified by justify;
// it reports whether a Round-1 vote was sent.
func am43VotesAt(t *testing.T, e *ConsensusEngine, out chan EngineOutput, setup *testSetup, view ViewNumber, justify QuorumCertificate, tag byte) bool {
	t.Helper()
	e7aAdvance(t, e, view)
	drainOutputs(out)
	e7aProposeJustified(t, e, setup, view, types.Hash{tag, byte(view)}, true, justify)
	v := findVote(drainOutputs(out))
	return v != nil && v.View == view
}

func am43Cert(t *testing.T, e *ConsensusEngine, setup *testSetup, sender int, highQCView ViewNumber) {
	t.Helper()
	qc := GenesisQC()
	if highQCView > 0 {
		qc = buildPaperTestQC(t, setup, highQCView, types.Hash{0x40, byte(highQCView)}).Clone()
	}
	if err := am38Deliver(t, e, am38Timeout(setup, e, e.CurrentView(), sender, qc)); err != nil {
		t.Fatalf("deliver timeout from %d: %v", sender, err)
	}
}

// No journal plus certificates from 2f+1 others: floor W0+2, persisted; no
// vote at or below it, a vote above it; the floor survives a restart.
func TestAM43FloorFromW0(t *testing.T) {
	setup := newTestSetup(t, 4) // f = 1: W0 needs 3 other members
	base, _ := newTestServiceWithDB(t, setup)
	e, out := am43Start(t, setup, base, -1)
	if floor, pending := e.VoteFloor(); floor != 0 || !pending {
		t.Fatalf("no journal: floor %d pending %v, want collecting", floor, pending)
	}
	if st := am43Load(t, base); st == nil || !st.VoteFloorPending {
		t.Fatalf("pending collection not journalled at start: %+v", st)
	}
	// Two members are not enough; the third sets W0 = max = 5.
	am43Cert(t, e, setup, 1, 3)
	am43Cert(t, e, setup, 2, 5)
	if _, pending := e.VoteFloor(); !pending {
		t.Fatal("floor set from only 2 members")
	}
	am43Cert(t, e, setup, 3, 4)
	if floor, pending := e.VoteFloor(); floor != 7 || pending {
		t.Fatalf("floor %d pending %v, want 7 (W0 5 + 2)", floor, pending)
	}
	if st := am43Load(t, base); st.VoteFloor != 7 || st.VoteFloorPending {
		t.Fatalf("floor not journalled: %+v", st)
	}
	justify := buildPaperTestQC(t, setup, 5, types.Hash{0x40, 5}).Clone()
	if am43VotesAt(t, e, out, setup, 7, justify, 0xA0) {
		t.Fatal("voted at the floor (view 7)")
	}
	if !am43VotesAt(t, e, out, setup, 8, justify, 0xA1) {
		t.Fatal("no vote above the floor (view 8)")
	}

	// Restart: the journal now exists and carries the floor.
	e2, out2 := am43Start(t, setup, base, -1)
	if floor, pending := e2.VoteFloor(); floor != 7 || pending {
		t.Fatalf("after restart: floor %d pending %v, want 7", floor, pending)
	}
	if am43VotesAt(t, e2, out2, setup, 9, justify, 0xA2) == false {
		t.Fatal("restarted node refused a vote above its floor")
	}
}

// Fewer than 2f+1 others: no vote at all, Timeouts still go out, and the
// pending collection survives a restart; the operator floor then unblocks.
func TestAM43NoVoteUntilW0OrKnob(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	e, out := am43Start(t, setup, base, -1)
	am43Cert(t, e, setup, 1, 0)
	am43Cert(t, e, setup, 2, 0)
	if am43VotesAt(t, e, out, setup, 20, GenesisQC(), 0xB0) {
		t.Fatal("voted before W0 was known")
	}
	if err := timeoutNow(e); err != nil {
		t.Fatalf("timeout: %v", err)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 1 {
		t.Fatalf("Timeout not sent under the pending floor (%d)", n)
	}

	// Crash while collecting: the restart collects again, it is not a journal.
	e2, out2 := am43Start(t, setup, base, -1)
	if _, pending := e2.VoteFloor(); !pending {
		t.Fatal("restart during collection lost the pending state")
	}
	if am43VotesAt(t, e2, out2, setup, 21, GenesisQC(), 0xB1) {
		t.Fatal("restarted node voted before W0")
	}

	// The operator floor sets it directly.
	e3, out3 := am43Start(t, setup, base, 30)
	if floor, pending := e3.VoteFloor(); floor != 30 || pending {
		t.Fatalf("operator floor: %d pending %v", floor, pending)
	}
	if am43VotesAt(t, e3, out3, setup, 30, GenesisQC(), 0xB2) {
		t.Fatal("voted at the operator floor")
	}
	if !am43VotesAt(t, e3, out3, setup, 31, GenesisQC(), 0xB3) {
		t.Fatal("no vote above the operator floor")
	}
	if st := am43Load(t, base); st.VoteFloor != 30 || st.VoteFloorPending {
		t.Fatalf("operator floor not journalled: %+v", st)
	}
}

// The operator floor on a fresh datadir, and an invalid value refused.
func TestAM43OperatorFloorFreshAndInvalid(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	e, out := am43Start(t, setup, base, 3)
	if !am43VotesAt(t, e, out, setup, 4, GenesisQC(), 0xC0) {
		t.Fatal("no vote above a fresh operator floor")
	}
	if err := base.SetOperatorVoteFloor(^uint64(0)); err == nil {
		t.Fatal("vote floor 2^64-1 accepted")
	}
}

// An existing journal is unaffected (no floor, votes at once), and the
// operator floor never lowers a journalled floor.
func TestAM43ExistingJournal(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	seed := &ConsensusState{View: 1, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()}
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error { return SaveConsensusState(tx, seed) }); err != nil {
		t.Fatal(err)
	}
	e, out := am43Start(t, setup, base, -1)
	if floor, pending := e.VoteFloor(); floor != 0 || pending {
		t.Fatalf("existing journal: floor %d pending %v, want none", floor, pending)
	}
	if !am43VotesAt(t, e, out, setup, 2, GenesisQC(), 0xD0) {
		t.Fatal("node with a journal did not vote")
	}

	base2, _ := newTestServiceWithDB(t, setup)
	seed2 := &ConsensusState{View: 1, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloor: 10}
	if err := base2.db.Update(context.Background(), func(tx kv.RwTx) error { return SaveConsensusState(tx, seed2) }); err != nil {
		t.Fatal(err)
	}
	e2, out2 := am43Start(t, setup, base2, 5)
	if floor, _ := e2.VoteFloor(); floor != 10 {
		t.Fatalf("operator floor 5 lowered the journalled floor 10 to %d", floor)
	}
	if am43VotesAt(t, e2, out2, setup, 10, GenesisQC(), 0xD1) {
		t.Fatal("voted at the journalled floor")
	}
	e3, _ := am43Start(t, setup, base2, 50)
	if floor, _ := e3.VoteFloor(); floor != 50 {
		t.Fatalf("operator floor 50 above the journal: got %d", floor)
	}
}

// Members other than this node only: its own reports and forged senders do
// not count toward W0.
func TestAM43W0CountsOnlyAuthenticatedOthers(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	e, _ := am43Start(t, setup, base, -1)
	forged := am38Timeout(setup, e, e.CurrentView(), 1, GenesisQC())
	forged.Signature = setup.keys[2].Sign(e.timeoutSigningMessage(e.CurrentView())).Marshal()
	_ = am38Deliver(t, e, forged)
	am43Cert(t, e, setup, 2, 0)
	am43Cert(t, e, setup, 3, 0)
	e.mu.Lock()
	e.observeFloorCert(0, 9, 9) // self
	e.mu.Unlock()
	if _, pending := e.VoteFloor(); !pending {
		t.Fatal("W0 established from a forged sender or from itself")
	}
	am43Cert(t, e, setup, 1, 0)
	if floor, pending := e.VoteFloor(); floor != 2 || pending {
		t.Fatalf("fresh fleet: floor %d pending %v, want 2 (W0 0 + 2)", floor, pending)
	}
}

// AM43 rule 5: a partial consensus store refuses to start. Chaindata that
// references a separate vote store which is missing, and a vote store left
// next to chaindata that does not reference it, are both refused.
func TestAM43PartialStoreRefused(t *testing.T) {
	setup := newTestSetup(t, 4)
	db := memdb.NewTestDB(t)
	path := filepath.Join(t.TempDir(), "votes")
	s, _, _ := prepareVoteStore(t, setup, db, path, true)
	s.cancel()
	s.closeVoteStore()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	open := func(db kv.RwDB, requested bool) error {
		e, _ := newTestEngine(t, setup, 0)
		next := NewService(&HotStuff{engine: e}, nil, db, "test", "test")
		defer next.cancel()
		if err := next.ConfigureVoteStore(path, types.Hash{42}, requested); err != nil {
			t.Fatal(err)
		}
		err := next.openVoteStore()
		next.closeVoteStore()
		return err
	}
	if err := open(db, false); err == nil {
		t.Fatal("start accepted with the referenced vote store missing")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("the refused start created an empty vote store")
	}

	// The reverse: the vote store exists, fresh chaindata does not know it.
	path2 := filepath.Join(t.TempDir(), "votes")
	s2, _, _ := prepareVoteStore(t, setup, memdb.NewTestDB(t), path2, true)
	s2.cancel()
	s2.closeVoteStore()
	path = path2
	if err := open(memdb.NewTestDB(t), false); err == nil {
		t.Fatal("start ignored an unreferenced vote store")
	}
}

// A fresh key with operator floor 0 (it never signed) votes from view 1.
func TestAM43OperatorFloorZero(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	e, out := am43Start(t, setup, base, 0)
	if floor, pending := e.VoteFloor(); floor != 0 || pending {
		t.Fatalf("operator floor 0: floor %d pending %v", floor, pending)
	}
	v := e7aFollowerView(t, setup)
	if !am43VotesAt(t, e, out, setup, v, GenesisQC(), 0xE0) {
		t.Fatal("no vote with operator floor 0")
	}
}

// am43Report feeds one Timeout(signedView) from sender carrying a QC of
// certView to the W0 collection (0 = genesis QC).
func am43Report(t *testing.T, e *ConsensusEngine, setup *testSetup, sender int, signedView, certView ViewNumber) {
	t.Helper()
	qc := GenesisQC()
	if certView > 0 {
		qc = buildPaperTestQC(t, setup, certView, types.Hash{0x60, byte(certView)}).Clone()
	}
	tm := am38Timeout(setup, e, signedView, sender, qc)
	e.mu.Lock()
	e.observeFloorTimeout(tm)
	e.mu.Unlock()
}

// W0 integrity: a report counts only with a verified certificate of at
// least its signed view - 1; each member counts once with its best report;
// the floor is the highest counted certificate + 2.
func TestAM43W0ReportIntegrity(t *testing.T) {
	setup := newTestSetup(t, 4) // 2f+1 = 3 other members
	base, _ := newTestServiceWithDB(t, setup)
	e, _ := am43Start(t, setup, base, -1)
	pending := func() bool { _, p := e.VoteFloor(); return p }

	// Relay-swapped older QC: valid, but below the signed view - 1.
	am43Report(t, e, setup, 1, 9, 3)
	// A faulty member signs a huge view with an old certificate.
	am43Report(t, e, setup, 2, 1_000_000, 4)
	// Duplicate counted reports from one member count once.
	am43Report(t, e, setup, 3, 6, 5)
	am43Report(t, e, setup, 3, 7, 6)
	am43Report(t, e, setup, 3, 6, 5)
	if !pending() {
		t.Fatal("W0 established from ignored or duplicate reports")
	}
	// Member 1's untouched report arrives: counted.
	am43Report(t, e, setup, 1, 9, 8)
	if !pending() {
		t.Fatal("W0 established from two members")
	}
	// Member 2 with a consistent report; its huge signed view is not W0.
	am43Report(t, e, setup, 2, 5, 4)
	if floor, p := e.VoteFloor(); p || floor != 10 {
		t.Fatalf("floor %d pending %v, want 10 (max counted cert 8 + 2)", floor, p)
	}
}
