// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Liveness T1, chain half: can BlockChain.CurrentBlock() -- the value sync's
// CatchUpTo compares its target against (internal/sync/block_number.go
// currentBlockNumber) -- pass a committed block that this node never
// executed? If it can, CatchUpTo(target <= CurrentBlock) returns early and
// nothing fetches the hole (internal/sync/zz_liveness_early_return_test.go
// shows what sync then does).
//
// On a HotStuff chain CurrentBlock is the canonical committed head: it is
// stored by CommitToCanonicalWith (and alignCanonicalToApplied), not by
// import. The scenarios: block 8 canonical, 9 stored (full block or header
// only) but not executed, 10 stored; the consensus commit names 10.

package internal

import (
	"context"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

func TestLivenessCommitCannotPassUnexecutedBlockOnQMDB(t *testing.T) {
	for _, tc := range []struct {
		name       string
		qmdb       bool
		headerOnly bool // block 9: header stored, body missing
	}{
		{"qmdb/stored-unexecuted", true, false},
		{"qmdb/header-only", true, true},
		{"non-qmdb/stored-unexecuted", false, false},
		{"non-qmdb/header-only", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newRealignTestDB(t)
			mk := func(number uint64, parent types.Hash) *block.Block {
				return block.NewBlock(&block.Header{Number: uint256.NewInt(number), ParentHash: parent, Difficulty: uint256.NewInt(1), Extra: []byte{0x42}}, nil).(*block.Block)
			}
			b8 := mk(8, types.Hash{})
			b9 := mk(9, b8.Hash())
			b10 := mk(10, b9.Hash())
			if err := db.Update(context.Background(), func(tx kv.RwTx) error {
				for _, b := range []*block.Block{b8, b9, b10} {
					if b == b9 && tc.headerOnly {
						rawdb.WriteHeader(tx, b.Header().(*block.Header))
						continue
					}
					if err := rawdb.WriteBlock(tx, b); err != nil {
						return err
					}
				}
				if err := rawdb.WriteCanonicalHash(tx, b8.Hash(), 8); err != nil {
					return err
				}
				rawdb.WriteHeadBlockHash(tx, b8.Hash())
				if err := rawdb.WriteHeadHeaderHash(tx, b8.Hash()); err != nil {
					return err
				}
				if err := rawdb.WriteHotStuffCommittedHead(tx, b8.Hash()); err != nil {
					return err
				}
				if tc.qmdb {
					// Executed through 8 only.
					return rawdb.WriteQMDBApplied(tx, 8, b8.Hash())
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if tc.headerOnly {
				_ = db.View(context.Background(), func(tx kv.Tx) error {
					if body := rawdb.ReadStorageBodyRAW(tx, b9.Hash(), 9); len(body) != 0 {
						t.Fatal("block 9 body present in the header-only case")
					}
					return nil
				})
			}
			bc := &BlockChain{ChainDB: db, ctx: context.Background(), qmdbEnabled: tc.qmdb}
			bc.currentBlock.Store(b8)
			err := bc.CommitToCanonical(b10.Hash())
			head := bc.CurrentBlock().Number64().Uint64()
			applied9 := bc.HasAppliedBlock(b9.Hash(), 9)
			t.Logf("%s: CommitToCanonical(10) err=%v; CurrentBlock=%d; HasAppliedBlock(9)=%v", tc.name, err, head, applied9)
			if tc.qmdb {
				// The QMDB applied-lineage guard keeps the canonical head (and so
				// CurrentBlock) at or below the executed chain: the commit is
				// refused and parked for the pendingCommits retry, and sync's
				// CatchUpTo(10) still sees a target above itself.
				if err == nil || head != 8 {
					t.Fatalf("QMDB commit past an unexecuted block: err=%v head=%d", err, head)
				}
				if applied9 {
					t.Fatal("QMDB probe reports block 9 applied")
				}
				return
			}
			// DOCUMENTS A HAZARD (non-QMDB HotStuff chains only): the commit walk
			// needs headers, not execution, so the canonical head -- and the
			// CurrentBlock sync compares CatchUpTo targets against -- moves past
			// block 9, which never executed here (header-only: its body is not
			// even stored). The applied probe agrees it is "applied" (header
			// present), so nothing on the consensus side asks for it again.
			if err != nil || head != 10 {
				t.Fatalf("non-QMDB behaviour changed: err=%v head=%d (was: nil, 10)", err, head)
			}
			if !applied9 {
				t.Fatal("non-QMDB probe changed: block 9 no longer reported applied")
			}
		})
	}
}
