// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
)

func TestProofComplete(t *testing.T) {
	for _, c := range []struct {
		name                                  string
		blocks, targets, headers, result, row uint64
		rowsOn                                bool
		want                                  string
	}{
		{"complete", 100, 98, 98, 100, 100, true, ""},
		{"rows not asked for", 100, 98, 98, 100, 0, false, ""},
		{"no stored result found", 100, 98, 98, 0, 100, true, "stored result was checked for 0 of 100"},
		{"rows missing", 100, 98, 98, 100, 99, true, "rows were checked for 99 of 100"},
		{"headers missing", 100, 98, 97, 100, 100, true, "97 of 98 headers"},
		{"no header names a result", 100, 0, 0, 100, 100, true, "no header"},
		{"nothing replayed", 0, 0, 0, 0, 0, true, "no block"},
	} {
		err := proofComplete(c.blocks, c.targets, c.headers, c.result, c.row, c.rowsOn)
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// The control page:N takes a real page out of the source; what the source
// lacks then ends the proof as INCOMPLETE.
func TestProofMissesARemovedPage(t *testing.T) {
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	defer func() { kv.ChaindataTablesCfg = prev }()
	defer changeset.SetPackedForTest(true)()
	db := memdb.NewTestDB(t)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		cs := changeset.NewAccountChangeSet()
		for i := range changeset.PackEntries + 10 {
			if err := cs.Add(binary.BigEndian.AppendUint32(make([]byte, 16), uint32(i)), []byte{1}); err != nil {
				return err
			}
		}
		put := func(k, v []byte) error { return tx.Put(modules.AccountChangePacks, k, v) }
		for n := uint64(5); n <= 6; n++ {
			if err := changeset.AppendPacks(n, cs.Changes, put); err != nil {
				return err
			}
		}
		whole, err := changeSetRows(tx, modules.AccountChangeSet, 5)
		if err != nil || len(whole) != changeset.PackEntries+10 || missingRows(5, whole, whole) != nil {
			return fmt.Errorf("%d rows, %v", len(whole), err)
		}
		if err := deletePage(tx, 5); err != nil {
			return err
		}
		left, err := changeSetRows(tx, modules.AccountChangeSet, 5)
		if err != nil || len(left) != 10 {
			return fmt.Errorf("%d rows left, %v", len(left), err)
		}
		if err := missingRows(5, left, whole); err == nil || !strings.HasPrefix(err.Error(), "INCOMPLETE") {
			return fmt.Errorf("a missing page passed: %v", err)
		}
		if err := deletePage(tx, 7); err == nil {
			return errors.New("deleted a page of a block that has none")
		}
		// An empty row is damage, not a block without changes.
		if err := put(append(modules.EncodeBlockNumber(8), make([]byte, 20)...), []byte{}); err != nil {
			return err
		}
		if _, err := changeSetRows(tx, modules.AccountChangeSet, 8); err == nil {
			return errors.New("an empty row was read as no changes")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := removeSourcePage(context.Background(), t.TempDir(), 5); err == nil || !strings.Contains(err.Error(), throwawayMark) {
		t.Fatalf("a source without the mark: %v", err)
	}
}
