// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// TestVoteStoreLostAloneNeverAllowsASecondVote: a new chain, floor 0 left in
// the start command, a vote in view 16 and no block above genesis. The vote,
// the entry certificates and the lock are one value under one key, so no
// store keeps one of them without the others. With a separate vote store two
// copies of that value exist, and one can be lost alone:
//   - the vote store: the chain database still names it, so every start is
//     refused, with any floor;
//   - the chain database: the vote store is found, and the start is either
//     refused or reads the vote back from it.
func TestVoteStoreLostAloneNeverAllowsASecondVote(t *testing.T) {
	const view = ViewNumber(16)
	voted := types.Hash{0x16}
	setup := newTestSetup(t, 4)

	// start is the store part of Service.Start. floor < 0 gives no flag.
	start := func(t *testing.T, db kv.RwDB, path string, requested bool, floor int64) (*Service, *ConsensusEngine, error) {
		t.Helper()
		e, _ := newTestEngine(t, setup, 0)
		e.SetSelfAddress(setup.validators[0].Address)
		s := NewService(&HotStuff{engine: e}, nil, db, "test", "test")
		t.Cleanup(func() { s.cancel(); s.closeVoteStore() })
		if err := s.ConfigureVoteStore(path, types.Hash{42}, requested); err != nil {
			t.Fatal(err)
		}
		if floor >= 0 {
			if err := s.SetOperatorVoteFloor(uint64(floor)); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.openVoteStore(); err != nil {
			return s, e, err
		}
		if err := s.recoverState(); err != nil {
			return s, e, err
		}
		return s, e, s.seedVoteStore()
	}
	// votedNode returns the two stores of a member that voted in view 16. The
	// vote is in the vote store only, as after a kill.
	votedNode := func(t *testing.T) (kv.RwDB, string) {
		t.Helper()
		db, path := memdb.NewTestDB(t), filepath.Join(t.TempDir(), "votes")
		s, e, err := start(t, db, path, true, 0)
		if err != nil {
			t.Fatal(err)
		}
		e.mu.Lock()
		e.captureVoteEpoch = true
		st := e.snapshotState()
		e.mu.Unlock()
		st.View, st.LastVotedView, st.LastVotedHash = view, view, voted
		if err := s.JournalVote(st); err != nil {
			t.Fatal(err)
		}
		s.cancel()
		s.closeVoteStore()
		return db, path
	}

	for _, requested := range []bool{true, false} {
		for _, floor := range []int64{-1, 0, 1000} {
			name := fmt.Sprintf("requested %v floor %d", requested, floor)
			t.Run("vote store directory lost, "+name, func(t *testing.T) {
				db, path := votedNode(t)
				if err := os.RemoveAll(path); err != nil {
					t.Fatal(err)
				}
				if _, _, err := start(t, db, path, requested, floor); err == nil || !strings.Contains(err.Error(), "but it is missing") {
					t.Fatalf("start without the vote store: %v", err)
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("the refused start created a vote store: %v", err)
				}
			})
			t.Run("vote store files lost, "+name, func(t *testing.T) {
				db, path := votedNode(t)
				if err := os.RemoveAll(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				// Twice: the first start leaves an empty database behind.
				for i := 0; i < 2; i++ {
					s, _, err := start(t, db, path, requested, floor)
					if err == nil || !strings.Contains(err.Error(), "identity missing") {
						t.Fatalf("start %d with an empty vote store: %v", i, err)
					}
					s.cancel()
				}
			})
			t.Run("chain database lost, "+name, func(t *testing.T) {
				_, path := votedNode(t)
				_, e, err := start(t, memdb.NewTestDB(t), path, requested, floor)
				if !requested {
					if err == nil || !strings.Contains(err.Error(), "refusing to start without the journal") {
						t.Fatalf("start beside an unreferenced vote store: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if v, h, _, _ := e.roundState.VoteCommitments(); v != view || h != voted {
					t.Fatalf("last vote %d %x, want view %d", v, h[:4], view)
				}
				if _, pending := e.VoteFloor(); pending {
					t.Fatal("abstains although the vote record was found")
				}
			})
		}
	}
}
