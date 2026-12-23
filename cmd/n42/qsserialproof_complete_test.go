// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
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
		if err != nil || len(whole) != changeset.PackEntries+10 || missingRows("account", 5, whole, whole) != nil {
			return fmt.Errorf("%d rows, %v", len(whole), err)
		}
		// Storage changes keep their table in a packed store; account changes
		// are refused by a reader of the other form.
		key := append(modules.EncodeBlockNumber(5), make([]byte, 20)...)
		if err := tx.Put(modules.StorageChangeSet, key, make([]byte, 33)); err != nil {
			return err
		}
		if rows, err := changeSetRows(tx, modules.StorageChangeSet, 5); err != nil || len(rows) != 1 {
			return fmt.Errorf("%d storage rows, %v", len(rows), err)
		}
		undo := changeset.SetPackedForTest(false)
		_, err = changeSetRows(tx, modules.AccountChangeSet, 5)
		undo()
		if !errors.Is(err, changeset.ErrPackedForm) {
			return fmt.Errorf("packed account changes read in the other form: %v", err)
		}
		if err := deletePage(tx, 5); err != nil {
			return err
		}
		left, err := changeSetRows(tx, modules.AccountChangeSet, 5)
		if err != nil || len(left) != 10 {
			return fmt.Errorf("%d rows left, %v", len(left), err)
		}
		if err := missingRows("account", 5, left, whole); err == nil || !strings.HasPrefix(err.Error(), "INCOMPLETE") {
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

func TestTxRootKinds(t *testing.T) {
	to := types.Address{1}
	txs := []*transaction.Transaction{
		transaction.NewTx(&transaction.LegacyTx{Nonce: 1, To: &to, Gas: 21000, GasPrice: uint256.NewInt(1), Value: uint256.NewInt(2)}),
	}
	add := func(k *txRootKinds, root types.Hash, frames []types.Hash) error {
		h := &block.Header{Number: uint256.NewInt(1), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(0), TxHash: root}
		b := block.NewBlockFromStorage(types.Hash{}, h, &block.Body{Txs: txs, FrameHashes: frames})
		return k.add(b)
	}
	frames := []types.Hash{{7}}
	eth := hash.DeriveShaErigon(transaction.EthTransactions(txs))
	var k txRootKinds
	if err := add(&k, block.FrameTxRoot(frames), frames); err != nil || !strings.HasPrefix(k.label(), "TXROOT kind: frame tree (") {
		t.Fatalf("%s, %v", k.label(), err)
	}
	if err := add(&k, eth, nil); err != nil || !strings.HasPrefix(k.label(), "TXROOT kind: MIXED (") {
		t.Fatalf("%s, %v", k.label(), err)
	}
	k = txRootKinds{}
	if err := add(&k, eth, frames); err != nil || !strings.HasPrefix(k.label(), "TXROOT kind: Ethereum (") {
		t.Fatalf("%s, %v", k.label(), err)
	}
	if err := add(&k, types.Hash{9}, frames); err == nil {
		t.Fatal("a root of nothing passed")
	}
}

// The mark in a directory says nothing about a store its chaindata leads to.
func TestPageControlStaysInItsOwnStore(t *testing.T) {
	other, marked := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(other, "chaindata"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{filepath.Join(marked, throwawayMark), filepath.Join(other, "chaindata", "mdbx.dat")} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(marked, "chaindata")
	if err := os.Symlink(filepath.Join(other, "chaindata"), link); err != nil {
		t.Fatal(err)
	}
	if err := removeSourcePage(context.Background(), marked, 5); err == nil || !strings.Contains(err.Error(), "directory of its own") {
		t.Fatalf("symlinked chaindata: %v", err)
	}
	if err := errors.Join(os.Remove(link), os.Mkdir(link, 0o755),
		os.Link(filepath.Join(other, "chaindata", "mdbx.dat"), filepath.Join(link, "mdbx.dat"))); err != nil {
		t.Fatal(err)
	}
	if err := removeSourcePage(context.Background(), marked, 5); err == nil || !strings.Contains(err.Error(), "more than one name") {
		t.Fatalf("shared file: %v", err)
	}
}

func TestInjectMustBeCovered(t *testing.T) {
	for _, c := range []struct {
		inject string
		rows   bool
		ok     bool
	}{{"", false, true}, {"root:5", false, true}, {"root:4", true, false}, {"root:11", true, false}, {"row:5", true, true}, {"row:5", false, false}, {"page:5", false, false}} {
		j, err := parseSerialProofInject(c.inject)
		if err != nil {
			t.Fatal(err)
		}
		if err := j.covered(5, 10, c.rows); (err == nil) != c.ok {
			t.Errorf("%q rows %v: %v", c.inject, c.rows, err)
		}
	}
}
