// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// A stored P+1 that fails REAL execution at the start insert. The body
// cannot be changed without breaking checks (a), (b) or (d) -- the header,
// certified by the anchor, binds it -- so the failure comes from the other
// input of execution: the local pre-state. The sender's balance in the
// plain state is zeroed after the import, so P+1's first transaction cannot
// pay (a wrong local state, the only way a certified block fails here).
//
// What the failure leaves behind, as the code stands:
//   - the stored P+1 is dropped (DropStoredNextBlock);
//   - reportBlock marks the hash bad: in memory (badSiblings) and persisted
//     (rawdb BadHeaderNumber, written on its own goroutine). The drop does
//     not clear it, so it survives a restart;
//   - the mark is advisory for proposing only: InsertChain does not consult
//     it, so a peer's valid copy of the SAME hash is accepted and executes
//     once the local state is right.
func TestSnapshotJoinNextBlockExecutionFailureMark(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	next := f.blocks[f.pivot]
	_, sender := v3Key(t)
	db := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
	if _, err := f.importInto(t, db, f.bundle, nil); err != nil {
		t.Fatalf("import: %v", err)
	}
	var original []byte
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		v, err := tx.GetOne(modules.Account, sender[:])
		if err != nil || len(v) == 0 {
			t.Fatalf("sender %s not in the plain state: %v", sender, err)
		}
		original = append([]byte(nil), v...)
		var acct account.StateAccount
		if err := commitment.DecodeAccountValue(v, &acct); err != nil {
			return err
		}
		acct.Balance = *uint256.NewInt(0)
		return tx.Put(modules.Account, sender[:], commitment.EncodeAccountValue(&acct))
	}); err != nil {
		t.Fatal(err)
	}

	node := startP1Node(t, db, f.genesis, f.cfg, f.b.hs)
	done, err := snapshotjoin.InsertStoredNextBlock(context.Background(), node.bc, db, nil)
	if done || err == nil {
		t.Fatalf("P+1 executed on a sender without funds: done %v err %v", done, err)
	}
	t.Logf("start insert failed as expected: %v", err)
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		if rawdb.HasBlock(tx, next.Hash(), f.pivot+1) || rawdb.HasHeader(tx, next.Hash(), f.pivot+1) {
			t.Fatal("P+1 still stored after the failed start insert")
		}
		n, h, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil || !ok || n != f.pivot || h != f.blocks[f.pivot-1].Hash() {
			t.Fatalf("applied %d %x %v %v after the failure, want P", n, h, ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The bad mark: in memory at once, persisted by a goroutine.
	if !node.bc.BadSibling(next.Hash()) {
		t.Fatal("the failed P+1 is not marked bad")
	}
	persisted := func() (ok bool) {
		_ = db.View(context.Background(), func(tx kv.Tx) error {
			ok = rawdb.IsBadHeaderMarked(tx, next.Hash())
			return nil
		})
		return ok
	}
	deadline := time.Now().Add(10 * time.Second)
	for !persisted() {
		if time.Now().After(deadline) {
			t.Fatal("the bad-header mark of P+1 was not persisted")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The local state is repaired; a peer delivers the same block. Import
	// does not consult the mark: it executes to the source's result.
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		return tx.Put(modules.Account, sender[:], original)
	}); err != nil {
		t.Fatal(err)
	}
	if got := node.insert(t, next); got != f.results[f.pivot] {
		t.Fatalf("P+1 from a peer executed to %+v, the source to %+v", got, f.results[f.pivot])
	}
	// The mark stays after the successful import (advisory, never cleared
	// here); it only keeps this node's miner from re-proposing the hash.
	if !persisted() || !node.bc.BadSibling(next.Hash()) {
		t.Fatal("the bad mark was cleared by the import")
	}
}
