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

// Journal-less without the flag: no vote, Timeouts still go out, and the
// abstention survives a restart; the operator floor then unblocks.
func TestAM43NoVoteUntilKnob(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	e, out := am43Start(t, setup, base, -1)
	if am43VotesAt(t, e, out, setup, 20, GenesisQC(), 0xB0) {
		t.Fatal("voted without a journal or an operator floor")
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
		t.Fatal("restart without the flag stopped abstaining")
	}
	if am43VotesAt(t, e2, out2, setup, 21, GenesisQC(), 0xB1) {
		t.Fatal("restarted node voted without the flag")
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

// The directory of the vote store is there, its database file is gone. The
// first refused start leaves an empty database behind; that must not make a
// later start go through, whether the store is asked for or not.
func TestAM43VoteStoreFileGoneRefusedAtEveryStart(t *testing.T) {
	for _, requested := range []bool{false, true} {
		setup := newTestSetup(t, 4)
		db := memdb.NewTestDB(t)
		path := filepath.Join(t.TempDir(), "votes")
		s, _, _ := prepareVoteStore(t, setup, db, path, true)
		s.cancel()
		s.closeVoteStore()
		files, err := os.ReadDir(path)
		if err != nil || len(files) == 0 {
			t.Fatalf("no vote store files: %v", err)
		}
		for _, f := range files {
			if err := os.Remove(filepath.Join(path, f.Name())); err != nil {
				t.Fatal(err)
			}
		}
		for start := 1; start <= 3; start++ {
			e, _ := newTestEngine(t, setup, 0)
			next := NewService(&HotStuff{engine: e}, nil, db, "test", "test")
			if err := next.ConfigureVoteStore(path, types.Hash{42}, requested); err != nil {
				t.Fatal(err)
			}
			err := next.openVoteStore()
			next.closeVoteStore()
			next.cancel()
			if err == nil {
				t.Fatalf("requested %v: start %d accepted without the vote record", requested, start)
			}
		}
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

// Interim rule: without the flag a journal-less node never votes or
// proposes, whatever the network shows it (gossip is no floor source), and
// keeps sending Timeouts. With the flag it votes above the floor, and the
// floor survives a restart without the flag.
func TestAM43AbstainsWithoutFlag(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	e, out := am43Start(t, setup, base, -1)
	if st := am43Load(t, base); st == nil || !st.VoteFloorPending {
		t.Fatalf("abstention not journalled at start: %+v", st)
	}
	// Timeouts from every other member carrying real QCs set no floor.
	for sender := 1; sender < 4; sender++ {
		qc := buildPaperTestQC(t, setup, 3, types.Hash{0x40, 3}).Clone()
		_ = am38Deliver(t, e, am38Timeout(setup, e, e.CurrentView(), sender, qc))
	}
	if floor, pending := e.VoteFloor(); floor != 0 || !pending {
		t.Fatalf("gossip set a floor: %d pending %v", floor, pending)
	}
	justify := buildPaperTestQC(t, setup, 3, types.Hash{0x40, 3}).Clone()
	for v := ViewNumber(4); v < 40; v++ {
		if LeaderForView(v, setup.vs) == 0 {
			e7aAdvance(t, e, v)
			drainOutputs(out)
			e.rememberImported(types.Hash{0xF0, byte(v)}, justify.BlockHash)
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: types.Hash{0xF0, byte(v)}}); err != nil {
				t.Fatal(err)
			}
			if countOutputs(drainOutputs(out), OutputBroadcast, MsgProposal) != 0 {
				t.Fatalf("proposed in view %d while abstaining", v)
			}
			continue
		}
		if am43VotesAt(t, e, out, setup, v, justify, 0xF1) {
			t.Fatalf("voted in view %d while abstaining", v)
		}
		e7aPrepareQC(t, e, setup, v, types.Hash{0xF1, byte(v)})
		if countOutputs(drainOutputs(out), OutputSendToValidator, MsgCommitVote) != 0 {
			t.Fatalf("commit-voted in view %d while abstaining", v)
		}
		// The refused PrepareQC still raises the lock (AM38 item 1, v1.3.1
		// G2(a)); the next proposal justifies with it.
		justify = buildPaperTestQC(t, setup, v, types.Hash{0xF1, byte(v)}).Clone()
		if v%7 == 0 {
			if err := timeoutNow(e); err != nil {
				t.Fatal(err)
			}
			if countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout) != 1 {
				t.Fatalf("no Timeout in view %d while abstaining", v)
			}
		}
	}

	// With the flag: floor 50, a vote above it; the floor is journalled and
	// a later restart without the flag keeps it.
	e2, out2 := am43Start(t, setup, base, 50)
	if am43VotesAt(t, e2, out2, setup, 50, justify, 0xF2) {
		t.Fatal("voted at the operator floor")
	}
	if !am43VotesAt(t, e2, out2, setup, 51, justify, 0xF3) {
		t.Fatal("no vote above the operator floor")
	}
	e3, _ := am43Start(t, setup, base, -1)
	if floor, pending := e3.VoteFloor(); floor != 50 || pending {
		t.Fatalf("after restart without the flag: floor %d pending %v, want 50", floor, pending)
	}
}

// The record a replay writes (lock, committed QC, abstention pending) is no
// vote journal: a member rebuilt from it abstains, also after a restart,
// until an operator floor ends that for good.
func TestAM43ReplayRecordAbstainsUntilFloor(t *testing.T) {
	setup := newTestSetup(t, 4)
	const h, floor ViewNumber = 100, 103
	base, _ := newTestServiceWithDB(t, setup)
	qc := *buildPaperTestCommitQC(t, setup, h, types.Hash{0xAE})
	restartSaveJournal(t, base, &ConsensusState{View: h + 1, LockedQC: qc, LastCommittedQC: qc, VoteFloorPending: true})
	for i := 0; i < 2; i++ {
		e, out := am43Start(t, setup, base, -1)
		if _, pending := e.VoteFloor(); !pending {
			t.Fatalf("start %d without a floor does not abstain", i)
		}
		if am43VotesAt(t, e, out, setup, h+5, qc, 0xF1) {
			t.Fatalf("start %d voted without a floor", i)
		}
	}
	for i, op := range []int64{int64(floor), -1} {
		e, _ := am43Start(t, setup, base, op)
		if got, pending := e.VoteFloor(); pending || got != floor {
			t.Fatalf("start %d: floor %d pending %v, want %d", i, got, pending, floor)
		}
	}
	if st := am43Load(t, base); st.LockedQC.View != h || st.LastCommittedQC.View != h {
		t.Fatalf("lock or committed QC lost: %+v", st)
	}
}
