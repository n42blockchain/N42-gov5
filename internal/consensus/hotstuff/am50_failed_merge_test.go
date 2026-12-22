// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Review N1/N2: a committed QC that FAILED its check (kind-3 mark) is no
// monotonic floor in the record merge. A later valid commit QC for the same
// view replaces it -- also one for the same block (N2) -- and retires the
// mark, instead of making every state write fail. A failed QC never
// replaces one that is not failed, and an unmarked conflicting pair still
// errors.

package hotstuff

import (
	"bytes"
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

func am50FailedRecord(c QuorumCertificate) *ConsensusState {
	return &ConsensusState{View: 5, LockedQC: GenesisQC(), LastCommittedQC: c,
		FailedCommitView: c.View, FailedCommitHash: c.BlockHash}
}

func am50Save2(t *testing.T, db kv.RwDB, st *ConsensusState) error {
	t.Helper()
	return db.Update(context.Background(), func(tx kv.RwTx) error { return SaveConsensusState(tx, st) })
}

// The reviewer's scenario: restart with a forged C (view 8, block X) ->
// failed, not installed -> catch-up -> the real C' (view 8, block Y) is
// committed -> the vote journal write succeeds and the node votes; the
// record holds C' and no failed mark.
func TestAM50ValidCommitReplacesAFailedCommitAtTheSameView(t *testing.T) {
	setup := newTestSetup(t, 4)
	c := am50ForgedC(t, setup) // view 8, signed over 0xC8, claims 0xC9
	db := memdb.NewTestDB(t)
	saveState(t, db, &ConsensusState{View: 5, LockedQC: GenesisQC(), LastCommittedQC: c})
	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	if rec := loadState(t, db); rec.FailedCommitView != c.View {
		t.Fatal("setup: C not marked failed")
	}
	real := *buildPaperTestCommitQC(t, setup, 8, types.Hash{0xC8})
	e := env.e
	e.mu.Lock()
	if err := e.advanceToView(12); err != nil {
		t.Fatal(err)
	}
	e.roundState.Commit(real)
	drainOutputs(env.out)
	// The Round-1 vote is journalled before it is sent (AM35): this is the
	// state write the failed C used to break.
	if err := e.journalPrepareVote(12, types.Hash{0xB2}); err != nil {
		t.Fatalf("vote journal write failed: the node is mute: %v", err)
	}
	if err := e.sendVote(12, types.Hash{0xB2}); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	if n := am50Sent(env.out, MsgVote); n != 1 {
		t.Fatalf("%d votes: the node is mute after the valid commit", n)
	}
	rec := loadState(t, db)
	if rec.LastCommittedQC.BlockHash != real.BlockHash || rec.FailedCommitView != 0 || rec.LastVotedView != 12 {
		t.Fatalf("record C %x failed mark %d voted %d", rec.LastCommittedQC.BlockHash, rec.FailedCommitView, rec.LastVotedView)
	}
	// And the next restart installs C'.
	env, err = am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := am50Installed(env.e); got.BlockHash != real.BlockHash {
		t.Fatalf("restart installed %x, want C'", got.BlockHash)
	}
}

func TestAM50FailedCommitMergeRules(t *testing.T) {
	x, y := monotonicTestQC(8, 0x0a), monotonicTestQC(8, 0x0b)
	t.Run("valid state QC replaces the failed record QC", func(t *testing.T) {
		db := memdb.NewTestDB(t)
		saveState(t, db, am50FailedRecord(x))
		// The in-memory snapshot still carries the mark of the on-disk QC.
		st := &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: y, FailedCommitView: x.View, FailedCommitHash: x.BlockHash}
		if err := am50Save2(t, db, st); err != nil {
			t.Fatalf("state write failed: %v", err)
		}
		if rec := loadState(t, db); rec.LastCommittedQC.BlockHash != y.BlockHash || rec.FailedCommitView != 0 {
			t.Fatalf("record %+v", rec)
		}
	})
	t.Run("a failed QC never replaces a valid one", func(t *testing.T) {
		db := memdb.NewTestDB(t)
		saveState(t, db, &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: y})
		// e.g. a vote store still holding the failed record, merged into chaindata.
		if err := am50Save2(t, db, am50FailedRecord(x)); err != nil {
			t.Fatalf("merge failed: %v", err)
		}
		if rec := loadState(t, db); rec.LastCommittedQC.BlockHash != y.BlockHash || rec.FailedCommitView != 0 {
			t.Fatalf("failed QC replaced the valid one: %+v", rec)
		}
	})
	t.Run("unmarked conflicting pair still errors", func(t *testing.T) {
		db := memdb.NewTestDB(t)
		saveState(t, db, &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: x})
		if err := am50Save2(t, db, &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: y}); err == nil {
			t.Fatal("conflicting unmarked committed QCs merged")
		}
	})
	t.Run("unverified (kind 2) conflicting pair still errors", func(t *testing.T) {
		db := memdb.NewTestDB(t)
		saveState(t, db, &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: x,
			UnverifiedCommitView: x.View, UnverifiedCommitHash: x.BlockHash})
		if err := am50Save2(t, db, &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: y}); err == nil {
			t.Fatal("an unverified QC was replaced like a failed one")
		}
	})
	t.Run("a lower valid QC keeps the higher failed QC and its mark", func(t *testing.T) {
		db := memdb.NewTestDB(t)
		saveState(t, db, am50FailedRecord(x))
		low := monotonicTestQC(6, 0x06)
		if err := am50Save2(t, db, &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: low,
			FailedCommitView: x.View, FailedCommitHash: x.BlockHash}); err != nil {
			t.Fatal(err)
		}
		if rec := loadState(t, db); rec.LastCommittedQC.BlockHash != x.BlockHash || rec.FailedCommitView != x.View {
			t.Fatalf("record %+v", rec)
		}
	})
}

// Review N2: the failed QC had a corrupted signature but the right view and
// block. A valid QC for the same block (another signature) replaces it and
// retires the mark, in the record and in memory.
func TestAM50ValidQCForTheSameBlockRetiresTheFailedMark(t *testing.T) {
	setup := newTestSetup(t, 4)
	real := *buildPaperTestCommitQC(t, setup, 8, types.Hash{0xC8})
	bad := real
	bad.AggregateSignature = bytes.Repeat([]byte{0x01}, len(real.AggregateSignature))
	db := memdb.NewTestDB(t)
	saveState(t, db, &ConsensusState{View: 5, LockedQC: GenesisQC(), LastCommittedQC: bad})
	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	if rec := loadState(t, db); rec.FailedCommitView != 8 {
		t.Fatal("setup: the corrupted QC is not marked failed")
	}
	env.e.mu.Lock()
	env.e.roundState.Commit(real)
	snap := env.e.snapshotState()
	env.e.mu.Unlock()
	if snap.FailedCommitView != 0 {
		t.Fatal("in-memory failed mark not retired by a valid QC for the same block")
	}
	if err := am50Save2(t, db, snap); err != nil {
		t.Fatal(err)
	}
	rec := loadState(t, db)
	if !bytes.Equal(rec.LastCommittedQC.AggregateSignature, real.AggregateSignature) || rec.FailedCommitView != 0 {
		t.Fatalf("record keeps the corrupted QC or its mark: failed %d", rec.FailedCommitView)
	}
	if env, err = am50Start(t, setup, db, ""); err != nil {
		t.Fatal(err)
	}
	if got := am50Installed(env.e); got.View != 8 {
		t.Fatal("the valid QC for the failed block is not installed after a restart")
	}
}

// Review R3-1 (the reviewer's probe TestZZReviewStaleSnapshotRecondemnsSameBlockQC):
// the state hook takes its snapshot under e.mu but writes it later, so a
// snapshot taken BEFORE the valid C' (same view and block as the failed C,
// another signature) was installed -- still carrying the failed mark -- can
// reach disk after the fresh one. It must not put the kind-3 mark back onto
// C'; C' stays installable after a restart.
func TestAM50StaleSnapshotDoesNotRecondemnTheSameBlockQC(t *testing.T) {
	setup := newTestSetup(t, 4)
	real := *buildPaperTestCommitQC(t, setup, 8, types.Hash{0xC8})
	bad := real
	bad.AggregateSignature = bytes.Repeat([]byte{0x01}, len(real.AggregateSignature))
	db := memdb.NewTestDB(t)
	saveState(t, db, &ConsensusState{View: 5, LockedQC: GenesisQC(), LastCommittedQC: bad})
	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	env.e.mu.Lock()
	stale := env.e.snapshotState()
	env.e.roundState.Commit(real)
	fresh := env.e.snapshotState()
	env.e.mu.Unlock()
	if stale.FailedCommitView != 8 || stale.LastCommittedQC.View >= 8 {
		t.Fatalf("setup: stale snapshot C view %d mark %d", stale.LastCommittedQC.View, stale.FailedCommitView)
	}
	if err := am50Save2(t, db, fresh); err != nil {
		t.Fatal(err)
	}
	if err := am50Save2(t, db, stale); err != nil {
		t.Fatal(err)
	}
	env.e.mu.Lock()
	fresh2 := env.e.snapshotState()
	env.e.mu.Unlock()
	if err := am50Save2(t, db, fresh2); err != nil {
		t.Fatal(err)
	}
	rec := loadState(t, db)
	if !bytes.Equal(rec.LastCommittedQC.AggregateSignature, real.AggregateSignature) {
		t.Fatal("record does not hold the valid C'")
	}
	if rec.FailedCommitView != 0 {
		t.Fatalf("stale snapshot re-condemned the valid same-block QC (mark view %d)", rec.FailedCommitView)
	}
	if env, err = am50Start(t, setup, db, ""); err != nil {
		t.Fatal(err)
	}
	if got := am50Installed(env.e); got.View != 8 {
		t.Fatal("the valid C' is not installed after a restart")
	}
}

// Review R3-4: a kind-2 C (its set unknown at restart) that FAILS the
// runtime re-check once the set is known is uninstalled in memory; the next
// state write must put the kind-3 mark onto the C the record still holds,
// although the in-memory snapshot no longer holds that C. A restart then
// never installs it.
func TestAM50RuntimeRecheckFailureMarksTheRecordQCFailed(t *testing.T) {
	setup := newTestSetup(t, 4)
	lockView := am50LockView(t, setup)
	c := *buildPaperTestCommitQC(t, setup, lockView, types.Hash{0xC0})
	c.AggregateSignature = bytes.Repeat([]byte{0x01}, len(c.AggregateSignature))
	db := memdb.NewTestDB(t)
	saveState(t, db, &ConsensusState{View: lockView - 2, ConsecutiveTimeouts: 2, LockedQC: GenesisQC(), LastCommittedQC: c})
	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, committed := am50Marks(env.e); !committed {
		t.Fatal("setup: C not marked unverified")
	}
	if rec := loadState(t, db); rec.FailedCommitView != 0 {
		t.Fatal("setup: C already marked failed")
	}
	env.e.mu.Lock()
	if err := env.e.epochManager.RestoreActiveSet(2, setup.validators, setup.f); err != nil {
		t.Fatal(err)
	}
	env.e.mu.Unlock()
	if err := env.e.ProcessEvent(ConsensusEvent{Type: EventBlockRejected, Hash: types.Hash{0xee}}); err != nil {
		t.Fatal(err)
	}
	env.e.mu.Lock()
	installed := env.e.roundState.LastCommittedQC().View
	snap := env.e.snapshotState()
	env.e.mu.Unlock()
	if installed != 0 || snap.FailedCommitView != c.View {
		t.Fatalf("setup: re-check did not fail C (installed %d, mark %d)", installed, snap.FailedCommitView)
	}
	if err := am50Save2(t, db, snap); err != nil {
		t.Fatal(err)
	}
	rec := loadState(t, db)
	if !sameQC(&rec.LastCommittedQC, &c) || rec.FailedCommitView != c.View || rec.FailedCommitHash != c.BlockHash {
		t.Fatalf("record C view %d, failed mark %d: the runtime failure is not on disk", rec.LastCommittedQC.View, rec.FailedCommitView)
	}
	if env, err = am50Start(t, setup, db, ""); err != nil {
		t.Fatal(err)
	}
	if got := am50Installed(env.e); got.View != 0 {
		t.Fatalf("the failed C is installed after a restart at view %d", got.View)
	}
}

// Review R3-2: the vote store and chaindata hold different C at the same
// view and one side is marked failed. The unmarked side wins, the merge
// does not refuse, and the replacement is reported (WARN + counter).
func TestAM50StoreDivergenceOnAFailedCommitIsReported(t *testing.T) {
	x, y := monotonicTestQC(8, 0x0a), monotonicTestQC(8, 0x0b)
	for _, failedOnDisk := range []bool{true, false} {
		db := memdb.NewTestDB(t)
		valid := &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: y}
		first, second := am50FailedRecord(x), valid
		if !failedOnDisk {
			first, second = valid, am50FailedRecord(x)
		}
		saveState(t, db, first)
		before := metricFailedCommitReplaced.Get()
		if err := am50Save2(t, db, second); err != nil {
			t.Fatalf("failedOnDisk=%v: merge refused: %v", failedOnDisk, err)
		}
		if rec := loadState(t, db); rec.LastCommittedQC.BlockHash != y.BlockHash || rec.FailedCommitView != 0 {
			t.Fatalf("failedOnDisk=%v: record %+v", failedOnDisk, rec)
		}
		if got := metricFailedCommitReplaced.Get(); got != before+1 {
			t.Fatalf("failedOnDisk=%v: replacement not reported (%d -> %d)", failedOnDisk, before, got)
		}
	}
	// A replacement at a higher view is the normal monotonic case: silent.
	db := memdb.NewTestDB(t)
	saveState(t, db, am50FailedRecord(x))
	before := metricFailedCommitReplaced.Get()
	if err := am50Save2(t, db, &ConsensusState{View: 10, LockedQC: GenesisQC(), LastCommittedQC: monotonicTestQC(9, 0x0c)}); err != nil {
		t.Fatal(err)
	}
	if metricFailedCommitReplaced.Get() != before {
		t.Fatal("a higher-view replacement was reported as a same-view divergence")
	}
}

// A committed QC that failed its check decides nothing: it must not clear an
// undecided commit below it, whichever record holds which. A good one does.
func TestAM50FailedCommitKeepsTheUndecidedOne(t *testing.T) {
	setup := newTestSetup(t, 4)
	c := *buildPaperTestCommitQC(t, setup, 10, types.Hash{0xC1})
	u := buildPaperTestCommitQC(t, setup, 6, types.Hash{0xC2})
	undecided := &ConsensusState{View: 11, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), UndecidedCommit: u}
	failed := am50FailedRecord(c)
	good := &ConsensusState{View: 11, LockedQC: c, LastCommittedQC: c}
	for _, tc := range []struct {
		name        string
		state, prev *ConsensusState
		kept        bool
	}{
		{"failed on disk", undecided, failed, true},
		{"failed in the snapshot", failed, undecided, true},
		{"good on disk", undecided, good, false},
		{"good in the snapshot", good, undecided, false},
	} {
		m, err := mergeConsensusStates(tc.state, tc.prev)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if kept := m.UndecidedCommit != nil; kept != tc.kept {
			t.Errorf("%s: undecided commit kept %v, want %v (committed %d, failed mark %d)",
				tc.name, kept, tc.kept, m.LastCommittedQC.View, m.FailedCommitView)
		}
	}
}
