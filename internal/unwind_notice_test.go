// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"reflect"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// TestUnwindNoticeReportsRevertedHashes pins the unwind hook (v1.4 item 1):
// a branch-switch unwind reports exactly the applied blocks it reverted,
// head first, only after its transaction committed, and never for an
// unwind that was rejected or rolled back.
func TestUnwindNoticeReportsRevertedHashes(t *testing.T) {
	const n, window = 10, 4 // undo records kept for blocks 6..10
	c := newHistProofChain(t, n, window)
	hashAt := func(h uint64) types.Hash {
		t.Helper()
		var out types.Hash
		if err := c.db.View(context.Background(), func(tx kv.Tx) error {
			var err error
			out, err = rawdb.ReadCanonicalHash(tx, h)
			return err
		}); err != nil || out == (types.Hash{}) {
			t.Fatalf("canonical hash %d: %x %v", h, out, err)
		}
		return out
	}
	applied := func() (uint64, types.Hash) {
		t.Helper()
		var num uint64
		var hash types.Hash
		if err := c.db.View(context.Background(), func(tx kv.Tx) error {
			var ok bool
			var err error
			num, hash, ok, err = rawdb.ReadQMDBApplied(tx)
			if err == nil && !ok {
				t.Fatal("no applied marker")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return num, hash
	}
	setCommitted := func(h types.Hash) {
		t.Helper()
		if err := c.db.Update(context.Background(), func(tx kv.RwTx) error {
			return rawdb.WriteHotStuffCommittedHead(tx, h)
		}); err != nil {
			t.Fatal(err)
		}
	}

	bc := &BlockChain{ChainDB: c.db, ctx: context.Background(), qmdbEnabled: true,
		qmdbRootComputer: c.rc, qmdbHistoryRequested: true}
	var calls [][]types.Hash
	bc.SetUnwoundHook(func(hashes []types.Hash) {
		// Delivered after the commit: a fresh read already sees the
		// rewound applied marker.
		num, hash := applied()
		if num != 8 || hash != hashAt(8) {
			t.Errorf("hook ran before the unwind committed: applied %d/%x", num, hash[:4])
		}
		calls = append(calls, append([]types.Hash(nil), hashes...))
	})

	// Passive (unauthorized) switch: rejected before any change.
	if err := bc.unwindForReimport(9, hashAt(8), false); err == nil {
		t.Fatal("passive switch was not rejected")
	}
	// Committed-block floor: block 9 is committed, the switch is refused.
	setCommitted(hashAt(9))
	if err := bc.unwindForReimport(9, hashAt(8), true); err == nil {
		t.Fatal("unwind of a committed block was not rejected")
	}
	// Rolled back midway: blocks 10..6 revert in the transaction, block 5
	// has no undo record, the transaction rolls back.
	setCommitted(types.Hash{})
	if err := bc.unwindForReimport(5, hashAt(4), true); err == nil {
		t.Fatal("unwind beyond the undo window did not fail")
	}
	if num, _ := applied(); num != n {
		t.Fatalf("rolled-back unwind moved the applied marker to %d", num)
	}
	if len(calls) != 0 {
		t.Fatalf("hook fired for a rejected or rolled-back unwind: %d calls", len(calls))
	}

	// Committed head below the switch: blocks 10 and 9 are reverted and
	// reported, exactly those, head first.
	setCommitted(hashAt(8))
	want := []types.Hash{hashAt(10), hashAt(9)}
	if err := bc.unwindForReimport(9, hashAt(8), true); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || !reflect.DeepEqual(calls[0], want) {
		t.Fatalf("hook calls %x, want one call with %x", calls, want)
	}
	// A plain forward import afterwards unwinds nothing and stays silent.
	if err := bc.unwindForReimport(9, hashAt(8), true); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Fatalf("forward import fired the hook: %d calls", len(calls))
	}
}
