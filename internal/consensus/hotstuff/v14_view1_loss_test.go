// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	logv3 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
)

// TestViewOneSignatureSurvivesTheLossOfOneCopy: a new chain whose member
// signed only in view 1, the view a fresh engine starts in, so that neither
// the view nor a certificate shows the signature. One copy of its record is
// lost and the member starts again with floor 0. The start is refused, or the
// signature is read back from the other copy.
func TestViewOneSignatureSurvivesTheLossOfOneCopy(t *testing.T) {
	const view = ViewNumber(1)
	signed := types.Hash{0x01}
	setup := newTestSetup(t, 4)
	start := func(t *testing.T, db kv.RwDB, path string) (*Service, *ConsensusEngine, error) {
		t.Helper()
		e, _ := newTestEngine(t, setup, 0)
		e.SetSelfAddress(setup.validators[0].Address)
		s := NewService(&HotStuff{engine: e}, nil, db, "test", "test")
		t.Cleanup(func() { s.cancel(); s.closeVoteStore() })
		if err := s.ConfigureVoteStore(path, types.Hash{42}, true); err != nil {
			t.Fatal(err)
		}
		if err := s.SetOperatorVoteFloor(0); err != nil {
			t.Fatal(err)
		}
		if err := s.openVoteStore(); err != nil {
			return s, e, err
		}
		if err := s.recoverState(); err != nil {
			return s, e, err
		}
		return s, e, s.seedVoteStore()
	}
	drop := func(t *testing.T, db kv.RwDB) {
		t.Helper()
		if err := db.Update(context.Background(), func(tx kv.RwTx) error {
			return tx.Delete(modules.HotStuffState, hotstuffStateKey)
		}); err != nil {
			t.Fatal(err)
		}
	}
	signatures := []struct {
		name string
		set  func(*ConsensusState)
		held func(*ConsensusEngine) bool
	}{
		{"vote", func(st *ConsensusState) { st.LastVotedView, st.LastVotedHash = view, signed },
			func(e *ConsensusEngine) bool {
				v, h, _, _ := e.roundState.VoteCommitments()
				return v == view && h == signed
			}},
		{"Timeout", func(st *ConsensusState) { st.HighestTimeoutView = view },
			func(e *ConsensusEngine) bool { return e.roundState.HighestTimeoutView() == view }},
	}
	losses := []struct {
		name    string
		lose    func(t *testing.T, db kv.RwDB, path string)
		refused bool
	}{
		{"vote store", func(t *testing.T, _ kv.RwDB, path string) {
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"record in the vote store", func(t *testing.T, _ kv.RwDB, path string) {
			db, err := mdbx.NewMDBX(logv3.New()).Path(path).WithTableCfg(func(kv.TableCfg) kv.TableCfg {
				return kv.TableCfg{modules.HotStuffState: kv.TableCfgItem{}}
			}).Open(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			drop(t, db)
		}, true},
		{"record in the chain database", func(t *testing.T, db kv.RwDB, _ string) { drop(t, db) }, false},
		{"nothing", func(*testing.T, kv.RwDB, string) {}, false},
	}
	for _, sig := range signatures {
		for _, loss := range losses {
			t.Run(sig.name+", lost: "+loss.name, func(t *testing.T) {
				db, path := memdb.NewTestDB(t), filepath.Join(t.TempDir(), "votes")
				s, e, err := start(t, db, path)
				if err != nil {
					t.Fatal(err)
				}
				e.mu.Lock()
				e.captureVoteEpoch = true
				st := e.snapshotState()
				e.mu.Unlock()
				if st.View != view {
					t.Fatalf("a new chain starts in view %d", st.View)
				}
				sig.set(st)
				if err := s.JournalVote(st); err != nil {
					t.Fatal(err)
				}
				s.cancel()
				s.closeVoteStore()

				loss.lose(t, db, path)
				_, e, err = start(t, db, path)
				if loss.refused {
					if err == nil {
						t.Fatal("floor 0 accepted without the record")
					}
					t.Log("refused:", err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if !sig.held(e) {
					t.Fatal("the signature of view 1 is forgotten")
				}
			})
		}
	}
}
