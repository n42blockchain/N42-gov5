// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

package internal

import (
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/layered"
	"github.com/n42blockchain/N42/log"
	event "github.com/n42blockchain/N42/modules/event/v2"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// canonicalCommit carries what one canonical-head move did inside its write
// transaction, for the steps that must run only after that transaction
// commits: publishing the in-memory head, the tail transaction index and the
// commit notifications.
type canonicalCommit struct {
	number  uint64
	blk     *block.Block // set only when the head actually moved
	indexed *block.Block // block whose tx hashes go to the tail index
	notify  bool

	dRead, dWalk, dLookup time.Duration
}

// cachedCommitBlock returns the committed block from the block cache, or nil.
//
// The committed block is two views old and almost always the instance
// this node imported, still in the block cache with every transaction
// hash memoised. Reading it from MDBX instead decoded 163,000
// transactions (80 ms cold) and then hashed each of them again for the
// transaction index (~200 ms, serial) -- inside the HotStuff loop, before
// the next view could start (round 35zg's commit-to-canonical phases).
func (bc *BlockChain) cachedCommitBlock(hash types.Hash) *block.Block {
	if bc.blockCache != nil {
		if b, ok := bc.blockCache.Get(hash); ok && b != nil {
			return b
		}
	}
	return nil
}

// commitToCanonicalInTx moves the canonical head to hash inside tx: the
// guards, the canonical rewrite walk, the head markers and the transaction
// lookup rows. It is the body of CommitToCanonicalWith, shared with the range
// catch-up path that folds the move into a block's own write transaction.
// After tx commits the caller runs publishCanonicalHead, indexCanonicalCommit
// and notifyCanonicalCommit, in that order.
func (bc *BlockChain) commitToCanonicalInTx(tx kv.RwTx, hash types.Hash, cached *block.Block, res *canonicalCommit) error {
	tRead := time.Now()
	blk := cached
	if blk == nil {
		var err error
		blk, err = rawdb.ReadBlockByHash(tx, hash)
		if err != nil {
			return err
		}
		// S64 (docs/QS_QUEUE.md): this decode is on the hot HotStuff commit
		// loop; prime the cache with the instance already in hand so the
		// next reader (sync body-range serving, api getBlockByNumber, miner
		// ancestor walk) does not pay for the same decode again. Gated by
		// N42_BLOCK_CACHE_PRIME; unset leaves this a read-only lookup as
		// before.
		//
		// Why `cached` (above) was nil despite writeBlockWithState's own
		// unconditional Add two views ago: bc.blockCache is an in-process
		// LRU, not persisted, so it is empty after every restart, and a
		// hash reached via the embedded-QC catch-up / fork-recovery path
		// (CatchUp, headIsConsensusBlock below) can name a block this
		// process never ran through writeBlockWithState at all -- it was
		// written to MDBX by a prior process lifetime or by range-import
		// tooling. The steady-state case (this process imported the block
		// itself) is already caught by the `cached` lookup above and never
		// reaches this branch.
		if blk != nil && bc.blockCache != nil && BlockCachePrimeEnabled() {
			bc.blockCache.Add(hash, blk)
		}
	}
	res.dRead = time.Since(tRead)
	if blk == nil {
		return fmt.Errorf("committed block %s not in db", hash.Hex())
	}
	res.number = blk.Number64().Uint64()
	// Fail closed on a commit that does not extend the committed chain
	// (commit_conflict.go): refuse before any row is touched, and before
	// the applied-lineage guard turns it into an endless retry.
	if skip, cerr := commitConflictsWithFloor(tx, hash, blk.ParentHash(), res.number); cerr != nil {
		return cerr
	} else if skip {
		return nil
	}
	// The fleet committed it: an own build is a convergence candidate again.
	if err := rawdb.ClearOwnUnverifiedMark(tx, hash); err != nil {
		return err
	}
	// Applied-state guard: canonicalization must never run ahead of the
	// EXECUTED chain. The embedded-QC catch-up path can name a block that
	// is STORED locally but was never executed here (a known-skip during a
	// range import); advancing canonical/HeadBlockHash past the applied
	// head makes the next catch-up start ABOVE the unexecuted span, whose
	// transactions are then permanently missing from the world state —
	// observed live: three nodes wedged in a BAD BLOCK loop with
	// "nonce too high" (state 23 nonces behind) after replaying past a
	// skipped tx-bearing block. Returning an error keeps the commit
	// retryable (pendingCommit / the next import notification) until the
	// executor catches up.
	if bc.qmdbEnabled {
		if err := requireAppliedCommitLineage(bc.ctx, tx, hash, res.number); err != nil {
			return err
		}
	}
	// Monotonicity guard: a commit for a height at or below the current
	// committed head whose block is ALREADY canonical is a late or duplicate
	// commit (the embedded-QC catch-up path racing the live Decide). The
	// higher commit's walk already canonicalized this lineage; re-running
	// would truncate the newer rows above it.
	if hn := rawdb.ReadHeaderNumber(tx, rawdb.ReadHeadBlockHash(tx)); hn != nil && *hn >= blk.Number64().Uint64() {
		if existing, rerr := rawdb.ReadCanonicalHash(tx, blk.Number64().Uint64()); rerr == nil && existing == hash {
			// HotStuff imports every candidate as a side block, so the normal
			// writeHeadBlock path never creates TxLookup entries. Repair them
			// even for an idempotent/duplicate commit; this also self-heals
			// databases produced before commit-time indexing was added.
			rawdb.WriteTxLookupEntries(tx, blk)
			return nil
		}
	}
	// Rewrite canonical mapping from the committed block back to the fork
	// point. Walk via HEADERS, not bodies: the previous ReadBlockByHash walk
	// exited SILENTLY when an ancestor's body was missing locally, leaving a
	// permanent hole in the canonical chain (observed live: canonical[n]
	// whose parent is not canonical[n-1] — served by-number to catch-up
	// peers as a non-linked chain, wedging them). Headers exist for every
	// block on a committed lineage (they arrive with the proposal/import).
	// The stop condition requires BOTH the current mapping to match AND the
	// link below to be consistent — "existing == hash" alone re-froze holes
	// left by the old walk (prefix-consistency assumption).
	tWalk := time.Now()
	curNum := blk.Number64().Uint64()
	curHash := hash
	curParent := blk.ParentHash()
	rewrote := false
	for {
		existing, rerr := rawdb.ReadCanonicalHash(tx, curNum)
		if rerr != nil {
			return rerr
		}
		if existing != curHash {
			if werr := rawdb.WriteCanonicalHash(tx, curHash, curNum); werr != nil {
				return werr
			}
			rewrote = true
		}
		if curNum == 0 {
			break
		}
		below, berr := rawdb.ReadCanonicalHash(tx, curNum-1)
		if berr != nil {
			return berr
		}
		if existing == curHash && below == curParent {
			break // mapping and link both consistent — reached the canonical chain
		}
		hdr := rawdb.ReadHeader(tx, curParent, curNum-1)
		if hdr == nil {
			// Ancestor header not local (should not happen for a committed
			// lineage). Do NOT leave a silent hole: surface it — the
			// pendingCommit retry re-runs this walk when the block lands.
			return fmt.Errorf("commit-to-canonical: ancestor header %d/%x missing, canonical rewrite incomplete", curNum-1, curParent[:8])
		}
		curNum--
		curHash = curParent
		curParent = hdr.ParentHash
	}
	res.dWalk = time.Since(tWalk)
	// Canonical rows ABOVE the committed height are dead-branch leftovers
	// (written by the retired import-time reorg path, or by an interrupted
	// higher rewrite). The canonical table must be exactly the committed-
	// chain prefix, or the by-number range server hands catching-up peers a
	// non-linked tail. TruncateCanonicalHash deletes every row >= from, so
	// one call self-heals a previously poisoned table.
	headNum := blk.Number64().Uint64()
	if above, aerr := rawdb.ReadCanonicalHash(tx, headNum+1); aerr != nil {
		return aerr
	} else if above != (types.Hash{}) {
		if terr := rawdb.TruncateCanonicalHash(tx, headNum+1, false); terr != nil {
			return terr
		}
		rewrote = true
	}
	rawdb.WriteHeadBlockHash(tx, hash)
	if werr := rawdb.WriteHeadHeaderHash(tx, hash); werr != nil {
		return werr
	}
	// QC-backed finality marker: written ONLY here. unwindForReimport's
	// committed floor trusts this key — not HeadBlockHash, which legacy
	// import-time writers polluted (a losing sibling stamped as "head"
	// permanently blocked the authorized branch switch that would have let
	// the node rejoin the committed chain).
	if werr := rawdb.WriteHotStuffCommittedHead(tx, hash); werr != nil {
		return werr
	}
	// Leader-driven imports return SideStatTy before writeHeadBlock, which is
	// the ordinary TxLookup writer. Persist the canonical block's lookup
	// entries here so eth_getTransactionByHash/Receipt can resolve live
	// HotStuff transactions as soon as the commit becomes durable.
	// With the tail tier on, the newest blocks are indexed in memory and
	// sealed into RecSplit segments, and nothing is written here: one row
	// per transaction keyed by transaction hash dirtied thousands of
	// scattered pages and made mdbx_txn_commit 94.6% of this phase.
	tLookup := time.Now()
	if bc.txIndexer == nil {
		rawdb.WriteTxLookupEntries(tx, blk)
	} else {
		res.indexed = blk
	}
	res.dLookup = time.Since(tLookup)
	// currentBlock is published AFTER the MDBX commit below succeeds —
	// publishing inside the closure advertised a head whose canonical
	// rows never became durable when commit failed (RPC then served a
	// phantom head and the miner's height gate keyed off it).
	// Canonical rows changed under any read-through layer: invalidate it, or
	// by-number readers (RPC, the catch-up range SERVER) keep returning the
	// pre-rewrite chain indefinitely — observed live: a peer catching up was
	// fed a stale, non-linked canonical sequence and wedged. unwindForReimport
	// already does this; the commit-time rewrite needs it just as much.
	if rewrote {
		if cache := layered.ExtractCache(bc.ChainDB); cache != nil {
			cache.Clear()
		}
	}
	// Once per committed block, duplicating what "hotstuff: block committed"
	// already reports; a rewrite of the canonical chain is the part worth
	// surfacing and it is logged where it happens.
	log.Debug("commit-to-canonical applied", "number", blk.Number64().Uint64(), "hash", hash.Hex())
	res.number = blk.Number64().Uint64()
	res.blk = blk
	res.notify = true
	return nil
}

// publishCanonicalHead publishes the committed head in memory. It runs AFTER
// the MDBX commit succeeds: publishing inside the transaction advertised a
// head whose canonical rows never became durable when commit failed.
func (bc *BlockChain) publishCanonicalHead(res *canonicalCommit) {
	if res.blk != nil {
		bc.currentBlock.Store(res.blk)
		n42HeadNumberGauge.Set(res.blk.Number64().Uint64())
	}
}

// indexCanonicalCommit hands the committed block's transaction hashes to the
// tail index, when one owns transaction lookups.
func (bc *BlockChain) indexCanonicalCommit(res *canonicalCommit) {
	if res.indexed != nil {
		txs := res.indexed.Transactions()
		hashes := make([]types.Hash, len(txs))
		// Memoised on the cached instance; a fresh decode still hashes, but
		// across the cores rather than one.
		workers := runtime.GOMAXPROCS(0)
		if workers > 32 {
			workers = 32
		}
		if len(txs) < 4096 || workers < 2 {
			for i, tx := range txs {
				hashes[i] = tx.Hash()
			}
		} else {
			var wg sync.WaitGroup
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func(start int) {
					defer wg.Done()
					for i := start; i < len(txs); i += workers {
						hashes[i] = txs[i].Hash()
					}
				}(w)
			}
			wg.Wait()
		}
		bc.txIndexer.Add(res.indexed.Number64().Uint64(), hashes)
	}
}

// notifyCanonicalCommit runs the post-commit notifications.
func (bc *BlockChain) notifyCanonicalCommit(res *canonicalCommit) {
	// HotStuff imports candidates as side blocks and advances the canonical
	// head only here. Notify after the database transaction commits: the
	// import-time canonical callback is intentionally bypassed on this path.
	if res.notify {
		bc.notifyBlockCommitted(res.number)
		// Every validator must retire executed pool transactions and refresh
		// head subscribers. A local seal is only a speculative candidate on
		// HotStuff; followers never emit that miner event at all.
		event.GlobalEvent.Send(common.ChainHighestBlock{Block: *res.blk, Inserted: true})
	}
}
