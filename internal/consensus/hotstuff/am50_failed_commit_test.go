// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Review F3: a committed QC C checked against its exact set that FAILS
// falls back to V (AM48 1.5b) and is never installed:
// not at the first restart, not at a later one once the view has passed
// it, not as a profile-1 persisted lock, and it never keeps a valid later
// commit QC from being installed.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// am50ForgedC is a commit QC at view 8 (epoch 0, exactly known) whose
// signature is over another block.
func am50ForgedC(t *testing.T, setup *testSetup) QuorumCertificate {
	c := *buildPaperTestCommitQC(t, setup, 8, types.Hash{0xC8})
	c.BlockHash = types.Hash{0xC9}
	return c
}

func am50Installed(e *ConsensusEngine) QuorumCertificate {
	e.mu.Lock()
	defer e.mu.Unlock()
	return *e.roundState.LastCommittedQC()
}

func TestAM50FailedCommittedQCIsNeverInstalled(t *testing.T) {
	setup := newTestSetup(t, 4)
	c := am50ForgedC(t, setup)
	db := memdb.NewTestDB(t)
	saveState(t, db, &ConsensusState{View: 5, LockedQC: GenesisQC(), LastCommittedQC: c})

	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatalf("start refused (no C refusal in gov5): %v", err)
	}
	if got := env.e.CurrentView(); got != 5 {
		t.Fatalf("view %d, want the fall-back to V = 5", got)
	}
	if got := am50Installed(env.e); got.View != 0 {
		t.Fatalf("failed C installed at view %d", got.View)
	}
	rec := loadState(t, db)
	if rec.FailedCommitView != c.View || rec.FailedCommitHash != c.BlockHash {
		t.Fatalf("failed mark not journalled with C: %+v", rec)
	}

	// The node moves past C.view, the record keeps C (the merge never
	// lowers it) and its failed mark rides the snapshot.
	env.e.mu.Lock()
	if err := env.e.advanceToView(12); err != nil {
		t.Fatal(err)
	}
	snap := env.e.snapshotState()
	env.e.mu.Unlock()
	saveState(t, db, snap)
	rec = loadState(t, db)
	if rec.View != 12 || rec.LastCommittedQC.View != c.View || rec.FailedCommitView != c.View {
		t.Fatalf("record view %d C %d failed %d", rec.View, rec.LastCommittedQC.View, rec.FailedCommitView)
	}

	// Second restart: C.view < V, so nothing would re-check it; the mark
	// keeps it out.
	env, err = am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := am50Installed(env.e); got.View != 0 {
		t.Fatalf("second restart installed the failed C at view %d", got.View)
	}
}

// Liveness: a valid commit QC below the failed C's view is installed, and
// the node produces again.
func TestAM50FailedCommittedQCDoesNotFreezeTheCommitQC(t *testing.T) {
	setup := newTestSetup(t, 4)
	c := am50ForgedC(t, setup)
	// C (view 8) is above the valid C (view 6): installed, it would freeze
	// LastCommittedQC (only rises) and keep production refused.
	db := memdb.NewTestDB(t)
	saveState(t, db, &ConsensusState{View: 5, LockedQC: GenesisQC(), LastCommittedQC: c})
	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	valid := *buildPaperTestCommitQC(t, setup, 6, types.Hash{0x66})
	env.e.mu.Lock()
	env.e.roundState.Commit(valid)
	env.e.mu.Unlock()
	if got := am50Installed(env.e); got.View != 6 || got.BlockHash != valid.BlockHash {
		t.Fatalf("valid commit QC not installed: %+v", got)
	}
	if r := env.e.RestoreProductionRefused(); r != "" {
		t.Fatalf("production refused: %s", r)
	}
}

// The same at runtime: a C marked unverified at restore whose set becomes
// known and does not fit is uninstalled, and a valid commit QC replaces it.
func TestAM50CommittedQCFailingAtRuntimeIsUninstalled(t *testing.T) {
	setup := newTestSetup(t, 4)
	lockView := am50LockView(t, setup)
	c := *buildPaperTestCommitQC(t, setup, lockView, types.Hash{0xC0})
	db := memdb.NewTestDB(t)
	saveState(t, db, &ConsensusState{View: lockView - 2, LockedQC: GenesisQC(), LastCommittedQC: c})
	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatal(err)
	}
	e := env.e
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.epochManager.RestoreActiveSet(2, am50Bigger(t, setup), 2); err != nil {
		t.Fatal(err)
	}
	e.recheckRestoreMarksLocked()
	if e.restoreHalt != nil {
		t.Fatalf("a failed C stopped the node: %v", e.restoreHalt)
	}
	if got := e.roundState.LastCommittedQC(); got.View != 0 {
		t.Fatalf("failed C still installed at view %d", got.View)
	}
	if snap := e.snapshotState(); snap.FailedCommitView != c.View {
		t.Fatal("failed mark not carried by the snapshot")
	}
	valid := *buildPaperTestCommitQC(t, setup, lockView-3, types.Hash{0x67})
	e.roundState.Commit(valid)
	if got := e.roundState.LastCommittedQC(); got.View != valid.View {
		t.Fatal("valid commit QC not installed after the failed one")
	}
}

// Profile 1: the failed C never becomes the persisted lock
// (persistableLock raises the lock to the installed C).
func TestAM50FailedCommittedQCNotAProfile1Lock(t *testing.T) {
	setup := newTestSetup(t, 4)
	h := types.Hash{0x7d}
	c := p1QC(t, setup.keys, setup.vs, 9, h, H2V4CommitSigningMessage(p1TestIdentity, 9, h, types.Hash{}), 0, 1, 2)
	c.BlockHash = types.Hash{0x7e} // signed over another block
	db := memdb.NewTestDB(t)
	saveState(t, db, &ConsensusState{View: 5, LockedQC: GenesisQC(), LastCommittedQC: c, HighestTimeoutView: 1})
	e, _ := newP1Engine(t, setup, 0)
	s := &Service{engine: &HotStuff{engine: e}, db: db, ctx: t.Context()}
	if err := s.recoverState(); err != nil {
		t.Fatalf("profile-1 start with a failed C refused (no C refusal in gov5): %v", err)
	}
	e.mu.Lock()
	lock := e.persistableLock()
	snap := e.snapshotState()
	e.mu.Unlock()
	if lock.View == c.View || snap.LockedQC.View == c.View {
		t.Fatalf("failed C became the profile-1 persisted lock (view %d)", lock.View)
	}
	// A profile-1 restart with the failed mark is not refused either.
	e2, _ := newP1Engine(t, setup, 0)
	s2 := &Service{engine: &HotStuff{engine: e2}, db: db, ctx: t.Context()}
	if err := s2.recoverState(); err != nil {
		t.Fatalf("second profile-1 start: %v", err)
	}
}
