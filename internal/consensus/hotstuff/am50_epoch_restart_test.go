// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM50-1c (i) through the real start path (Service.Start with the
// independent vote store: openVoteStore, recoverState, seedVoteStore): a
// set carried forward, or staged for another epoch, never becomes exact by
// passing through a persisted record (review F1, F2).

package hotstuff

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/params"
)

// am50RealNode is a started (native, epochs of 10) validator 0 on db, with
// the independent vote store at voteDir and the AM50 marker in dataDir.
type am50RealNode struct {
	h *HotStuff
	s *Service
}

func am50RealStart(t *testing.T, setup *testSetup, db kv.RwDB, voteDir, dataDir string) (*am50RealNode, error) {
	t.Helper()
	cfg := &params.HotStuffConfig{BaseTimeout: 60000, MaxTimeout: 600000, EpochLength: am50EpochLength}
	for _, v := range setup.validators {
		cfg.Validators = append(cfg.Validators, params.HotStuffValidatorConfig{
			Address: v.Address.Hex(),
			BLSKey:  "0x" + hex.EncodeToString(v.PublicKey.Marshal()),
		})
	}
	h := New(cfg, &params.ChainConfig{ChainID: big.NewInt(1)})
	h.SetDataDir(dataDir)
	h.Authorize(setup.validators[0].Address, setup.keys[0])
	if err := h.InitEngineFromConfig(); err != nil {
		t.Fatalf("InitEngineFromConfig: %v", err)
	}
	t.Cleanup(h.cancel)
	p0, _ := hsTMocknetPair(t)
	s := NewService(h, p0, db, "/n42/test/hotstuff_consensus", "/n42/test/hotstuff_rpc")
	if err := s.ConfigureVoteStore(voteDir, types.Hash{0x50}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		s.cancel()
		return &am50RealNode{h, s}, err
	}
	return &am50RealNode{h, s}, nil
}

// crash stops the node without the final persist of Stop.
func (n *am50RealNode) crash() {
	n.s.cancel()
	n.s.wg.Wait()
	n.s.closeVoteStore()
}

func am50ActiveRecord(t *testing.T, db kv.RwDB) (uint64, int, bool) {
	t.Helper()
	var (
		epoch      uint64
		vals       []ValidatorInfo
		activation bool
	)
	if err := db.View(context.Background(), func(tx kv.Tx) (err error) {
		epoch, vals, _, activation, _, err = LoadActiveEpochRecord(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return epoch, len(vals), activation
}

// Review F1, the reviewer's scenario: active record {epoch 1, 7 members},
// a lock at view 23 (epoch 2, carried) signed by 4, persisted view 21. The
// first start marks the lock. Its seedVoteStore must not persist the
// carried epoch 2 as the set's epoch, so the second start still finds the
// set carried, still marks the lock, writes no marker and starts.
func TestAM50CarriedSetStaysCarriedAcrossVoteStoreRestarts(t *testing.T) {
	setup := newTestSetup(t, 4)
	lockView := am50LockView(t, setup)
	st, _ := am50Record(t, setup, lockView)
	db := memdb.NewTestDB(t)
	saveState(t, db, st)
	am50Save(t, db, func(tx kv.RwTx) error { return SaveActiveEpoch(tx, 1, am50Bigger(t, setup), 2) })
	voteDir := filepath.Join(t.TempDir(), "hotstuff-votes")
	dataDir := t.TempDir()

	for restart := 1; restart <= 2; restart++ {
		n, err := am50RealStart(t, setup, db, voteDir, dataDir)
		if err != nil {
			t.Fatalf("restart %d refused: %v", restart, err)
		}
		if lock, _ := n.h.Engine().RestoreMarks(); !lock {
			t.Fatalf("restart %d: the carried lock is not marked", restart)
		}
		if got := n.h.Engine().CurrentView(); got != lockView+1 {
			t.Fatalf("restart %d: view %d, want %d", restart, got, lockView+1)
		}
		n.crash()
		if epoch, size, _ := am50ActiveRecord(t, db); epoch != 1 || size != 7 {
			t.Fatalf("restart %d: active record now {epoch %d, %d members}, want the activation epoch 1", restart, epoch, size)
		}
		if err := CheckRestoreFailureMarker(dataDir); err != nil {
			t.Fatalf("restart %d left a failure marker: %v", restart, err)
		}
	}
}

// Review F1, legacy input: an active record without the AM50 activation
// tag (written before AM50, or by an older binary) restores the set but
// never makes it exact, even for the epoch it names.
func TestAM50UntaggedActiveRecordIsNeverExact(t *testing.T) {
	setup := newTestSetup(t, 4)
	lockView := am50LockView(t, setup)
	st, _ := am50Record(t, setup, lockView)
	db := memdb.NewTestDB(t)
	saveState(t, db, st)
	am50Save(t, db, func(tx kv.RwTx) error {
		return SaveActiveEpochRecord(tx, 2, am50Bigger(t, setup), 2, false)
	})
	env, err := am50Start(t, setup, db, "")
	if err != nil {
		t.Fatalf("an untagged record made a carried set authoritative: %v", err)
	}
	if lock, _ := am50Marks(env.e); !lock {
		t.Fatal("lock not marked")
	}
	// The tagged record of the same epoch is exact: checked and failed.
	am50Save(t, db, func(tx kv.RwTx) error { return SaveActiveEpoch(tx, 2, am50Bigger(t, setup), 2) })
	if _, err := am50Start(t, setup, db, ""); !errors.Is(err, ErrRestoreLockFailed) {
		t.Fatalf("tagged record of the lock's epoch: %v", err)
	}
}

// Review F2, the reviewer's scenario: active {1, S4}, staged {3, S7}, a
// lock at view 23 (epoch 2) above V = 21. S7 is staged for epoch 3, not for
// the lock's epoch 2: the lock is marked, the start is not refused, and S7
// stays staged for epoch 3 (it is not activated at epoch 2).
func TestAM50StagedSetIsExactOnlyForItsOwnEpoch(t *testing.T) {
	setup := newTestSetup(t, 4)
	lockView := am50LockView(t, setup)
	st, _ := am50Record(t, setup, lockView)
	for _, real := range []bool{false, true} {
		name := "recoverState"
		if real {
			name = "Service.Start"
		}
		t.Run(name, func(t *testing.T) {
			db := memdb.NewTestDB(t)
			saveState(t, db, st)
			am50Save(t, db, func(tx kv.RwTx) error {
				if err := SaveActiveEpoch(tx, 1, setup.validators, setup.f); err != nil {
					return err
				}
				return SaveStagedEpoch(tx, 3, am50Bigger(t, setup), 2)
			})
			var e *ConsensusEngine
			if real {
				n, err := am50RealStart(t, setup, db, filepath.Join(t.TempDir(), "votes"), t.TempDir())
				if err != nil {
					t.Fatalf("start refused: %v", err)
				}
				t.Cleanup(n.crash)
				e = n.h.Engine()
			} else {
				env, err := am50Start(t, setup, db, "")
				if err != nil {
					t.Fatalf("start refused: %v", err)
				}
				e = env.e
			}
			if lock, _ := e.RestoreMarks(); !lock {
				t.Fatal("lock not marked")
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			em := e.epochManager
			if em.CurrentEpoch() != 2 || em.CurrentValidatorSet().Len() != 4 || !em.HasStagedNext() || em.nextSetEpoch != 3 {
				t.Fatalf("epoch %d set %d staged %v for %d: S7 must stay staged for epoch 3",
					em.CurrentEpoch(), em.CurrentValidatorSet().Len(), em.HasStagedNext(), em.nextSetEpoch)
			}
			if _, ok := em.ExactValidatorSetForView(uint64(lockView)); ok {
				t.Fatal("epoch 2 is exact")
			}
			if vs, ok := em.ExactValidatorSetForView(31); !ok || vs.Len() != 7 {
				t.Fatal("the staged set is not exact for its own epoch 3")
			}
		})
	}
}

// Review F2 at runtime: a staged set restored for an epoch further ahead is
// not activated at the next boundary, and its record keeps its epoch.
func TestAM50StagedRecordKeepsItsEpoch(t *testing.T) {
	setup := newTestSetup(t, 4)
	em := NewEpochManagerWithLength(setup.vs, am50EpochLength)
	em.SeedCurrentEpoch(21) // epoch 2
	em.RestoreStagedEpoch(4, am50Bigger(t, setup), 2)
	if epoch, _, _, ok := em.StagedEpochInfo(); !ok || epoch != 4 {
		t.Fatalf("staged record epoch %d, want 4", epoch)
	}
	if _, ok := em.ExactValidatorSetForView(41); ok {
		t.Fatal("a set staged for epoch 4 is exact while epoch 3 is next")
	}
	if em.AdvanceEpoch(31) {
		t.Fatal("a set staged for epoch 4 was activated at epoch 3")
	}
	if em.CurrentEpoch() != 3 || !em.HasStagedNext() {
		t.Fatal("epoch 3 did not carry")
	}
	if vs, ok := em.ExactValidatorSetForView(41); !ok || vs.Len() != 7 {
		t.Fatal("staged set not exact for epoch 4 once it is next")
	}
	if !em.AdvanceEpoch(41) || em.CurrentValidatorSet().Len() != 7 {
		t.Fatal("staged set not activated at its own epoch")
	}
	if _, ok := em.ExactValidatorSetForView(45); !ok {
		t.Fatal("activated set not exact in its activation epoch")
	}
}
