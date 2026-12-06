// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// The marker is absent until the first Mark, then never moves.
func TestLogIndexedFromSetOnce(t *testing.T) {
	db := memdb.NewTestDB(t)
	read := func() (uint64, bool) {
		var (
			n  uint64
			ok bool
		)
		if err := db.View(context.Background(), func(tx kv.Tx) error {
			var err error
			n, ok, err = ReadLogIndexedFrom(tx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n, ok
	}
	if _, ok := read(); ok {
		t.Fatal("fresh db: marker reported present")
	}
	for _, n := range []uint64{42, 7, 100} {
		if err := db.Update(context.Background(), func(tx kv.RwTx) error {
			return MarkLogIndexedFrom(tx, n)
		}); err != nil {
			t.Fatal(err)
		}
		if got, ok := read(); !ok || got != 42 {
			t.Fatalf("after Mark(%d): got %d ok=%v, want 42", n, got, ok)
		}
	}
}
