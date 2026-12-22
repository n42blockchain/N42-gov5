// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM50 "unverified at restore" marks in the consensus record: they live in
// the record of the QC they name (design lesson 2), survive the monotonic
// merge while that QC is kept, and are dropped by a higher QC.

package hotstuff

import (
	"bytes"
	"context"
	"testing"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

func am50MarkedState(lockView, commitView ViewNumber) *ConsensusState {
	l, c := monotonicTestQC(lockView, 0x11), monotonicTestQC(commitView, 0x22)
	return &ConsensusState{
		View: lockView + 1, LockedQC: l, LastCommittedQC: c,
		UnverifiedLockView: l.View, UnverifiedLockHash: l.BlockHash,
		UnverifiedCommitView: c.View, UnverifiedCommitHash: c.BlockHash,
	}
}

func TestAM50MarksRoundTripInTheLockRecord(t *testing.T) {
	db := memdb.NewTestDB(t)
	st := am50MarkedState(9, 7)
	saveState(t, db, st)
	got := loadState(t, db)
	if got.UnverifiedLockView != 9 || got.UnverifiedLockHash != st.LockedQC.BlockHash ||
		got.UnverifiedCommitView != 7 || got.UnverifiedCommitHash != st.LastCommittedQC.BlockHash {
		t.Fatalf("marks not round-tripped: %+v", got)
	}
	// Only the lock marked, no seal reservation: the empty seal slot is
	// written so the marks slot has its place.
	only := am50MarkedState(9, 7)
	only.UnverifiedCommitView, only.UnverifiedCommitHash = 0, [32]byte{}
	db2 := memdb.NewTestDB(t)
	saveState(t, db2, only)
	if got := loadState(t, db2); got.UnverifiedLockView != 9 || got.UnverifiedCommitView != 0 || got.SealReservedView != 0 {
		t.Fatalf("lock-only mark: %+v", got)
	}
}

func TestAM50MarkNamingAnotherQCIsNotWritten(t *testing.T) {
	db := memdb.NewTestDB(t)
	st := am50MarkedState(9, 7)
	st.UnverifiedLockHash[0] ^= 0xff // names another block
	st.UnverifiedCommitView = 6      // names another view
	saveState(t, db, st)
	if got := loadState(t, db); got.UnverifiedLockView != 0 || got.UnverifiedCommitView != 0 {
		t.Fatalf("a mark naming no QC of the record was written: %+v", got)
	}
	// A record without marks encodes exactly as before the marks existed.
	plain := am50MarkedState(9, 7)
	plain.UnverifiedLockView, plain.UnverifiedCommitView = 0, 0
	var a, b []byte
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := writeConsensusState(tx, plain); err != nil {
			return err
		}
		a, _ = tx.GetOne(modules.HotStuffState, hotstuffStateKey)
		a = bytes.Clone(a)
		if err := writeConsensusState(tx, st); err != nil {
			return err
		}
		b, _ = tx.GetOne(modules.HotStuffState, hotstuffStateKey)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("non-naming marks changed the encoding")
	}
}

func TestAM50MarkSurvivesAStaleWriteAndDropsWithAHigherQC(t *testing.T) {
	db := memdb.NewTestDB(t)
	saveState(t, db, am50MarkedState(9, 7))

	// A stale snapshot of the same lock without the mark keeps the mark.
	stale := am50MarkedState(9, 7)
	stale.UnverifiedLockView, stale.UnverifiedCommitView = 0, 0
	saveState(t, db, stale)
	if got := loadState(t, db); got.UnverifiedLockView != 9 || got.UnverifiedCommitView != 7 {
		t.Fatalf("a stale write dropped the marks: %+v", got)
	}
	// A lower lock (older snapshot) keeps the higher marked lock and its mark.
	older := &ConsensusState{View: 5, LockedQC: monotonicTestQC(4, 0x33), LastCommittedQC: monotonicTestQC(3, 0x44)}
	saveState(t, db, older)
	if got := loadState(t, db); got.LockedQC.View != 9 || got.UnverifiedLockView != 9 {
		t.Fatalf("an older write lost the marked lock: %+v", got)
	}
	// A higher lock replaces L: its mark goes with it. C keeps its mark.
	higher := &ConsensusState{View: 12, LockedQC: monotonicTestQC(11, 0x55), LastCommittedQC: monotonicTestQC(7, 0x22)}
	saveState(t, db, higher)
	got := loadState(t, db)
	if got.LockedQC.View != 11 || got.UnverifiedLockView != 0 {
		t.Fatalf("the mark outlived its lock: %+v", got)
	}
	if got.UnverifiedCommitView != 7 {
		t.Fatalf("the committed-QC mark was dropped while C is kept: %+v", got)
	}
}

func TestAM50MarksSlotStrictDecode(t *testing.T) {
	for name, mark := range map[string][]byte{
		"bad length": make([]byte, restoreMarkLen-1),
		"bad kind":   append([]byte{3}, make([]byte, restoreMarkLen-1)...),
		"zero view":  append([]byte{restoreMarkKindLock}, make([]byte, restoreMarkLen-1)...),
	} {
		t.Run(name, func(t *testing.T) {
			if err := decodeRestoreMarks(&ConsensusState{}, mark); err == nil {
				t.Fatal("decoded")
			}
		})
	}
	twice := encodeRestoreMarks(am50MarkedState(9, 7))
	twice = append(twice[:restoreMarkLen], twice[:restoreMarkLen]...) // the lock twice
	if err := decodeRestoreMarks(&ConsensusState{}, twice); err == nil {
		t.Fatal("a duplicated mark decoded")
	}
}
