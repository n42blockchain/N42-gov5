// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

func TestWriteBlockWithStateRejectsStaleQMDBSealBeforeOtherWrites(t *testing.T) {
	db := newRealignTestDB(t)
	liveRoot := commitment.NewQMDBRootComputer()
	bc := &BlockChain{ChainDB: db, ctx: context.Background()}
	bc.SetQMDBRootComputer(liveRoot)

	winningHash := types.Hash{0xAA}
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteQMDBApplied(tx, 11, winningHash)
	}); err != nil {
		t.Fatal(err)
	}

	stale := block.NewBlock(&block.Header{
		Number:     uint256.NewInt(11),
		ParentHash: types.Hash{0x10},
		Difficulty: uint256.NewInt(1),
	}, nil)
	ibs := state.New(nil)
	ibs.SetRootComputer(commitment.NewQMDBRootComputer()) // isolated miner tree

	_, err := bc.writeBlockWithState(stale, nil, ibs, nil, nil)
	if !errors.Is(err, ErrStaleSeal) {
		t.Fatalf("writeBlockWithState() error = %v, want ErrStaleSeal", err)
	}
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		if td, err := rawdb.ReadTd(tx, stale.Hash(), stale.Number64().Uint64()); err != nil {
			return err
		} else if td != nil {
			t.Fatalf("stale seal wrote total difficulty: %s", td)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAlignAppliedBranchWaitsForChainMutationLock(t *testing.T) {
	bc := &BlockChain{}
	bc.lock.Lock()

	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		done <- bc.AlignAppliedBranch(1, types.Hash{0xAA})
	}()
	<-started

	select {
	case err := <-done:
		bc.lock.Unlock()
		t.Fatalf("AlignAppliedBranch returned before the mutation lock was released: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	bc.lock.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("AlignAppliedBranch() error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("AlignAppliedBranch did not proceed after the mutation lock was released")
	}
}

// TestLeaderWriteRefusesARootTheLiveTreeDoesNotReproduce: the builder's tree is
// wrong. The leader's own write applies the block's changes to the live tree,
// finds another root and stores nothing. Without
// N42_PUSH_BEFORE_WRITE the worker sends a block only after this write, and
// forgets it when the write fails (TestRefusedOwnBlockIsNotKept).
func TestLeaderWriteRefusesARootTheLiveTreeDoesNotReproduce(t *testing.T) {
	addr := types.Address{0x01}
	dirty := func(nonce uint64) map[types.Address]*account.StateAccount {
		return map[types.Address]*account.StateAccount{addr: {Initialised: true, Nonce: nonce}}
	}
	for _, wrong := range []bool{true, false} {
		t.Run(fmt.Sprintf("builder tree wrong %v", wrong), func(t *testing.T) {
			db := newRealignTestDB(t)
			live, builder := commitment.NewQMDBRootComputer(), commitment.NewQMDBRootComputer()
			for _, rc := range []*commitment.QMDBRootComputer{live, builder} {
				rc.EnableUndoRecording()
				nonce := uint64(1)
				if wrong && rc == builder {
					nonce = 2
				}
				if _, err := rc.ComputeRoot(dirty(nonce), nil); err != nil {
					t.Fatal(err)
				}
			}
			live.TakeUndo()
			bc := &BlockChain{ChainDB: db, ctx: context.Background(), chainConfig: &params.ChainConfig{},
				engine: transferTestEngine{}}
			bc.SetQMDBRootComputer(live)
			bc.blockCache = newBlockLRU(4, 4, 0, 1)
			bc.tdCache, _ = lru.New[types.Hash, *uint256.Int](4)
			bc.futureBlocks, _ = lru.New[types.Hash, *block.Block](4)
			parent := types.Hash{0xAA}
			if err := db.Update(context.Background(), func(tx kv.RwTx) error {
				if err := rawdb.WriteTd(tx, parent, 10, uint256.NewInt(1)); err != nil {
					return err
				}
				return rawdb.WriteQMDBApplied(tx, 10, parent)
			}); err != nil {
				t.Fatal(err)
			}
			tx, err := db.BeginRo(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			ibs := state.New(state.NewPlainStateReader(tx))
			ibs.SetRootComputer(builder)
			ibs.BeginWriteSnapshot()
			ibs.BeginWriteCodes()
			ibs.SetNonce(types.Address{0x02}, 7)
			root := ibs.IntermediateRoot()
			blk := block.NewBlock(&block.Header{
				Number: uint256.NewInt(11), ParentHash: parent, Difficulty: uint256.NewInt(1), Root: root, BaseFee: uint256.NewInt(0),
			}, nil)
			_, err = bc.writeBlockWithState(blk, nil, ibs, nil, nil)
			if refused := err != nil && strings.Contains(err.Error(), "does not reproduce sealed root"); refused != wrong || (!wrong && err != nil) {
				t.Fatalf("write: %v", err)
			}
			if err := db.View(context.Background(), func(tx kv.Tx) error {
				n, _, _, err := rawdb.ReadQMDBApplied(tx)
				if err == nil && (n == 11) == wrong {
					t.Fatalf("applied head %d", n)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
