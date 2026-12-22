// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// HotStuffCommittedHead reports the marker, not the current head: a chain
// whose current block (1) is above the committed marker (0) reports 0.
func TestHotStuffCommittedHeadReportsMarkerNotCurrent(t *testing.T) {
	bc, genesis, child := newReaderTestChain(t)

	if _, _, ok, err := bc.HotStuffCommittedHead(); ok || err != nil {
		t.Fatalf("no marker: ok=%v err=%v, want ok=false and no error", ok, err)
	}

	setMarker := func(h types.Hash) {
		t.Helper()
		if err := bc.ChainDB.Update(context.Background(), func(tx kv.RwTx) error {
			return rawdb.WriteHotStuffCommittedHead(tx, h)
		}); err != nil {
			t.Fatal(err)
		}
	}

	setMarker(genesis.Hash())
	n, h, ok, err := bc.HotStuffCommittedHead()
	if err != nil || !ok || n != 0 || h != genesis.Hash() {
		t.Fatalf("marker at genesis: (%d, %x, %v, %v), want (0, genesis, true, nil)", n, h[:4], ok, err)
	}
	if cur := bc.CurrentBlock().Number64().Uint64(); cur != 1 {
		t.Fatalf("fixture current head %d, want 1", cur)
	}

	setMarker(child.Hash())
	if n, _, ok, err := bc.HotStuffCommittedHead(); err != nil || !ok || n != 1 {
		t.Fatalf("marker at child: (%d, %v, %v), want (1, true, nil)", n, ok, err)
	}
}

// A marker that is not canonical at its height is reported as an error, not
// as a committed head.
func TestHotStuffCommittedHeadRejectsNonCanonicalMarker(t *testing.T) {
	bc, genesis, child := newReaderTestChain(t)
	if err := bc.ChainDB.Update(context.Background(), func(tx kv.RwTx) error {
		if err := rawdb.WriteHotStuffCommittedHead(tx, child.Hash()); err != nil {
			return err
		}
		// Canonical row 1 names another block.
		return rawdb.WriteCanonicalHash(tx, genesis.Hash(), 1)
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := bc.HotStuffCommittedHead(); ok || err == nil {
		t.Fatalf("non-canonical marker: ok=%v err=%v, want an error", ok, err)
	}
}
