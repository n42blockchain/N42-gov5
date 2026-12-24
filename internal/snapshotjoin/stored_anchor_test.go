// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// The certificate and the headers above the pivot come back as they were, in no table of
// headers. A datadir without the record has none, also when it has CP1's q.
func TestStoredAnchor(t *testing.T) {
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db := memdb.NewTestDB(t)
	read := func() (a *Anchor) {
		t.Helper()
		if err := db.View(context.Background(), func(tx kv.Tx) (err error) { a, err = ReadStoredAnchor(tx); return err }); err != nil {
			t.Fatal(err)
		}
		return a
	}
	if err := db.Update(context.Background(), func(tx kv.RwTx) error { return hotstuff.WriteCP1AnchorView(tx, 900) }); err != nil {
		t.Fatal(err)
	}
	if a := read(); a != nil {
		t.Fatalf("an anchor from q alone: %+v", a)
	}
	qc := hotstuff.GenesisQC()
	a := chainAnchor(10, 1)
	a.QC = &qc
	if err := db.Update(context.Background(), func(tx kv.RwTx) error { return storeAnchor(tx, a, 6) }); err != nil {
		t.Fatal(err)
	}
	got := read()
	if got == nil || len(got.Headers) != 4 {
		t.Fatalf("stored %+v, want the headers 10 to 7", got)
	}
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		for i, h := range got.Headers {
			if n := h.Number.Uint64(); n != uint64(10-i) || h.Hash() != a.Headers[i].Hash() || rawdb.HasHeader(tx, h.Hash(), n) {
				t.Fatalf("header %d is %d %x", i, n, h.Hash())
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
