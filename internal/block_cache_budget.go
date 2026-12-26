// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"sync"

	lru "github.com/hashicorp/golang-lru/v2"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// blockCacheMaxTxs bounds bc.blockCache by the number of decoded transactions
// it retains, on top of the blockCacheLimit block count.
//
// A count of blocks alone retains memory proportional to block size: at a
// steady 1,200 transactions per block the 512-block limit held ~0.35 MB of
// decoded transactions per block and filled for 68 minutes (P50 round,
// 2026-11-26: live heap rising ~10 MB/min, RSS ~25 MB/min at GOGC 100); at
// the bench fleet's 22,857-transaction blocks it is gigabytes. 65,536
// transactions is ~25 MB of decoded transactions, and still covers dozens of
// ordinary blocks for the readers that need them (commit-to-canonical two
// views later, GetBlock on the recent head).
var blockCacheMaxTxs = envInt("N42_BLOCK_CACHE_TXS", 1<<16)

// blockCacheMaxBytes bounds bc.blockCache by the memory of the blocks in it (blockBytes).
// Transactions differ in size, so their number does not give it.
var blockCacheMaxBytes = envInt("N42_BLOCK_CACHE_BYTES", 128<<20)

// blockCacheMinBlocks is the number of most recent blocks kept regardless of
// the two budgets: commit-to-canonical looks up the block it imported
// two views earlier, and dropping it would put an MDBX decode of a large
// block back on the HotStuff commit path.
const blockCacheMinBlocks = 8

// blockLRU is an LRU of decoded blocks bounded by entry count, by the total number of
// transactions held and by their memory.
type blockLRU struct {
	mu        sync.Mutex // serialises Add and its trim; Get/Contains don't take it
	cache     *lru.Cache[types.Hash, cachedBlock]
	txs       int // transactions held; updated only under mu (evictions happen inside Add)
	bytes     int // memory held, likewise
	maxTxs    int // 0: no bound, as for maxBytes
	maxBytes  int
	minBlocks int
}

// cachedBlock keeps the counts of its Add, so that an eviction takes off the same.
type cachedBlock struct {
	blk        *block.Block
	txs, bytes int
}

func newBlockLRU(maxBlocks, maxTxs, maxBytes, minBlocks int) *blockLRU {
	c := &blockLRU{maxTxs: maxTxs, maxBytes: maxBytes, minBlocks: minBlocks}
	// lru.NewWithEvict calls the callback synchronously inside Add /
	// RemoveOldest, both of which run under c.mu, so the sums need no atomics.
	c.cache, _ = lru.NewWithEvict(maxBlocks, func(_ types.Hash, b cachedBlock) {
		c.txs -= b.txs
		c.bytes -= b.bytes
	})
	return c
}

func blockTxCount(b *block.Block) int {
	if b == nil {
		return 0
	}
	return len(b.Transactions())
}

// What a transaction, an access list entry and an authorization hold beside the bytes of
// variable length, rounded up.
const (
	txFixedBytes          = 512
	accessTupleFixedBytes = 72
	authFixedBytes        = 320
)

// blockBytes estimates the memory of a decoded block. Calldata and storage keys count
// twice, as a transaction keeps its wire encoding beside them (Transaction.EthEncoded).
func blockBytes(b *block.Block) int {
	if b == nil {
		return 0
	}
	n := 0
	for _, tx := range b.Transactions() {
		n += txFixedBytes + 2*len(tx.Data()) + authFixedBytes*len(tx.AuthList())
		for _, t := range tx.AccessList() {
			n += accessTupleFixedBytes + 2*types.HashLength*len(t.StorageKeys)
		}
	}
	return n
}

// Add inserts (or replaces) blk under hash, then evicts the least recently
// used blocks while one of the budgets is exceeded, keeping at least
// minBlocks entries. A block whose stored verifiers or rewards could not be read
// is not kept, so that the next reader tries the database again.
func (c *blockLRU) Add(hash types.Hash, blk *block.Block) {
	if blk != nil {
		if body, ok := blk.Body().(*block.Body); ok && body != nil {
			if verr, rerr := body.Unread(); verr != nil || rerr != nil {
				return
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.cache.Peek(hash); ok {
		// Replacing a value does not run the evict callback.
		c.txs -= old.txs
		c.bytes -= old.bytes
	}
	entry := cachedBlock{blk: blk, txs: blockTxCount(blk), bytes: blockBytes(blk)}
	c.txs += entry.txs
	c.bytes += entry.bytes
	c.cache.Add(hash, entry)
	for (c.maxTxs > 0 && c.txs > c.maxTxs || c.maxBytes > 0 && c.bytes > c.maxBytes) && c.cache.Len() > c.minBlocks {
		if _, _, ok := c.cache.RemoveOldest(); !ok {
			break
		}
	}
}

func (c *blockLRU) Get(hash types.Hash) (*block.Block, bool) {
	entry, ok := c.cache.Get(hash)
	return entry.blk, ok
}

func (c *blockLRU) Contains(hash types.Hash) bool { return c.cache.Contains(hash) }

// Remove drops hash; the evict callback keeps the sums.
func (c *blockLRU) Remove(hash types.Hash) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cache.Remove(hash)
}

func (c *blockLRU) Len() int { return c.cache.Len() }

// Txs reports the number of transactions currently held.
func (c *blockLRU) Txs() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.txs
}

// Bytes reports the memory of the blocks currently held, as blockBytes counts it.
func (c *blockLRU) Bytes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bytes
}
