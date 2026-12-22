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
//
// BlockChain read helpers. Exposes methods like GetBlockByNumber,
// GetHeaderByHash, StateAt, GetReceiptsByHash and GetLogsByNumber
// used by the RPC layer and sync pipeline. Operates against
// read-only MDBX transactions so callers never block the insert
// pipeline.

package internal

// =============================================================================
// BlockChain Reader Methods
// =============================================================================
//
// This file contains read-only query methods for the BlockChain.
// These methods do not modify blockchain state and are safe for concurrent access.
//
// Method categories:
//   - Chain configuration: Config, Engine, DB
//   - Block access: GetBlock*, HasBlock, CurrentBlock, GenesisBlock
//   - Header access: GetHeader*, GetCanonicalHash, GetBlockNumber, GetTd
//   - Receipt/Log access: GetReceipts, GetLogs
//   - State access: StateAt, HasState, HasBlockAndState
//   - Deposit/Reward: GetDepositInfo, GetAccountRewardUnpaid
//   - Lifecycle: Quit

import (
	"fmt"

	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/contracts/deposit"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// =============================================================================
// Chain Configuration Access
// =============================================================================

// Config returns the chain configuration.
func (bc *BlockChain) Config() *params.ChainConfig {
	return bc.chainConfig
}

// Engine returns the consensus engine.
// Returns interface{} to avoid circular dependency with consensus package.
func (bc *BlockChain) Engine() interface{} {
	return bc.engine
}

// DB returns the underlying database.
func (bc *BlockChain) DB() kv.RwDB {
	return bc.ChainDB
}

// =============================================================================
// Block Access
// =============================================================================

// CurrentBlock returns the current head block.
func (bc *BlockChain) CurrentBlock() block.IBlock {
	return bc.currentBlock.Load()
}

// GenesisBlock returns the genesis block.
func (bc *BlockChain) GenesisBlock() block.IBlock {
	return bc.genesisBlock
}

// Blocks returns all cached blocks.
func (bc *BlockChain) Blocks() []block.IBlock {
	return bc.blocks
}

// GetBlock retrieves a block from the database by hash and number.
// Returns nil if the block is not found.
func (bc *BlockChain) GetBlock(hash types.Hash, number uint64) block.IBlock {
	if hash == (types.Hash{}) {
		return nil
	}

	if blk, ok := bc.blockCache.Get(hash); ok {
		blockCacheHits.Inc()
		return blk
	}
	blockCacheMisses.Inc()
	// Applied, its write in flight (lag_writer.go).
	if j := bc.lagWritePending(hash); j != nil && j.number == number {
		return j.blk
	}

	tx, err := bc.ChainDB.BeginRo(bc.ctx)
	if err != nil {
		return nil
	}
	defer tx.Rollback()
	blk := rawdb.ReadBlock(tx, hash, number)
	if blk == nil {
		return nil
	}
	bc.blockCache.Add(hash, blk)
	return blk
}

// GetBlockByHash retrieves a block by its hash.
func (bc *BlockChain) GetBlockByHash(h types.Hash) (block.IBlock, error) {
	number := bc.GetBlockNumber(h)
	if nil == number {
		return nil, errBlockDoesNotExist
	}
	return bc.GetBlock(h, *number), nil
}

// GetBlockByNumber retrieves a block by its number.
func (bc *BlockChain) GetBlockByNumber(number *uint256.Int) (block.IBlock, error) {
	var hash types.Hash
	var hashErr error
	if err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		hash, hashErr = rawdb.ReadCanonicalHash(tx, number.Uint64())
		return hashErr
	}); err != nil {
		return nil, err
	}

	if hash == (types.Hash{}) {
		return nil, nil
	}
	return bc.GetBlock(hash, number.Uint64()), nil
}

// GetBlocksFromHash retrieves a number of blocks starting from a given hash,
// going backwards (towards genesis).
func (bc *BlockChain) GetBlocksFromHash(hash types.Hash, n int) (blocks []block.IBlock) {
	var number *uint64
	if num, ok := bc.numberCache.Get(hash); ok {
		number = &num
	} else {
		bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
			number = rawdb.ReadHeaderNumber(tx, hash)
			return nil
		})
		if number == nil {
			return nil
		}
		bc.numberCache.Add(hash, *number)
	}

	for i := 0; i < n; i++ {
		blk := bc.GetBlock(hash, *number)
		if blk == nil {
			break
		}

		blocks = append(blocks, blk)
		hash = blk.ParentHash()
		if *number == 0 {
			break
		}
		*number--
	}
	return blocks
}

// HasBlock checks if a block exists in the database.
func (bc *BlockChain) HasBlock(hash types.Hash, number uint64) bool {
	var flag bool
	if bc.blockCache.Contains(hash) {
		return true
	}
	if j := bc.lagWritePending(hash); j != nil && j.number == number {
		return true // applied, its write in flight (lag_writer.go)
	}

	bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		flag = rawdb.HasHeader(tx, hash, number)
		return nil
	})

	return flag
}

// =============================================================================
// Header Access
// =============================================================================

// GetHeader retrieves a block header by hash and number.
func (bc *BlockChain) GetHeader(h types.Hash, number *uint256.Int) block.IHeader {
	// Short circuit if the header's already in the cache, retrieve otherwise
	if header, ok := bc.headerCache.Get(h); ok {
		headerCacheHits.Inc()
		return header
	}
	headerCacheMisses.Inc()
	if hdr := bc.pendingHeader(h, number.Uint64()); hdr != nil {
		return hdr
	}

	tx, err := bc.ChainDB.BeginRo(bc.ctx)
	if err != nil {
		return nil
	}
	defer tx.Rollback()
	header := rawdb.ReadHeader(tx, h, number.Uint64())
	if nil == header {
		return nil
	}

	bc.headerCache.Add(h, header)
	return header
}

// GetHeaderByNumber retrieves a block header by number.
func (bc *BlockChain) GetHeaderByNumber(number *uint256.Int) block.IHeader {
	tx, err := bc.ChainDB.BeginRo(bc.ctx)
	if err != nil {
		log.Error("cannot open chain db", "err", err)
		return nil
	}
	defer tx.Rollback()

	hash, err := rawdb.ReadCanonicalHash(tx, number.Uint64())
	if err != nil {
		log.Error("cannot open chain db", "err", err)
		return nil
	}
	if hash == (types.Hash{}) {
		return nil
	}

	if header, ok := bc.headerCache.Get(hash); ok {
		return header
	}
	header := rawdb.ReadHeader(tx, hash, number.Uint64())
	if nil == header {
		return nil
	}
	bc.headerCache.Add(hash, header)
	return header
}

// GetHeaderByHash retrieves a block header by hash.
func (bc *BlockChain) GetHeaderByHash(h types.Hash) (block.IHeader, error) {
	// The cache first: a header this node sealed and has not written yet is
	// there (RememberSealedHeader) and has no number row in the store --
	// looking the number up first returned nil for it, and the speculative
	// build chained on that block derived no committee-evidence link (round
	// 35zp).
	if header, ok := bc.headerCache.Get(h); ok {
		return header, nil
	}
	number := bc.GetBlockNumber(h)
	if number == nil {
		return nil, nil
	}

	return bc.GetHeader(h, uint256.NewInt(*number)), nil
}

// GetCanonicalHash returns the canonical hash for a given block number.
func (bc *BlockChain) GetCanonicalHash(number *uint256.Int) types.Hash {
	tx, err := bc.ChainDB.BeginRo(bc.ctx)
	if err != nil {
		return types.Hash{}
	}
	defer tx.Rollback()

	hash, err := rawdb.ReadCanonicalHash(tx, number.Uint64())
	if err != nil {
		return types.Hash{}
	}
	return hash
}

// HotStuffCommittedHead returns the block the QC-committed head marker
// (rawdb HotStuffCommittedHead, written only by CommitToCanonical and by the
// snapshot-join import) names. ok is false when no commit was ever recorded.
// err is set when the marker is present but cannot be trusted as the top of
// the canonical committed prefix: its header is missing, or the canonical
// row at its height names a different block.
//
// Unlike CurrentBlock this never reports a block that was only applied: it
// is the height a by-number range server may serve up to.
func (bc *BlockChain) HotStuffCommittedHead() (number uint64, hash types.Hash, ok bool, err error) {
	err = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		hash = rawdb.ReadHotStuffCommittedHead(tx)
		if hash == (types.Hash{}) {
			return nil
		}
		n := rawdb.ReadHeaderNumber(tx, hash)
		if n == nil {
			return fmt.Errorf("committed head %x has no header number", hash[:8])
		}
		canon, cerr := rawdb.ReadCanonicalHash(tx, *n)
		if cerr != nil {
			return cerr
		}
		if canon != hash {
			return fmt.Errorf("committed head %d/%x is not canonical (canonical %x)", *n, hash[:8], canon[:8])
		}
		number, ok = *n, true
		return nil
	})
	if err != nil {
		return 0, hash, false, err
	}
	return number, hash, ok, nil
}

// GetBlockNumber retrieves the block number for a given hash.
func (bc *BlockChain) GetBlockNumber(hash types.Hash) *uint64 {
	if cached, ok := bc.numberCache.Get(hash); ok {
		return &cached
	}
	tx, err := bc.ChainDB.BeginRo(bc.ctx)
	if err != nil {
		return nil
	}
	defer tx.Rollback()
	number := rawdb.ReadHeaderNumber(tx, hash)
	if number != nil {
		bc.numberCache.Add(hash, *number)
	}
	return number
}

// GetTd retrieves the total difficulty for a block.
func (bc *BlockChain) GetTd(hash types.Hash, number *uint256.Int) *uint256.Int {
	if td, ok := bc.tdCache.Get(hash); ok {
		tdCacheHits.Inc()
		return td
	}
	tdCacheMisses.Inc()

	var td *uint256.Int
	_ = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		ptd, err := rawdb.ReadTd(tx, hash, number.Uint64())
		if err != nil {
			return err
		}
		td = ptd
		return nil
	})

	if td != nil {
		bc.tdCache.Add(hash, td)
	}
	return td
}

// =============================================================================
// Receipt and Log Access
// =============================================================================

// GetReceipts retrieves receipts for a block by hash.
func (bc *BlockChain) GetReceipts(blockHash types.Hash) (block.Receipts, error) {
	rtx, err := bc.ChainDB.BeginRo(bc.ctx)
	if err != nil {
		return nil, err
	}
	defer rtx.Rollback()
	// Same contract as rawdb.ReadReceiptsByHash: receipts are stored by
	// number, so a hash that lost its height to a sibling gets nothing. The
	// canonical check runs on every call, cache hit or not.
	number := rawdb.ReadHeaderNumber(rtx, blockHash)
	if number == nil {
		return nil, nil
	}
	canonicalHash, err := rawdb.ReadCanonicalHash(rtx, *number)
	if err != nil {
		return nil, fmt.Errorf("requested non-canonical hash %x. canonical=%x", blockHash, canonicalHash)
	}
	if canonicalHash != (types.Hash{}) && canonicalHash != blockHash {
		return nil, nil
	}
	if receipts, ok := bc.receiptCache.get(blockHash); ok {
		return receipts, nil
	}
	load := func() (block.Receipts, error) {
		// The block the RPC caller just read is usually in blockCache:
		// deriving the receipt metadata from it skips a second body decode.
		var blk *block.Block
		if bc.blockCache != nil {
			blk, _ = bc.blockCache.Get(blockHash)
		}
		if blk == nil {
			if blk = rawdb.ReadBlock(rtx, blockHash, *number); blk == nil {
				return nil, nil
			}
		}
		return rawdb.ReadReceipts(rtx, blk, nil), nil
	}
	// An empty canonical row (a just-applied HotStuff block before
	// CommitToCanonical) is served but neither cached nor shared.
	if canonicalHash != blockHash {
		return load()
	}
	// Concurrent misses for one block (an explorer batch of per-transaction
	// receipt calls) decode it once.
	return bc.receiptCache.load(blockHash, func() (block.Receipts, error) {
		receipts, err := load()
		if err == nil && receipts != nil {
			bc.receiptCache.add(blockHash, receipts)
		}
		return receipts, err
	})
}

// GetLogs retrieves all logs for a block by hash.
func (bc *BlockChain) GetLogs(blockHash types.Hash) ([][]*block.Log, error) {
	receipts, err := bc.GetReceipts(blockHash)
	if err != nil {
		return nil, err
	}

	logs := make([][]*block.Log, len(receipts))
	for i, receipt := range receipts {
		logs[i] = receipt.Logs
	}
	return logs, nil
}

// =============================================================================
// State Access
// =============================================================================

// StateAt returns a new state at the given block number.
// Returns interface{} to avoid circular dependency.
func (bc *BlockChain) StateAt(tx kv.Tx, blockNr uint64) interface{} {
	// Below the sealed horizon the changesets are in aux era files; the
	// PlainState history walk would resolve into the gap and produce
	// silently wrong state (zero/latest values). Refuse instead.
	if se := rawdb.AncientSealedEnd(); se > 0 && blockNr < se {
		log.Warn("StateAt below sealed horizon refused", "block", blockNr, "sealedEnd", se)
		return nil
	}
	reader := state.NewPlainState(tx, blockNr+1)
	return state.New(reader)
}

// HasState checks if the state for a block exists.
func (bc *BlockChain) HasState(hash types.Hash) bool {
	tx, err := bc.ChainDB.BeginRo(bc.ctx)
	if err != nil {
		return false
	}
	defer tx.Rollback()
	is, err := rawdb.IsCanonicalHash(tx, hash)
	if err != nil {
		return false
	}
	return is
}

// HasBlockAndState checks if a block and its state exist.
//
// It answers a boolean, so it must not decode a block to do it. It used to
// call GetBlock, which reads the header, then reads the body, then decodes
// every transaction in it -- and then caches the whole thing in bc.blockCache.
// In a 40k-tx/s heap profile of a fleet node that path -- HasBlockAndState ->
// GetBlock -> ReadBlock -> CanonicalTransactions -- held 2.07 GB, 37% of the
// node's entire live heap, for two bits of information.
//
// That is a MEMORY saving and only a memory saving. An earlier version of this
// comment said each imported block "dragged up to two foreign 22,857-tx bodies
// through a full decode"; measured over 104 full blocks it does not, and
// ValidateBody's cost per transaction did not move (0.852 -> 0.891 us/tx).
// The reason is in ReadBlock and GetBlock, both of which could have been read
// before predicting otherwise: ReadBlock reads the HEADER first and returns
// nil before touching the body, and an incoming block's header is not stored
// until after validation -- so that call never reached a decode. The parent
// call hit bc.blockCache, which had just cached the parent on import -- so
// neither did that one. On the steady-state forward path both calls were
// already cheap; the 2.07 GB is the cache HOLDING blocks decoded on the paths
// that do miss (restart, reorg, gap fill), not a per-block decode.
//
// The predicate is unchanged. GetBlock returns non-nil exactly when the header
// and the body are both stored, which is what hasStoredBlock tests directly,
// and NewBlockFromStorage builds the block with the hash it was looked up by,
// so HasState(blk.Hash()) was always HasState(hash).
//
// Dropping the incidental blockCache fill is deliberate, not collateral: the
// entries it added are duplicate blocks and parents, and execution needs the
// parent's STATE, never its transactions.
func (bc *BlockChain) HasBlockAndState(hash types.Hash, number uint64) bool {
	if !bc.hasStoredBlock(hash, number) {
		return false
	}
	return bc.HasState(hash)
}

// hasStoredBlock reports whether both the header and the body of a block are
// present, without decoding the body's transactions. rawdb.HasBlock is the
// body half (it reads the 12-byte storage record and falls back to the sealed
// ancient range); HasHeader is the other half. Together they are the condition
// rawdb.ReadBlock checks before it decodes anything.
func (bc *BlockChain) hasStoredBlock(hash types.Hash, number uint64) bool {
	if hash == (types.Hash{}) {
		return false
	}
	if bc.blockCache.Contains(hash) {
		return true
	}
	var ok bool
	//nolint:errcheck // View's error only leaves ok false, which is the safe answer.
	bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		ok = rawdb.HasHeader(tx, hash, number) && rawdb.HasBlock(tx, hash, number)
		return nil
	})
	return ok
}

// =============================================================================
// Deposit and Reward Access
// =============================================================================

// GetDepositInfo retrieves deposit information for an address.
func (bc *BlockChain) GetDepositInfo(address types.Address) (*uint256.Int, *uint256.Int) {
	var info *deposit.Info
	bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		info = deposit.GetDepositInfo(tx, address)
		return nil
	})
	if nil == info {
		return nil, nil
	}
	return info.RewardPerBlock, info.MaxRewardPerEpoch
}

// GetAccountRewardUnpaid retrieves unpaid rewards for an account.
func (bc *BlockChain) GetAccountRewardUnpaid(account types.Address) (*uint256.Int, error) {
	var value *uint256.Int
	var err error
	bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		value, err = rawdb.GetAccountReward(tx, account)
		return nil
	})
	return value, err
}

// =============================================================================
// Lifecycle
// =============================================================================

// Quit returns a channel that is closed when the blockchain is stopping.
func (bc *BlockChain) Quit() <-chan struct{} {
	return bc.ctx.Done()
}

// EarliestBlock returns the earliest block number that still has full data
// available after history expiry (EIP-4444). Returns 0 if no history has
// been expired (i.e. all blocks are available).
func (bc *BlockChain) EarliestBlock() uint64 {
	var earliest uint64
	if err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		val, err := rawdb.ReadEarliestBlock(tx)
		if err != nil {
			return err
		}
		earliest = val
		return nil
	}); err != nil {
		log.Warn("EarliestBlock: failed to read from DB", "err", err)
	}
	if a := rawdb.AncientEarliestExecBlock(); a > earliest {
		earliest = a
	}
	return earliest
}

// headerPrewarmEngine is the optional engine side of PrewarmHeaders.
type headerPrewarmEngine interface {
	PrewarmHeaders(chain consensus.ChainHeaderReader, headers []block.IHeader)
}

// PrewarmHeaders lets the consensus engine run the signature checks of a
// batch of headers ahead of a one-block-at-a-time import (catch-up), so
// VerifyHeader finds them cached. It decides nothing; engines without the
// hook ignore it.
func (bc *BlockChain) PrewarmHeaders(headers []block.IHeader) {
	if p, ok := bc.engine.(headerPrewarmEngine); ok {
		p.PrewarmHeaders(bc, headers)
	}
}
