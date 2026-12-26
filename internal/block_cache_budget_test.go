// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
)

func budgetTestBlock(number uint64, ntx int) *block.Block {
	txs := make([]*transaction.Transaction, ntx)
	for i := range txs {
		txs[i] = transaction.NewTx(&transaction.LegacyTx{Nonce: uint64(i), Gas: 21000, Value: uint256.NewInt(1)})
	}
	h := &block.Header{Number: uint256.NewInt(number), GasLimit: 30_000_000}
	return block.NewBlock(h, txs).(*block.Block)
}

// TestBlockLRUTxBudget: blocks of 1,200 transactions under a 5,000-tx budget
// keep only the newest four, however many are added -- the cache must not
// grow with the chain up to its block-count limit.
func TestBlockLRUTxBudget(t *testing.T) {
	c := newBlockLRU(512, 5000, 0, 2)
	var blks []*block.Block
	for n := uint64(1); n <= 100; n++ {
		b := budgetTestBlock(n, 1200)
		blks = append(blks, b)
		c.Add(b.Hash(), b)
		if c.Txs() > 5000 {
			t.Fatalf("after block %d: %d txs held, budget 5000", n, c.Txs())
		}
	}
	if c.Len() != 4 || c.Txs() != 4*1200 {
		t.Fatalf("Len=%d Txs=%d, want 4 / 4800", c.Len(), c.Txs())
	}
	for i, b := range blks {
		if want := i >= len(blks)-4; c.Contains(b.Hash()) != want {
			t.Fatalf("block %d: Contains=%v want %v", i+1, !want, want)
		}
	}
}

// TestBlockLRUMinBlocks: a block bigger than the whole budget is still kept,
// and so are minBlocks of them, so commit-to-canonical keeps its cache hit on
// a large block.
func TestBlockLRUMinBlocks(t *testing.T) {
	c := newBlockLRU(512, 1000, 0, 3)
	for n := uint64(1); n <= 10; n++ {
		b := budgetTestBlock(n, 2000)
		c.Add(b.Hash(), b)
		if _, ok := c.Get(b.Hash()); !ok {
			t.Fatalf("block %d evicted by its own Add", n)
		}
	}
	if c.Len() != 3 || c.Txs() != 6000 {
		t.Fatalf("Len=%d Txs=%d, want 3 / 6000", c.Len(), c.Txs())
	}
}

// TestBlockLRUAccounting: re-adding a hash and count-limit evictions keep the
// transaction tally exact.
func TestBlockLRUAccounting(t *testing.T) {
	c := newBlockLRU(3, 0, 0, 0) // count-bounded only
	var last *block.Block
	for n := uint64(1); n <= 5; n++ {
		last = budgetTestBlock(n, int(n))
		c.Add(last.Hash(), last)
	}
	c.Add(last.Hash(), last) // replace in place
	if c.Len() != 3 || c.Txs() != 3+4+5 {
		t.Fatalf("Len=%d Txs=%d, want 3 / 12", c.Len(), c.Txs())
	}
}

func calldataTestBlock(number uint64, ntx, size int) *block.Block {
	txs := make([]*transaction.Transaction, ntx)
	for i := range txs {
		txs[i] = transaction.NewTx(&transaction.LegacyTx{Nonce: uint64(i), Gas: 21000, Value: uint256.NewInt(1), Data: make([]byte, size)})
	}
	h := &block.Header{Number: uint256.NewInt(number), GasLimit: 480_000_000}
	return block.NewBlock(h, txs).(*block.Block)
}

// TestBlockLRUByteBudget: the memory bound counts large transactions by their size, with
// the default settings too.
func TestBlockLRUByteBudget(t *testing.T) {
	one := blockBytes(calldataTestBlock(1, 3, 100_000))
	if one < 600_000 || one > 610_000 {
		t.Fatalf("blockBytes = %d, want 600,000 of calldata and a little", one)
	}
	c := newBlockLRU(512, 1<<16, 5*one, 2)
	for n := uint64(1); n <= 40; n++ {
		b := calldataTestBlock(n, 3, 100_000)
		c.Add(b.Hash(), b)
		if !c.Contains(b.Hash()) || c.Bytes() > 5*one {
			t.Fatalf("after block %d: %d bytes held, budget %d", n, c.Bytes(), 5*one)
		}
	}
	if c.Len() != 5 || c.Bytes() != 5*one || c.Txs() != 15 {
		t.Fatalf("Len=%d Bytes=%d Txs=%d, want 5 / %d / 15", c.Len(), c.Bytes(), c.Txs(), 5*one)
	}
	small := budgetTestBlock(100, 1)
	c.Add(small.Hash(), small) // one large block goes
	if c.Len() != 5 || c.Bytes() != 4*one+blockBytes(small) {
		t.Fatalf("Len=%d Bytes=%d after a small block", c.Len(), c.Bytes())
	}
	c.Add(small.Hash(), small) // replaced
	c.Remove(small.Hash())
	if c.Len() != 4 || c.Bytes() != 4*one || c.Txs() != 12 {
		t.Fatalf("Len=%d Bytes=%d Txs=%d, want 4 / %d / 12", c.Len(), c.Bytes(), c.Txs(), 4*one)
	}

	d := newBlockLRU(blockCacheLimit, blockCacheMaxTxs, blockCacheMaxBytes, blockCacheMinBlocks)
	big := calldataTestBlock(0, 1, 8<<20)
	for n := uint64(1); n <= 100; n++ {
		b := block.NewBlock(&block.Header{Number: uint256.NewInt(n)}, big.Transactions()).(*block.Block)
		d.Add(b.Hash(), b)
	}
	if d.Len() != blockCacheMinBlocks {
		t.Fatalf("%d blocks of 8 MiB held by default, want the %d newest", d.Len(), blockCacheMinBlocks)
	}
}

// Access lists and authorizations count as well.
func TestBlockBytesOfLists(t *testing.T) {
	list := transaction.AccessList{{StorageKeys: make([]types.Hash, 1000)}, {}}
	auths := make(transaction.AuthorizationList, 10)
	zero := uint256.NewInt(0)
	for i := range auths {
		auths[i] = &transaction.Authorization{V: zero, R: zero, S: zero}
	}
	h := &block.Header{Number: uint256.NewInt(1)}
	b := block.NewBlock(h, []*transaction.Transaction{
		transaction.NewTx(&transaction.AccessListTx{AccessList: list, ChainID: zero, GasPrice: zero, Value: zero}),
		transaction.NewTx(&transaction.SetCodeTx{AuthList: auths, ChainID: zero, GasTipCap: zero, GasFeeCap: zero, Value: zero, V: zero, R: zero, S: zero}),
	}).(*block.Block)
	if want := 2*txFixedBytes + 2*accessTupleFixedBytes + 64*1000 + 10*authFixedBytes; blockBytes(b) != want {
		t.Fatalf("blockBytes = %d, want %d", blockBytes(b), want)
	}
	if blockBytes(nil) != 0 {
		t.Fatal("no block holds nothing")
	}
}
