// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"context"
	"errors"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// Receipts with logs are refused at or above the coverage marker and
// accepted below it or without a marker; receipts without logs are always
// accepted.
func TestWriteReceiptsUnindexedGuard(t *testing.T) {
	db := memdb.NewTestDB(t)
	withLogs := block.Receipts{{Status: 1, Logs: []*block.Log{{Address: types.Address{0x01}}}}}
	noLogs := block.Receipts{{Status: 1}}
	write := func(n uint64, r block.Receipts) error {
		return db.Update(context.Background(), func(tx kv.RwTx) error {
			return WriteReceiptsUnindexed(tx, n, r)
		})
	}
	stored := func(n uint64) bool {
		var has bool
		if err := db.View(context.Background(), func(tx kv.Tx) error {
			has = HasReceipts(tx, n)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return has
	}

	// No marker: the index covers nothing, every write is allowed.
	if err := write(50, withLogs); err != nil {
		t.Fatalf("no marker: %v", err)
	}
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		return MarkLogIndexedFrom(tx, 100)
	}); err != nil {
		t.Fatal(err)
	}
	if err := write(99, withLogs); err != nil {
		t.Fatalf("below the marker: %v", err)
	}
	for _, n := range []uint64{100, 101} {
		err := write(n, withLogs)
		if !errors.Is(err, ErrUnindexedReceiptsInLogIndexCoverage) {
			t.Fatalf("block %d at/above the marker: err %v, want ErrUnindexedReceiptsInLogIndexCoverage", n, err)
		}
		if stored(n) {
			t.Fatalf("block %d: refused receipts were stored", n)
		}
	}
	if err := write(102, noLogs); err != nil {
		t.Fatalf("receipts without logs above the marker: %v", err)
	}
	if err := write(103, nil); err != nil {
		t.Fatalf("no receipts above the marker: %v", err)
	}
	if !stored(102) {
		t.Fatal("receipts without logs not stored")
	}
	// The bare check, for a writer that decides before building receipts.
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		if err := CheckUnindexedReceipts(tx, 99); err != nil {
			t.Fatalf("check below the marker: %v", err)
		}
		if err := CheckUnindexedReceipts(tx, 100); !errors.Is(err, ErrUnindexedReceiptsInLogIndexCoverage) {
			t.Fatalf("check at the marker: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
