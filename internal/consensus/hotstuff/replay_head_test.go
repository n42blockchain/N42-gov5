// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

// rhState is the record that a replay with head qc writes.
func rhState(qc QuorumCertificate) *ConsensusState {
	return &ConsensusState{View: qc.View + 1, LockedQC: qc, LastCommittedQC: qc, VoteFloorPending: true}
}

func rhHead(t *testing.T, db kv.RwDB) (head *ReplayHead) {
	t.Helper()
	if err := db.View(context.Background(), func(tx kv.Tx) (err error) {
		head, err = LoadReplayHead(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return head
}

// rhSave writes the batch of a replay whose head is block number of view number.
func rhSave(t *testing.T, setup *testSetup, db kv.RwDB, number uint64, block types.Hash) (marked bool) {
	t.Helper()
	if err := db.Update(context.Background(), func(tx kv.RwTx) (err error) {
		marked, err = SaveReplayState(tx, number, rhState(p1CommitQC(t, setup, p1TestIdentity, number, block)))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return marked
}

// The mark follows the head of the replay from batch to batch.
func TestReplayMarkNamesTheHead(t *testing.T) {
	setup, db := newTestSetup(t, 4), memdb.NewTestDB(t)
	if head := rhHead(t, db); head != nil {
		t.Fatalf("a mark in an empty database: %+v", head)
	}
	for _, n := range []uint64{5, 9} {
		block := types.Hash{byte(n)}
		if !rhSave(t, setup, db, n, block) {
			t.Fatalf("head %d not marked", n)
		}
		head, st := rhHead(t, db), loadState(t, db)
		if head == nil || head.Number != n || !sameCertified(&head.QC, &st.LastCommittedQC) || head.QC.BlockHash != block {
			t.Fatalf("mark %+v at head %d", head, n)
		}
		if !st.onlyReplayed() || !head.Unused(st) || !st.VoteFloorPending || st.VoteFloorZero {
			t.Fatalf("the replay's own record at head %d: %+v", n, st)
		}
	}
	if err := db.Update(context.Background(), func(tx kv.RwTx) error { return tx.Put(modules.HotStuffState, replayHeadKey, []byte{1, 2}) }); err != nil {
		t.Fatal(err)
	}
	if err := db.View(context.Background(), func(tx kv.Tx) error { _, err := LoadReplayHead(tx); return err }); err == nil {
		t.Fatal("a damaged mark was read")
	}
}

// A replay marks neither a record without a mark nor one that a member used,
// and takes a mark away that is there.
func TestReplayDoesNotMarkAMembersRecord(t *testing.T) {
	setup := newTestSetup(t, 4)
	b5 := types.Hash{5}
	for name, use := range map[string]func(*ConsensusState){
		"vote":            func(st *ConsensusState) { st.LastVotedView, st.LastVotedHash = 3, b5 },
		"commit vote":     func(st *ConsensusState) { st.LastCommitVotedView, st.LastCommitVotedHash = 3, b5 },
		"timeout":         func(st *ConsensusState) { st.HighestTimeoutView = 3 },
		"released block":  func(st *ConsensusState) { st.SealReservedView, st.SealReservedHash = 3, b5 },
		"floor":           func(st *ConsensusState) { st.VoteFloor, st.VoteFloorPending = 7, false },
		"collected floor": func(st *ConsensusState) { st.LeastVoteFloor = 7 },
		"given floor":     func(st *ConsensusState) { st.LeastVoteFloor, st.VoteFloorGiven = 7, true },
		"floor 0":         func(st *ConsensusState) { st.VoteFloorZero, st.VoteFloorPending = true, false },
		"later view":      func(st *ConsensusState) { st.View = 8 },
		"other lock":      func(st *ConsensusState) { st.LockedQC = GenesisQC() },
		"later entry TC": func(st *ConsensusState) {
			tc := p1TC(t, setup, 6, GenesisQC())
			st.EntryTC = &tc
		},
		"later entry QC": func(st *ConsensusState) {
			qc := p1VoteQC(t, setup, p1TestIdentity, 6, types.Hash{6})
			st.EntryQC = &qc
		},
		"undecided commit": func(st *ConsensusState) {
			qc := p1CommitQC(t, setup, p1TestIdentity, 6, types.Hash{6})
			st.UndecidedCommit = &qc
		},
		"restore mark": func(st *ConsensusState) { st.UnverifiedLockView, st.UnverifiedLockHash = 5, b5 },
	} {
		t.Run(name, func(t *testing.T) {
			db := memdb.NewTestDB(t)
			rhSave(t, setup, db, 5, b5)
			st := loadState(t, db)
			use(st)
			if st.onlyReplayed() || rhHead(t, db).Unused(st) {
				t.Fatal("passes for a replay's record")
			}
			if err := db.Update(context.Background(), func(tx kv.RwTx) error { return writeConsensusState(tx, st) }); err != nil {
				t.Fatal(err)
			}
			if rhSave(t, setup, db, 9, types.Hash{9}) || rhHead(t, db) != nil {
				t.Fatal("marked")
			}
			if st := loadState(t, db); st.LastCommittedQC.View != 9 || st.VoteFloorZero {
				t.Fatalf("record at view %d, floor 0 %v, want the new head", st.LastCommittedQC.View, st.VoteFloorZero)
			}
		})
	}
	for name, change := range map[string]func(kv.RwTx) error{
		"mark without a record": func(tx kv.RwTx) error { return tx.Delete(modules.HotStuffState, hotstuffStateKey) },
		"mark of another head": func(tx kv.RwTx) error {
			return writeConsensusState(tx, rhState(p1CommitQC(t, setup, p1TestIdentity, 6, types.Hash{6})))
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := memdb.NewTestDB(t)
			rhSave(t, setup, db, 5, b5)
			if err := db.Update(context.Background(), change); err != nil {
				t.Fatal(err)
			}
			if rhSave(t, setup, db, 9, types.Hash{9}) || rhHead(t, db) != nil {
				t.Fatal("marked")
			}
		})
	}
	t.Run("no mark", func(t *testing.T) {
		db := memdb.NewTestDB(t)
		saveState(t, db, rhState(p1CommitQC(t, setup, p1TestIdentity, 5, b5)))
		if rhSave(t, setup, db, 9, types.Hash{9}) || rhHead(t, db) != nil {
			t.Fatal("marked")
		}
	})
}
