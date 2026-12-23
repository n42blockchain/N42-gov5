// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM43 rule 7 with an existing journal: an operator floor above the
// journalled one is on disk before recovery returns, so a crash before the
// node's next consensus record does not lose it.

package hotstuff

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

// floorSeed is a journal with every vote guard set and the given floor.
func floorSeed(t *testing.T, setup *testSetup, floor ViewNumber, pending bool) *ConsensusState {
	t.Helper()
	b9, b8 := types.Hash{0x09}, types.Hash{0x08}
	return &ConsensusState{
		View: 11, ConsecutiveTimeouts: 2,
		LockedQC: *buildPaperTestQC(t, setup, 9, b9), LastCommittedQC: *buildPaperTestCommitQC(t, setup, 8, b8),
		LastVotedView: 10, LastVotedHash: types.Hash{0x0A},
		LastCommitVotedView: 9, LastCommitVotedHash: b9,
		HighestTimeoutView: 10,
		SealReservedView:   7, SealReservedHash: types.Hash{0x07},
		VoteFloor: floor, VoteFloorPending: pending,
	}
}

func floorRaw(t *testing.T, db kv.RoDB) []byte {
	t.Helper()
	var raw []byte
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		v, err := tx.GetOne(modules.HotStuffState, hotstuffStateKey)
		raw = bytes.Clone(v)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return raw
}

func floorOf(t *testing.T, db kv.RoDB) (ViewNumber, bool) {
	t.Helper()
	st := journalDecode(t, floorRaw(t, db))
	return st.VoteFloor, st.VoteFloorPending
}

// Crash right after recovery (no consensus action at all): a start without
// the flag still has the floor.
func TestAM43OperatorFloorJournalledWithExistingJournal(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	seed := floorSeed(t, setup, 0, false)
	restartSaveJournal(t, base, seed)
	am43Start(t, setup, base, 50)

	e, out := am43Start(t, setup, base, -1)
	if floor, pending := e.VoteFloor(); floor != 50 || pending {
		t.Fatalf("restart without the flag: floor %d pending %v, want 50", floor, pending)
	}
	if am43VotesAt(t, e, out, setup, 50, seed.LockedQC, 0xA0) {
		t.Fatal("voted at the operator floor after the restart")
	}
	if !am43VotesAt(t, e, out, setup, 51, seed.LockedQC, 0xA1) {
		t.Fatal("no vote above the operator floor after the restart")
	}
}

// Only the floor changes in the record; a second start with the same flag,
// a lower one or none leaves the record as it is.
func TestAM43OperatorFloorJournalKeepsRecord(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	restartSaveJournal(t, base, floorSeed(t, setup, 20, false))
	want := floorSeed(t, setup, 20, false)
	before := floorRaw(t, base.db)
	for _, op := range []int64{-1, 0, 5, 20} {
		e, _ := am43Start(t, setup, base, op)
		if floor, pending := e.VoteFloor(); floor != 20 || pending {
			t.Fatalf("operator floor %d: floor %d pending %v, want 20", op, floor, pending)
		}
		if !bytes.Equal(floorRaw(t, base.db), before) {
			t.Fatalf("operator floor %d changed the record", op)
		}
	}
	want.VoteFloor = 50
	raised := journalRaw(t, want)
	for _, op := range []int64{50, 50, 5, -1} {
		am43Start(t, setup, base, op)
		if !bytes.Equal(floorRaw(t, base.db), raised) {
			t.Fatalf("operator floor %d: the record differs from the seed in more than the floor", op)
		}
	}
}

// An abstention in the journal: without a floor it stays; an operator floor
// ends it on disk at once and changes nothing else. Zero is for a member that
// still waits in view 1.
func TestAM43OperatorFloorJournalledAbstention(t *testing.T) {
	setup := newTestSetup(t, 4)
	for _, op := range []int64{0, 30} {
		seed := func(floor ViewNumber, pending bool) *ConsensusState {
			if op != 0 {
				return floorSeed(t, setup, floor, pending)
			}
			return &ConsensusState{View: 1, ConsecutiveTimeouts: 1, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(),
				HighestTimeoutView: 1, VoteFloor: floor, VoteFloorPending: pending}
		}
		base, _ := newTestServiceWithDB(t, setup)
		restartSaveJournal(t, base, seed(0, true))
		before := floorRaw(t, base.db)
		if e, _ := am43Start(t, setup, base, -1); !bytes.Equal(floorRaw(t, base.db), before) {
			t.Fatal("a start without a floor changed the abstaining record")
		} else if _, pending := e.VoteFloor(); !pending {
			t.Fatal("a start without a floor does not abstain")
		}
		am43Start(t, setup, base, op)
		if want := journalRaw(t, seed(ViewNumber(op), false)); !bytes.Equal(floorRaw(t, base.db), want) {
			t.Fatalf("operator floor %d: the record is not the seed with that floor and no abstention", op)
		}
		if e, _ := am43Start(t, setup, base, -1); true {
			if floor, pending := e.VoteFloor(); floor != ViewNumber(op) || pending {
				t.Fatalf("operator floor %d, restart without the flag: floor %d pending %v", op, floor, pending)
			}
		}
	}
}

// Without a journal the first record is written as before.
func TestAM43OperatorFloorNoJournalRecord(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	e, _ := am43Start(t, setup, base, 40)
	if !bytes.Equal(floorRaw(t, base.db), journalRaw(t, e.SnapshotState())) {
		t.Fatal("the first record is not the engine snapshot")
	}
	if floor, pending := floorOf(t, base.db); floor != 40 || pending {
		t.Fatalf("journalled floor %d pending %v, want 40", floor, pending)
	}
}

// Every optional field of the record survives the raise, byte for byte.
func TestRaiseJournalledVoteFloorKeepsEveryField(t *testing.T) {
	setup := detTestSetup(t, 4)
	want := downgradeState(t, setup)
	tc := p1TC(t, setup, 8, want.LockedQC)
	jc, err := FormJC([]*TimeoutMessage{p1FutureTimeout(setup, 1, 9), p1FutureTimeout(setup, 3, 11)})
	if err != nil {
		t.Fatal(err)
	}
	qc := p1QC(t, setup.keys, setup.vs, 10, types.Hash{0x0a}, H2V4VoteSigningMessage(p1TestIdentity, 10, types.Hash{0x0a}), 0, 1, 2)
	want.EntryTC, want.EntryJC, want.EntryQC = &tc, jc, &qc
	want.SealReservedView, want.SealReservedHash = 9, types.Hash{0x99}
	want.UnverifiedLockView, want.UnverifiedLockHash = want.LockedQC.View, want.LockedQC.BlockHash
	want.UnverifiedCommitView, want.UnverifiedCommitHash = want.LastCommittedQC.View, want.LastCommittedQC.BlockHash

	db := memdb.NewTestDB(t)
	raise := func(floor ViewNumber) error {
		return db.Update(context.Background(), func(tx kv.RwTx) error { return RaiseJournalledVoteFloor(tx, floor) })
	}
	if err := raise(60); err == nil {
		t.Fatal("raised the floor of a missing record")
	}
	if err := db.Update(context.Background(), func(tx kv.RwTx) error { return SaveConsensusState(tx, want) }); err != nil {
		t.Fatal(err)
	}
	for _, floor := range []ViewNumber{60, 60, 3} {
		if err := raise(floor); err != nil {
			t.Fatal(err)
		}
		want.VoteFloor = 60
		if !bytes.Equal(floorRaw(t, db), journalRaw(t, want)) {
			t.Fatalf("raise to %d: the record differs in more than the floor", floor)
		}
	}
}

// failingFloorDB fails every write transaction; reads work.
type failingFloorDB struct{ kv.RwDB }

func (failingFloorDB) Update(context.Context, func(kv.RwTx) error) error {
	return context.DeadlineExceeded
}

// A failed floor write fails Start before the vote journal is installed.
func TestAM43OperatorFloorWriteFailureFailsStart(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	restartSaveJournal(t, base, floorSeed(t, setup, 0, false))
	before := floorRaw(t, base.db)
	e, out := newTestEngine(t, setup, 0)
	s := NewService(&HotStuff{engine: e}, nil, failingFloorDB{base.db}, "test", "test")
	defer s.cancel()
	if err := s.SetOperatorVoteFloor(50); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err == nil || !strings.Contains(err.Error(), "journal AM43 vote floor 50") {
		t.Fatalf("Start with a failing floor write: %v", err)
	}
	if e.voteJournal != nil {
		t.Fatal("a refused start installed the vote journal")
	}
	if n := len(drainOutputs(out)); n != 0 {
		t.Fatalf("a refused start emitted %d outputs", n)
	}
	if !bytes.Equal(floorRaw(t, base.db), before) {
		t.Fatal("a refused start changed the record")
	}
}

// floorVoteStoreService opens the separate vote store and recovers, up to
// but not including seedVoteStore. floor < 0: no flag.
func floorVoteStoreService(t *testing.T, setup *testSetup, db kv.RwDB, path string, floor int64) (*Service, *ConsensusEngine) {
	t.Helper()
	e, _ := newTestEngine(t, setup, 0)
	e.SetSelfAddress(setup.validators[0].Address)
	s := NewService(&HotStuff{engine: e}, nil, db, "test", "test")
	t.Cleanup(func() { s.cancel(); s.closeVoteStore() })
	if err := s.ConfigureVoteStore(path, types.Hash{42}, true); err != nil {
		t.Fatal(err)
	}
	if floor >= 0 {
		if err := s.SetOperatorVoteFloor(uint64(floor)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.openVoteStore(); err != nil {
		t.Fatal(err)
	}
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	return s, e
}

// With the separate vote store: the floor is in both stores before the vote
// journal is installed, and a crash on either side of seedVoteStore keeps it.
func TestAM43OperatorFloorSeparateVoteStore(t *testing.T) {
	for _, seeded := range []bool{false, true} {
		name := "crash before the vote store is seeded"
		if seeded {
			name = "crash after the vote store is seeded"
		}
		t.Run(name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			db := memdb.NewTestDB(t)
			path := filepath.Join(t.TempDir(), "votes")
			crash := func(s *Service) { s.cancel(); s.closeVoteStore() }

			// An existing journal in both stores, the vote store ahead.
			s, e, _ := prepareVoteStore(t, setup, db, path, true)
			st := floorSeed(t, setup, 0, false)
			e.mu.Lock()
			st.VoteEpoch = e.snapshotVoteEpoch()
			e.mu.Unlock()
			if err := s.JournalVote(st); err != nil {
				t.Fatal(err)
			}
			crash(s)

			s, _ = floorVoteStoreService(t, setup, db, path, 50)
			if floor, _ := floorOf(t, db); floor != 50 {
				t.Fatalf("chaindata floor %d after recovery, want 50", floor)
			}
			if seeded {
				if err := s.seedVoteStore(); err != nil {
					t.Fatal(err)
				}
				if floor, _ := floorOf(t, s.voteDB); floor != 50 {
					t.Fatalf("vote store floor %d after seeding, want 50", floor)
				}
			}
			crash(s)

			s, e = floorVoteStoreService(t, setup, db, path, -1)
			if floor, pending := e.VoteFloor(); floor != 50 || pending {
				t.Fatalf("restart without the flag: floor %d pending %v, want 50", floor, pending)
			}
			got := journalDecode(t, floorRaw(t, db))
			if got.View != st.View || got.LastVotedView != st.LastVotedView || got.LastVotedHash != st.LastVotedHash ||
				got.LastCommitVotedView != st.LastCommitVotedView || got.LastCommitVotedHash != st.LastCommitVotedHash ||
				got.HighestTimeoutView != st.HighestTimeoutView || got.LockedQC.View != st.LockedQC.View ||
				got.LastCommittedQC.View != st.LastCommittedQC.View || got.SealReservedView != st.SealReservedView {
				t.Fatalf("record changed: %+v", got)
			}
			// A failed copy into the vote store fails the start as well.
			voteDB := s.voteDB
			s.voteDB = failingVoteDB{voteDB}
			if err := s.seedVoteStore(); err == nil {
				t.Fatal("start went on without the floor in the vote store")
			}
			s.voteDB = voteDB
		})
	}
}
