// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"encoding/binary"
	"testing"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
)

// A block that touches a key whose row is missing from the store fails with the
// reason; without the row the root would be wrong.
func TestComputeRootRefusesUnreadableEntry(t *testing.T) {
	t.Setenv("N42_QMDB_TRUNC_INDEX", "1")
	c := newDelChain(t)
	rc := NewQMDBRootComputer()
	c.view(func(tx kv.Tx) {
		if err := rc.ReloadForBuild(tx); err != nil {
			t.Fatal(err)
		}
	})
	slot, ok := rc.Tree().IndexLookup(delKey(3))
	if ok {
		t.Fatal("a lookup without a reader found the key")
	}
	c.view(func(tx kv.Tx) {
		rc.SetCold(tx)
		slot, ok = rc.Tree().IndexLookup(delKey(3))
	})
	if !ok {
		t.Fatal("key not found")
	}
	if err := c.db.Update(t.Context(), func(tx kv.RwTx) error {
		return tx.Delete(qmdb.EntryTable, binary.BigEndian.AppendUint64(nil, slot))
	}); err != nil {
		t.Fatal(err)
	}
	c.view(func(tx kv.Tx) {
		rc.SetCold(tx)
		if _, err := rc.ComputeRoot(delAccts{rlAddr(4): qmAcct(2, 1)}, nil); err != nil {
			t.Fatalf("readable entry: %v", err)
		}
		if root, err := rc.ComputeRoot(delAccts{rlAddr(3): qmAcct(2, 1)}, nil); err == nil {
			t.Fatalf("root %x without the entry", root[:6])
		}
	})
}
