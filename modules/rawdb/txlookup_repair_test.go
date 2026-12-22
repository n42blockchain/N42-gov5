// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"context"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

// repairTestChain writes a canonical chain of n blocks, txs transactions each
// (every fifth block empty), and indexes every block except those lose
// reports, the way a commit that skipped them would have left the table.
func repairTestChain(t testing.TB, n uint64, txs int, lose func(uint64) bool) (kv.RwDB, map[uint64]*block.Block) {
	t.Helper()
	db := memdb.NewTestDB(t)
	from := types.HexToAddress("0x1")
	to := types.HexToAddress("0x2")
	blocks := make(map[uint64]*block.Block, n)
	nonce := uint64(0)
	parent := types.Hash{}
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		for num := uint64(1); num <= n; num++ {
			var body []*transaction.Transaction
			if num%5 != 0 {
				for i := 0; i < txs; i++ {
					body = append(body, transaction.NewTransaction(nonce, from, &to, uint256.NewInt(1), 21000, uint256.NewInt(1), nil))
					nonce++
				}
			}
			b := block.NewBlock(&block.Header{
				ParentHash: parent,
				Number:     uint256.NewInt(num),
				Difficulty: uint256.NewInt(1),
				BaseFee:    uint256.NewInt(0),
			}, body).(*block.Block)
			if err := WriteBlock(tx, b); err != nil {
				return err
			}
			if err := WriteCanonicalHash(tx, b.Hash(), num); err != nil {
				return err
			}
			if !lose(num) {
				WriteTxLookupEntries(tx, b)
			}
			blocks[num] = b
			parent = b.Hash()
		}
		WriteHeadBlockHash(tx, parent)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return db, blocks
}

func assertAllIndexed(t testing.TB, db kv.RwDB, blocks map[uint64]*block.Block) {
	t.Helper()
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		for num, b := range blocks {
			for _, txn := range b.Transactions() {
				got, err := ReadTxLookupEntry(tx, txn.Hash())
				if err != nil || got == nil || *got != num {
					t.Fatalf("block %d transaction %x: %v %v", num, txn.Hash(), got, err)
				}
				if found, _, n, _, err := ReadTransactionByHash(tx, txn.Hash()); err != nil || found == nil || n != num {
					t.Fatalf("block %d transaction %x not found by hash: %v", num, txn.Hash(), err)
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestRepairTxLookupFillsLostBlocks: a 10,000-block chain with the rows of
// every 1000th block lost. The repair fills exactly those, records the range
// as repaired, and a second run fills nothing.
func TestRepairTxLookupFillsLostBlocks(t *testing.T) {
	const n, txs = 10_000, 4
	lost := func(num uint64) bool { return num%1000 == 3 }
	db, blocks := repairTestChain(t, n, txs, lost)
	ctx := context.Background()

	st, err := RepairTxLookup(ctx, db, 0, n)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("10k blocks (%d txs each, 1 in 5 empty): scanned %d, filled %d entries in %d blocks, took %s",
		txs, st.Scanned, st.FilledEntries, st.FilledBlocks, st.Took)
	if st.Scanned != n || st.FilledBlocks != 10 || st.FilledEntries != 10*txs {
		t.Fatalf("first run: %+v, want scanned %d, 10 blocks, %d entries", st, n, 10*txs)
	}
	assertAllIndexed(t, db, blocks)
	_ = db.View(ctx, func(tx kv.Tx) error {
		if m, ok := ReadTxLookupRepaired(tx); !ok || m != n {
			t.Fatalf("repaired marker %d %v, want %d", m, ok, n)
		}
		return nil
	})

	st, err = RepairTxLookup(ctx, db, 1, n)
	if err != nil {
		t.Fatal(err)
	}
	if st.FilledBlocks != 0 || st.FilledEntries != 0 {
		t.Fatalf("second run filled %+v, want 0", st)
	}
}

// TestRepairTxLookupRewritesStaleRows: a row naming another height (a block
// a re-org displaced) counts as missing and is rewritten.
func TestRepairTxLookupRewritesStaleRows(t *testing.T) {
	db, blocks := repairTestChain(t, 20, 2, func(uint64) bool { return false })
	victim := blocks[7].Transactions()[0].Hash()
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		return tx.Put(modules.TxLookup, victim.Bytes(), uint256.NewInt(6).Bytes())
	}); err != nil {
		t.Fatal(err)
	}
	st, err := RepairTxLookup(context.Background(), db, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if st.FilledBlocks != 1 || st.FilledEntries != 1 {
		t.Fatalf("stale row: %+v, want 1 block, 1 entry", st)
	}
	assertAllIndexed(t, db, blocks)
}

// TestRepairTxLookupMarkerOnlyAdvancesContiguously: a partial scan above the
// repaired range must not move the marker past blocks it never looked at.
func TestRepairTxLookupMarkerOnlyAdvancesContiguously(t *testing.T) {
	db, _ := repairTestChain(t, 30, 1, func(uint64) bool { return false })
	ctx := context.Background()
	marker := func() (uint64, bool) {
		var m uint64
		var ok bool
		_ = db.View(ctx, func(tx kv.Tx) error { m, ok = ReadTxLookupRepaired(tx); return nil })
		return m, ok
	}
	if _, err := RepairTxLookup(ctx, db, 20, 30); err != nil {
		t.Fatal(err)
	}
	if m, ok := marker(); ok {
		t.Fatalf("detached scan set the marker to %d", m)
	}
	if _, err := RepairTxLookup(ctx, db, 1, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := RepairTxLookup(ctx, db, 11, 30); err != nil {
		t.Fatal(err)
	}
	if m, _ := marker(); m != 30 {
		t.Fatalf("marker %d, want 30", m)
	}
}

// TestRepairTxLookupStopsOnCancel: a cancelled scan leaves the marker unset.
func TestRepairTxLookupStopsOnCancel(t *testing.T) {
	db, _ := repairTestChain(t, 10, 1, func(uint64) bool { return true })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := RepairTxLookup(ctx, db, 1, 10); err == nil {
		t.Fatal("cancelled repair returned no error")
	}
	_ = db.View(context.Background(), func(tx kv.Tx) error {
		if _, ok := ReadTxLookupRepaired(tx); ok {
			t.Fatal("cancelled repair set the marker")
		}
		return nil
	})
}
