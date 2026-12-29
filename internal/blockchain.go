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
// BlockChain core lifecycle and chain-insert orchestration. Owns the
// canonical head pointer, manages import locks, drives header /
// block validation through BlockValidator and StateProcessor, and
// integrates the freezer, pruner and state commitment layers. Types
// and constants live in blockchain_types.go; read and write helper
// methods live in blockchain_reader.go and blockchain_write.go.

package internal

// This file contains the core lifecycle and chain-insert orchestration logic.
// Types and constants: blockchain_types.go
// Write methods: blockchain_write.go
// Read methods: blockchain_reader.go

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/holiman/uint256"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/common/utils"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/exex"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/internal/zkprover"
	"github.com/n42blockchain/N42/internal/zkverifier"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/layered"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	event "github.com/n42blockchain/N42/modules/event/v2"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/rawdb/freezer"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/modules/state/snapshot"
	"github.com/n42blockchain/N42/modules/state/witness"
	"github.com/n42blockchain/N42/params"
)

// =============================================================================
// Constructor
// =============================================================================

func NewBlockChain(ctx context.Context, genesisBlock block.IBlock, engine consensus.Engine, db kv.RwDB, p2p p2p.P2P, config *params.ChainConfig) (common.IBlockChain, error) {
	c, cancel := context.WithCancel(ctx)
	// Select the transaction-root encoding for this chain. Both Ethereum EL
	// commitment schemes use the standard MPT root over RLP transactions
	// (block.TxRoot -> DeriveShaErigon); native N42 schemes retain the legacy
	// proto keccak-concat root for historical hash continuity. Must be set
	// before any block is produced or validated.
	block.UseEthereumTxRoot = config != nil && (config.StateScheme == string(params.StateCommitmentPresetQMDB) || config.StateScheme == string(params.StateCommitmentPresetEthereumMPT))
	if err := params.CheckPerfOnlyEnv(config, os.Environ()); err != nil {
		cancel()
		return nil, err
	}
	if err := checkPerfS1Config(config); err != nil {
		cancel()
		return nil, err
	}
	if err := checkPerfU1Config(config); err != nil {
		cancel()
		return nil, err
	}
	if err := checkPerfS2Config(config); err != nil {
		cancel()
		return nil, err
	}
	if err := checkPerfFrameLogSync(config); err != nil {
		cancel()
		return nil, err
	}
	if err := checkPerfEntryPack(config); err != nil {
		cancel()
		return nil, err
	}
	if err := checkPerfFrameLogGroup(config); err != nil {
		cancel()
		return nil, err
	}
	block.TxRootBlake3Time = txRootBlake3Time(config)
	block.DeferredExecutionTime = deferredExecutionTime(config)
	if block.DeferredExecutionTime != 0 && !nativeQMDBChain(config) {
		cancel()
		return nil, errors.New("deferredExecutionTime is set but the chain is not the native QMDB chain: the stored execution results and the applied marker it relies on exist only there")
	}
	concreteGenesis, err := requireConcreteBlock(genesisBlock, "unexpected genesis block type")
	if err != nil {
		cancel()
		return nil, err
	}
	if _, err := requireBlockNumber(concreteGenesis, "genesis block number unavailable"); err != nil {
		cancel()
		return nil, err
	}
	if err := db.View(c, changeset.CheckPackedForm); err != nil {
		cancel()
		return nil, err
	}
	var current *block.Block

	if err := db.View(c, func(tx kv.Tx) error {
		current = rawdb.ReadCurrentBlock(tx)
		if current == nil {
			current = concreteGenesis
		}
		return nil
	}); err != nil {
		log.Warnf("failed to read current block from database, using genesis: %v", err)
		current = concreteGenesis
	}
	currentNumber, err := requireBlockNumber(current, "current block number unavailable")
	if err != nil {
		cancel()
		return nil, err
	}

	blockCache := newBlockLRU(blockCacheLimit, blockCacheMaxTxs, blockCacheMinBlocks)
	futureBlocks, _ := lru.New[types.Hash, *block.Block](maxFutureBlocks)
	receiptsCache := newReceiptsCache(receiptsCacheLimit, receiptsCacheBudget)
	tdCache, _ := lru.New[types.Hash, *uint256.Int](tdCacheLimit)
	numberCache, _ := lru.New[types.Hash, uint64](numberCacheLimit)
	headerCache, _ := lru.New[types.Hash, *block.Header](headerCacheLimit)
	witnessCache, _ := lru.New[types.Hash, *witness.BlockWitness](witnessCacheLimit)

	bc := &BlockChain{
		chainConfig:   config,
		genesisBlock:  genesisBlock,
		blocks:        []block.IBlock{},
		ChainDB:       db,
		ctx:           c,
		cancel:        cancel,
		insertLock:    make(chan struct{}, 1),
		peers:         make(map[peer.ID]bool),
		errorCh:       make(chan error, 1),
		p2p:           p2p,
		latestBlockCh: make(chan block.IBlock, 50),
		engine:        engine,
		blockCache:    blockCache,
		tdCache:       tdCache,
		futureBlocks:  futureBlocks,
		receiptCache:  receiptsCache,
		numberCache:   numberCache,
		headerCache:   headerCache,
		witnessCache:  witnessCache,
	}

	bc.currentBlock.Store(current)
	headBlockGauge.Set(currentNumber.Uint64())
	n42HeadNumberGauge.Set(currentNumber.Uint64())
	headGasUsedGauge.Set(current.GasUsed())
	headGasLimitGauge.Set(current.GasLimit())
	headTransactionsGauge.Set(uint64(len(current.Transactions())))
	bc.forker = NewForkChoice(bc, nil)
	bc.process = NewStateProcessor(config, bc, engine)
	bc.validator = NewBlockValidator(config, bc, engine)

	bc.startPerfS1()
	startPerfS2()
	startPerfFrameLogSync()
	return bc, nil
}

// SetParallelEVM enables or disables Block-STM parallel transaction execution.
func (bc *BlockChain) SetParallelEVM(enabled bool) {
	bc.parallelEVM = enabled
	if enabled {
		log.Info("Block-STM parallel EVM execution enabled")
	}
}

// SetPrefetch enables or disables state prefetching before block execution.
func (bc *BlockChain) SetPrefetch(enabled bool) {
	bc.prefetchEnabled = enabled
	if enabled {
		log.Info("State prefetching enabled")
	}
}

// SetPrefetchPredictor enables predictive slot prefetching based on historical access patterns.
// Also wires the predictor as a SlotAccessRecorder so SLOAD feeds it learning data.
func (bc *BlockChain) SetPrefetchPredictor(p *PrefetchPredictor) {
	bc.prefetchPredictor = p
	if p != nil {
		log.Info("Predictive slot prefetching enabled")
		if sp, ok := bc.process.(*StateProcessor); ok {
			sp.SetSlotRecorder(p)
		}
	}
}

// TxIndexer receives committed blocks' transaction hashes for a lookup index
// kept outside the consensus write path.
//
// Writing one MDBX row per transaction inside the commit transaction cost
// 2,700 ms of a 3.53 s block cycle at a 480M gas ceiling -- 94.6% of it in
// mdbx_txn_commit, because 22,857 hash-keyed rows touch nearly that many
// separate B-tree leaves. When an indexer is attached, nothing is written here
// and it owns the newest blocks instead. Add takes ownership of hashes.
type TxIndexer interface {
	Add(number uint64, hashes []types.Hash)
}

// SetTxIndexer attaches an index for the newest blocks. Must be set before the
// first commit, or the blocks in between are written to neither tier.
func (bc *BlockChain) SetTxIndexer(ix TxIndexer) {
	bc.txIndexer = ix
	log.Info("Transaction lookup index attached; commit path will not write the table")
}

// SenderHintSource resolves a transaction hash to the pool's copy of that
// transaction, or nil. Declared as an interface for the same reason TxIndexer
// is: the pool package imports this one.
//
// Import-path sender recovery uses it as a cache: a transaction that reached
// the pool already paid its secp256k1 recovery at admission, and the wire copy
// in an imported block is the same signature bytes (same hash), so the pool
// copy's cached sender — re-derived through the block's own signer, which
// verifies the cache actually belongs to that signer — is byte-identical to
// what recovering the wire copy would produce. Measured on a saturated fleet,
// recovery was 260 ms of a 516 ms import (22,857 transactions, 8 workers), all
// of it re-deriving senders the pool had already derived.
type SenderHintSource interface {
	GetTx(hash types.Hash) *transaction.Transaction
}

// SetSenderHintSource attaches the transaction pool as a sender cache for
// block import. Purely an accelerator: a nil source, a miss, or a signer
// mismatch all fall back to plain recovery.
func (bc *BlockChain) SetSenderHintSource(s SenderHintSource) {
	bc.senderHints = s
	log.Info("Sender hint source attached; block import will reuse pool-recovered senders")
}

// SetExecutedHook attaches the early-vote notification: fired the moment a
// block's execution and state validation succeed during import, before the
// block is persisted, so consensus voting can overlap the MDBX commit. On a
// profile-1 chain only the prepare vote may follow it; the commit vote waits
// for the post-persist import notice (AM35).
func (bc *BlockChain) SetExecutedHook(h func(hash, txHash, parentHash types.Hash, number uint64, extra []byte)) {
	bc.executedHook = h
	log.Info("Executed hook attached; consensus votes will not wait for block persistence")
}

// SetUnwoundHook attaches the unwind notification: after a branch-switch
// unwind's transaction commits, h receives the hashes of the applied blocks
// it reverted (head first). It is called synchronously, under the chain
// mutation lock and outside any database transaction, so the consensus
// marks are dropped before the incoming block (or a re-import of a reverted
// one) can deliver a new import notice. A rolled-back unwind never calls it.
func (bc *BlockChain) SetUnwoundHook(h func(hashes []types.Hash)) {
	bc.unwoundHook = h
}

// WaitBlockPersisted blocks until the given block's header is readable (its
// write transaction committed — headers land atomically with state) or the
// timeout passes. The early-vote path lets a view advance while the previous
// block's persistence is still in flight, so a leader triggered at the view
// change may need to wait a few milliseconds before building on it.
// WaitBlockApplied waits until hash is the applied head (the QMDB applied
// marker), the state a build on it must read. Persisted is not enough: a
// sibling's header is stored before its state is applied.
func (bc *BlockChain) WaitBlockApplied(hash types.Hash, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if bc.AppliedHeadIs(hash) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-bc.ctx.Done():
			return false
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (bc *BlockChain) WaitBlockPersisted(hash types.Hash, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		found := false
		_ = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
			found = rawdb.ReadHeaderNumber(tx, hash) != nil
			return nil
		})
		if found {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-bc.ctx.Done():
			return false
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// SetFreezer attaches the ancient data freezer to the blockchain.
// It accepts any implementation of freezer.FreezerAPI. If the concrete type
// is *freezer.Freezer, an AncientReader is also created for high-level access.
func (bc *BlockChain) SetFreezer(f freezer.FreezerAPI) {
	bc.freezer = f
	if concrete, ok := f.(*freezer.Freezer); ok {
		bc.ancientReader = freezer.NewAncientReader(concrete)
	}
	log.Info("Ancient data freezer attached", "frozen", f.Frozen())
}

// SetExExManager attaches an Execution Extensions manager to the blockchain.
// The manager will receive notifications after each block commit or revert.
func (bc *BlockChain) SetExExManager(m *exex.Manager) {
	bc.exexManager = m
	log.Info("ExEx manager attached to blockchain")
}

// ExExManager returns the attached ExEx manager, or nil if not configured.
func (bc *BlockChain) ExExManager() *exex.Manager {
	return bc.exexManager
}

// SetOnBlockCommitted installs a generic canonical-commit hook, called
// alongside the ExEx notification for every newly-canonical block on every
// node (leader or follower) — unlike consensus.BlockImportNotifier, which is
// a single HotStuff-owned slot, this is a plain callback any package-agnostic
// consumer can attach without introducing a blockchain -> consumer import
// (e.g. mobile-attestation cohort merge uses block height as its
// cross-node coordination clock; see internal/mobileverify/coordinator.go).
func (bc *BlockChain) SetOnBlockCommitted(fn func(number uint64)) {
	bc.onBlockCommittedMu.Lock()
	bc.onBlockCommitted = fn
	bc.onBlockCommittedMu.Unlock()
}

// RememberSealedHeader makes a just-sealed header findable by GetHeader /
// GetHeaderByHash before its block is written: a speculative build chained
// on this node's own unwritten block (track 3c) needs the engine's Prepare
// to find the parent header -- its committee-evidence link (ParentBeaconRoot)
// and its time derive from it. Round 35zo: without it the chained header
// carried no link and every follower rejected the block. ForgetSealedHeader
// drops it again when the seal is discarded.
func (bc *BlockChain) RememberSealedHeader(h *block.Header) {
	if h == nil || bc.headerCache == nil {
		return
	}
	bc.headerCache.Add(h.Hash(), h)
}

// ForgetStoredBlock drops hash from the in-memory block and header caches,
// for a caller that deleted the stored block (the snapshot start's failed
// next-block insert): HasBlock and HasBlockAndState consult the block cache
// before the database, and a cached copy would keep the block "known".
func (bc *BlockChain) ForgetStoredBlock(hash types.Hash) {
	if bc.blockCache != nil {
		bc.blockCache.Remove(hash)
	}
	if bc.headerCache != nil {
		bc.headerCache.Remove(hash)
	}
}

func (bc *BlockChain) ForgetSealedHeader(hash types.Hash) {
	if bc.headerCache == nil {
		return
	}
	bc.headerCache.Remove(hash)
}

func (bc *BlockChain) notifyBlockCommitted(number uint64) {
	bc.onBlockCommittedMu.RLock()
	fn := bc.onBlockCommitted
	bc.onBlockCommittedMu.RUnlock()
	if fn != nil {
		fn(number)
	}
}

// SetSnapshotTree attaches a snapshot acceleration tree to the blockchain.
// The tree caches recent block state diffs for fast reads without DB access.
func (bc *BlockChain) SetSnapshotTree(tree *snapshot.Tree) {
	bc.snapshotTree = tree
	log.Info("Snapshot acceleration tree attached")
}

// SnapshotTree returns the attached snapshot tree, or nil if not configured.
func (bc *BlockChain) SnapshotTree() *snapshot.Tree {
	return bc.snapshotTree
}

// SetJMTCommitment enables the Jellyfish Merkle Tree state commitment.
func (bc *BlockChain) SetJMTCommitment(c *commitment.JMTCommitment) {
	bc.jmtCommitment = c
	bc.jmtEnabled = true
	bc.SetStateProofProvider(NewJMTStateProofProvider(c))
	log.Info("JMT state commitment enabled (Blake3)")
}

// SetJMTStoreRefresh sets the callback to refresh the JMT backing store's
// read transaction after each block commit.
func (bc *BlockChain) SetJMTStoreRefresh(fn func()) {
	bc.jmtStoreRefresh = fn
}

// SetBMTCommitment enables the Binary Merkle Tree state commitment.
func (bc *BlockChain) SetBMTCommitment(c *commitment.BMTCommitment) {
	bc.bmtCommitment = c
	bc.bmtEnabled = true
	log.Info("BMT state commitment enabled (Blake3, content-addressed)")
}

// SetVerkleCommitment enables the Verkle tree state commitment (experimental).
func (bc *BlockChain) SetVerkleCommitment(c *commitment.VerkleCommitment) {
	bc.verkleCommitment = c
	bc.verkleEnabled = true
	log.Info("Verkle state commitment enabled (IPA/Banderwagon, experimental)")
}

// SetMPTRootComputer enables persistent Ethereum MPT state root computation.
func (bc *BlockChain) SetMPTRootComputer(rc *commitment.MPTRootComputer) {
	bc.mptRootComputer = rc
	bc.mptEnabled = true
	log.Info("MPT state commitment enabled (Ethereum-compatible, HexPatriciaHashed)")
}

// SetLtHashCommitment enables the LtHash lattice state digest.
func (bc *BlockChain) SetLtHashCommitment(c *commitment.LtHashCommitment) {
	bc.ltHashCommitment = c
	bc.ltHashEnabled = true
	log.Info("LtHash lattice state digest enabled (BLAKE3 XOF 2048-byte)")
}

// LtHashCommitment returns the LtHash commitment, or nil if disabled.
func (bc *BlockChain) LtHashCommitment() *commitment.LtHashCommitment {
	return bc.ltHashCommitment
}

// SetRootComputer stores the RootComputer for injection into IntraBlockState.
func (bc *BlockChain) SetRootComputer(rc state.RootComputer) {
	bc.rootComputer = rc
}

// RootComputer returns the pluggable root computer (JMT + LtHash), or nil.
func (bc *BlockChain) RootComputer() state.RootComputer {
	return bc.rootComputer
}

// SetQMDBRootComputer installs the QMDB twig-forest root computer for live
// block production and marks QMDB enabled so writeBlockWithState flushes the
// positional entry log per block. Unlike JMT, QMDB injection is gated by its
// own flag (not jmtForBlockProcessing) and uses the default in-RAM key->slot
// index: the per-block evmRecord tx is read-only, so the index cannot be
// MDBX-backed on the live path.
func (bc *BlockChain) SetQMDBRootComputer(rc *commitment.QMDBRootComputer) {
	bc.qmdbRootComputer = rc
	bc.qmdbEnabled = true
}

// QMDBEnabled reports whether the chain commits with QMDB, i.e. whether it
// keeps an applied head that can run ahead of the canonical head.
func (bc *BlockChain) QMDBEnabled() bool { return bc.qmdbEnabled }

// NewMinerRootComputer returns an ISOLATED root computer for speculative block
// building. The miner/worker assembles candidate blocks that may never be
// committed (another validator's proposal may win the HotStuff round), so it
// must NOT mutate the live commitment tree. For QMDB this reloads a fresh twig
// forest from the DB at the current head — bc.qmdbRootComputer is untouched and
// there is no concurrent-mutation race. The instance is discarded with the
// block. Returns nil when no tree-based commitment is active (the miner then
// falls back to the default MPT state root). tx must be a read tx at the parent
// head; the QMDB DB state tracks the head because writeBlockWithState flushes
// per block.
// BuildParallel runs the builder's candidate list through Block-STM on ibs
// (lenient: failed candidates are dropped) and returns the survivors with
// their receipts. See StateProcessor.BuildParallel.
func (bc *BlockChain) BuildParallel(header *block.Header, txs []*transaction.Transaction, ibs *state.IntraBlockState, blockHashFunc func(n uint64) types.Hash) (included []*transaction.Transaction, receipts block.Receipts, usedGas uint64, failed int, err error) {
	sp, ok := bc.process.(*StateProcessor)
	if !ok || sp == nil {
		return nil, nil, 0, 0, ErrParallelNotApplicable
	}
	run, err := sp.BuildParallel(header, txs, ibs, blockHashFunc)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	return run.Included, run.Receipts, run.UsedGas, run.Failed, nil
}

// logStartupStateFingerprint prints, on every node, what the startup repair
// left behind: the live QMDB tree's root and append cursor, the applied
// marker, and the canonical head. Round 35z5: one node came up holding an
// uncommitted speculative block (slot 489598909 against the fleet's
// 489543974), reverted it, led the next view and sealed a root the other six
// did not compute -- and there was no way to tell from the logs whether its
// tree was already wrong here or only diverged when it executed. Seven of
// these lines, one per node, answer that in one grep.
func (bc *BlockChain) logStartupStateFingerprint() {
	if !bc.qmdbEnabled || bc.qmdbRootComputer == nil {
		return
	}
	root := bc.qmdbRootComputer.Root()
	nextSlot := bc.qmdbRootComputer.Tree().NextSlot()
	var appliedNum uint64
	var appliedHash types.Hash
	var haveApplied bool
	if err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		n, h, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil {
			return err
		}
		appliedNum, appliedHash, haveApplied = n, types.Hash(h), ok
		return nil
	}); err != nil {
		log.Warn("startup state fingerprint: applied marker unreadable", "err", err)
	}
	head := bc.CurrentBlock()
	headNum := uint64(0)
	headHash := types.Hash{}
	if head != nil {
		headNum = head.Number64().Uint64()
		headHash = head.Hash()
	}
	log.Info("startup state fingerprint",
		"treeRoot", fmt.Sprintf("%x", root[:8]), "nextSlot", nextSlot,
		"appliedNum", appliedNum, "appliedHash", fmt.Sprintf("%x", appliedHash[:8]),
		"haveApplied", haveApplied,
		"headNum", headNum, "headHash", fmt.Sprintf("%x", headHash[:8]))
}

// voidMinerRootTrust makes the builder's persistent speculative computer
// rebuild from the entry log on its next use. Its fast reload trusts its
// index below a cursor for THIS store's layout; an unwind or a failed-block
// revert rewrites entries below that cursor, and a trusted reload over the
// new layout yields a root the followers cannot reproduce. Round 35m, node2
// leading four views in a row: a stale seal at 13881479, a branch switch to
// the lowest-hash sibling, and its next speculative build proposed 13881480
// with a root six followers rejected (state root mismatch, zero
// transactions). The full rebuild is 10-23 s at 13.9M blocks, so only the
// mutating unwind voids it: the failed-block revert fires on routine paths
// (35m's relaunch: 48 voids in four minutes, every build a full reload,
// one block a minute).
func (bc *BlockChain) voidMinerRootTrust(reason string) {
	bc.minerRCMu.Lock()
	defer bc.minerRCMu.Unlock()
	if bc.minerRC != nil {
		bc.minerRC.VoidIndexTrust()
		log.Warn("miner speculative tree: index trust voided; next build rebuilds", "reason", reason)
	}
}

// minerAdoptAppends gates NewMinerRootComputer's own-block fast path; off by
// default until a fleet round has read it (QS_BLOCK_TIME_BUDGET, round 35zf).
var minerAdoptAppends = os.Getenv("N42_MINER_ADOPT_APPENDS") == "1"

// buildStallDiagEnabled gates S11's diagnostic mutex-wait timers on bc.lock
// (AlignAppliedBranch, InsertChainAuthorized) and minerRCMu
// (NewMinerRootComputer). Read once at start-up, same pattern as
// minerAdoptAppends above. Off by default: the extra time.Now() pair around
// each Lock() is skipped entirely, so a fleet round that has not opted in
// pays nothing. See docs/QS_BLOCK_TIME_BUDGET.md 6by/S11 and the matching
// switch in internal/miner/build_stall_watchdog.go.
var buildStallDiagEnabled = os.Getenv("N42_BUILD_STALL_DIAG") == "1"

// TakeBuildStallLockWait returns and resets the bc.lock wait time accumulated
// by AlignAppliedBranch/InsertChainAuthorized calls since the last call to
// this method. Diagnostic only: always zero unless N42_BUILD_STALL_DIAG=1.
func (bc *BlockChain) TakeBuildStallLockWait() time.Duration {
	return time.Duration(bc.buildStallLockWaitNs.Swap(0))
}

// TakeBuildStallRootLockWait is TakeBuildStallLockWait for minerRCMu (the
// lock NewMinerRootComputer shares with the startup pre-warm).
func (bc *BlockChain) TakeBuildStallRootLockWait() time.Duration {
	return time.Duration(bc.buildStallRootLockWaitNs.Swap(0))
}

// MinerAdoptAppends reports whether the miner tree keeps its own appends
// (N42_MINER_ADOPT_APPENDS=1), which is also what lets a speculative build
// chain on an own unwritten block; the worker snapshots each sealed block's
// post-state only in that mode.
func MinerAdoptAppends() bool { return minerAdoptAppends }

// NewMinerRootComputer returns the isolated computer a leader build seals
// its state root on, or (nil, nil) when the chain does not commit with QMDB.
// A reload failure is returned as an error rather than swallowed: the caller
// used to seal on the default root instead, a block no follower accepts and
// one whose stale write later panicked the worker (round 35r).
func (bc *BlockChain) NewMinerRootComputer(tx kv.Tx, parentRoot types.Hash) (state.RootComputer, error) {
	if !bc.qmdbEnabled {
		return nil, nil
	}
	// PERSISTENT speculative computer: a fresh instance pays a full index
	// rescan (5.9M point reads, ~5s IO-bound — invisible on CPU profiles) on
	// EVERY build, which alone consumed most of the 6s view window and kept
	// the network in its slow, timeout-riddled steady state. Reusing one
	// instance rides the sealed-twig O(meta) fast path: peel the previous
	// candidate's appends (restoring tree AND index to the last loaded
	// layout), then reload trusting the index below that cursor. Every doubt
	// falls back to the full rebuild inside ReloadForBuild.
	//
	// Serialization: only the miner worker's single build goroutine calls
	// this, so the computer needs no lock of its own. The lock exists for
	// PrewarmMinerRootComputer (startup only); S11 times a wait on it here
	// in case a slow pre-warm after a restart is what a future stall waits on.
	if buildStallDiagEnabled {
		t0 := time.Now()
		bc.minerRCMu.Lock()
		bc.buildStallRootLockWaitNs.Add(int64(time.Since(t0)))
	} else {
		bc.minerRCMu.Lock()
	}
	defer bc.minerRCMu.Unlock()
	rc := bc.minerRC
	if rc == nil {
		rc = commitment.NewQMDBRootComputer()
		rc.EnableUndoRecording() // the candidate peel below needs per-build undo
		bc.minerRC = rc
	}
	rc.SetCold(tx)
	// Own-block fast path (N42_MINER_ADOPT_APPENDS=1): the block this tree
	// built is the parent of the block about to be built -- its root is the
	// parent header's root, the live tree's cursor is where this tree's
	// appends end, and no branch switch is queued -- so the tree already IS
	// the parent's post-state. Keep it instead of peeling and re-reading
	// the same entries from disk (persistWait + reload, ~450 ms a block on
	// the leader at 163k). Anything else falls through to the reload.
	if minerAdoptAppends && len(bc.minerPendingUndo) == 0 && rc.HasUnwrittenBuild() &&
		parentRoot != (types.Hash{}) && rc.Root() == parentRoot && bc.qmdbRootComputer != nil {
		// The tree IS the parent's post-state. Whatever the live tree has
		// written of it is adopted (dropped from the undo bookkeeping); what
		// it has not written yet -- our own block still in flight, two-deep
		// speculation, track 3c -- stays as pending appends and the next
		// build chains on top. Either way: no peel, no reload.
		liveNext, liveFlushed := bc.qmdbRootComputer.NextSlot(), bc.qmdbRootComputer.FlushedThrough()
		adopted := rc.AdoptOwnAppends(liveNext, liveFlushed)
		chained := rc.ChainPendingBuild()
		log.Debug("miner speculative tree continues on its own build", "root", parentRoot.Hex()[:12],
			"adopted", adopted, "chained", chained, "pending", rc.PendingBuilds(), "slot", rc.NextSlot(), "liveSlot", liveNext)
		return rc, nil
	}
	if err := rc.PeelAll(); err != nil {
		log.Debug("miner speculative tree peel failed; full reload", "err", err)
		rc.VoidIndexTrust()
	}
	if undo := rc.TakeUndo(); undo != nil {
		// Previous build's candidate ops are still on the speculative tree;
		// peel them so the index matches the last loaded layout again. A
		// failed peel just voids the trust — ReloadForBuild rebuilds.
		if err := rc.ApplyUndo(undo); err != nil {
			log.Debug("miner speculative tree candidate peel failed; full reload", "err", err)
			rc.VoidIndexTrust()
		}
	}
	bc.applyMinerRewindsLocked(rc, tx)
	if err := rc.ReloadForBuild(tx); err != nil {
		log.Warn("miner QMDB speculative reload failed; build abandoned", "err", err)
		return nil, err
	}
	// The reload lands on the APPLIED head. A chained build whose parent is
	// an own unwritten block reaches here only when the tree lost that
	// block's pending build -- a branch-switch rewind peeled it (round
	// 35zze: the leader unwound its own 13750006 to rebuild the height,
	// re-proposed the first block, and the next build chained on it over a
	// tree reloaded at 13750005; the reads were right through the snapshot,
	// the root was computed from the wrong base, six followers rejected it).
	// Refuse rather than seal a root nobody can reproduce; the production
	// trigger aligns the applied head to the parent and builds again.
	if parentRoot != (types.Hash{}) {
		if got := rc.Root(); got != parentRoot {
			return nil, fmt.Errorf("miner tree reloaded at root %x, build parent root %x: %w",
				got[:6], parentRoot[:6], ErrMinerParentNotApplied)
		}
	}
	return rc, nil
}

// queueMinerRewind records a branch-switch undo for the miner's speculative
// tree. Called from the live unwind (under bc.lock); consumed by the next
// build under minerRCMu.
func (bc *BlockChain) queueMinerRewind(undo *qmdb.BlockUndo) {
	if undo == nil {
		return
	}
	bc.minerRCMu.Lock()
	defer bc.minerRCMu.Unlock()
	if bc.minerRC == nil {
		return // no speculative tree yet: its first load sees the store as it is
	}
	bc.minerPendingUndo = append(bc.minerPendingUndo, undo)
}

// applyMinerRewindsLocked peels queued branch-switch undos off the miner's
// speculative tree, newest-applied first as the live tree did. Caller holds
// minerRCMu and has already peeled the dangling candidate.
func (bc *BlockChain) applyMinerRewindsLocked(rc *commitment.QMDBRootComputer, tx kv.Tx) {
	pending := bc.minerPendingUndo
	bc.minerPendingUndo = nil
	for _, u := range pending {
		if err := rc.RewindForUndo(tx, u); err != nil {
			log.Warn("miner speculative tree: branch-switch rewind failed; next reload rebuilds from the entry log",
				"firstSlot", u.PrevNextSlot, "err", err)
			return // trust is void; the remaining records are moot
		}
	}
	if len(pending) > 0 {
		log.Info("miner speculative tree rewound for a branch switch", "records", len(pending))
	}
}

// PrewarmMinerRootComputer performs the startup pre-warm reload AND the
// cold-reader detach inside ONE minerRCMu critical section. The old
// pattern (NewMinerRootComputer, then SetCold(nil) outside the lock)
// could interleave with a real build acquiring the lock in between: the
// stale detach then nulled the cold reader the build was actively
// faulting through, panicking the miner group.
func (bc *BlockChain) PrewarmMinerRootComputer(tx kv.Tx) bool {
	if !bc.qmdbEnabled {
		return false
	}
	bc.minerRCMu.Lock()
	defer bc.minerRCMu.Unlock()
	if bc.minerRC != nil {
		// A real build already created (and is possibly actively using)
		// the shared computer OUTSIDE this lock — reloading or detaching
		// it here would peel the in-flight build's appends and null the
		// reader it is faulting through. The warm-up goal is met anyway.
		return false
	}
	rc := commitment.NewQMDBRootComputer()
	rc.EnableUndoRecording()
	bc.minerRC = rc
	rc.SetCold(tx)
	if undo := rc.TakeUndo(); undo != nil {
		if err := rc.ApplyUndo(undo); err != nil {
			log.Debug("miner speculative tree candidate peel failed; full reload", "err", err)
			rc.VoidIndexTrust()
		}
	}
	ok := true
	if err := rc.ReloadForBuild(tx); err != nil {
		log.Warn("miner QMDB speculative pre-warm reload failed", "err", err)
		ok = false
	}
	rc.SetCold(nil) // detach before the pre-warm tx dies — under the lock
	return ok
}

// AppliedHeadIs reports whether the QMDB applied marker names exactly the
// given block. The miner uses it to check that a parked speculative build
// is still valid: the marker moves when another view's proposal is applied
// locally, and a seal built on the stale parent is rejected later by
// checkQMDBLeaderSealParent. Returns true when there is no marker (fresh
// or non-speculative data — nothing to contradict).
func (bc *BlockChain) AppliedHeadIs(hash types.Hash) bool {
	if !bc.qmdbEnabled {
		return true
	}
	var (
		appliedHash types.Hash
		haveMarker  bool
	)
	_ = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		_, h, ok, err := rawdb.ReadQMDBApplied(tx)
		if err == nil && ok {
			appliedHash, haveMarker = types.Hash(h), true
		}
		return nil
	})
	if !haveMarker {
		return true
	}
	return appliedHash == hash
}

// JMTCommitment returns the JMT commitment layer, or nil if not enabled.
func (bc *BlockChain) JMTCommitment() *commitment.JMTCommitment {
	return bc.jmtCommitment
}

// IsJMTEnabled returns true if JMT state commitment is active.
func (bc *BlockChain) IsJMTEnabled() bool {
	return bc.jmtEnabled
}

// VerkleCommitment returns the Verkle commitment layer, or nil if not enabled.
func (bc *BlockChain) VerkleCommitment() *commitment.VerkleCommitment {
	return bc.verkleCommitment
}

// VerkleEnabled returns true if Verkle state commitment is active.
func (bc *BlockChain) VerkleEnabled() bool {
	return bc.verkleEnabled
}

// EnableJMTForBlockProcessing enables JMT root computation during block
// processing. Only safe for fresh chains (private/dev) where all blocks
// are produced with JMT from genesis. Mainnet requires a state migration first.
func (bc *BlockChain) EnableJMTForBlockProcessing() {
	bc.jmtForBlockProcessing = true
	log.Info("JMT enabled for block processing (fresh chain)")
}

// StoreWitness caches a block witness keyed by block hash.
func (bc *BlockChain) StoreWitness(hash types.Hash, w *witness.BlockWitness) {
	if w != nil {
		bc.witnessCache.Add(hash, w)
	}
}

// GetWitness retrieves a cached block witness by block hash.
func (bc *BlockChain) GetWitness(hash types.Hash) (*witness.BlockWitness, bool) {
	return bc.witnessCache.Get(hash)
}

// SetZKProving enables or disables ZK proving mode.
// When requireProof is true, blocks without valid ZK proofs are rejected.
// Note: requireProof implies zkProving — if requireProof is true, zkProving is
// forced to true regardless of the enabled parameter.
func (bc *BlockChain) SetZKProving(enabled bool, requireProof ...bool) {
	bc.zkProving = enabled
	if len(requireProof) > 0 {
		bc.zkRequireProof = requireProof[0]
	}
	// requireProof implies zkProving — we need the verifier to validate proofs.
	if bc.zkRequireProof {
		bc.zkProving = true
	}
	if bc.zkProving {
		bc.zkVerifier = zkverifier.NewVerifier()
		log.Info("ZK proving mode enabled", "requireProof", bc.zkRequireProof)
	}
}

// IsZKProvingEnabled returns true if ZK proving is active.
func (bc *BlockChain) IsZKProvingEnabled() bool {
	return bc.zkProving
}

// Freezer returns the attached freezer, or nil if not configured.
func (bc *BlockChain) Freezer() freezer.FreezerAPI {
	return bc.freezer
}

// AncientReader returns the ancient reader, or nil if no freezer is attached.
func (bc *BlockChain) AncientReader() *freezer.AncientReader {
	return bc.ancientReader
}

// =============================================================================
// Lifecycle
// =============================================================================

func (bc *BlockChain) Start() error {
	bc.healPlainStateAheadOfMarkerOnStartup()
	bc.verifyAppliedStateOnStartup()
	bc.alignCanonicalToAppliedOnStartup()
	bc.repairCanonicalLinkageOnStartup()
	bc.revertSpeculativeOnStartup()
	bc.logStartupStateFingerprint()
	// After every startup repair: the journal must match the final applied head.
	if err := bc.prepareQMDBHistory(); err != nil {
		return err
	}

	// Pre-warm the speculative build computer off the leader's critical path:
	// the FIRST build after a restart otherwise pays the full ~5s index
	// rebuild inside its 6s view window (caught by the build-phase breakdown -
	// every other build rides the ~0.4s trusted reload). This must run AFTER all
	// startup state repair/revert operations: an earlier snapshot can leave the
	// trusted miner index pointing at slots that a startup unwind removed.
	//
	// SYNCHRONOUS since round 35z2 (2026-09-08): run in the background it
	// held minerRCMu for the whole ~3.5 min load while HotStuff was already
	// running -- every leader's build of those minutes blocked on the lock,
	// eleven consecutive views timed out, and when the lock freed, the
	// stale candidates from all of them surfaced at one height: a sibling
	// storm, branch switches on every node, and the root divergence that
	// aborted rounds 35z and 35z2. Consensus starts after this returns, so
	// the first view finds a warm builder.
	if bc.qmdbEnabled {
		t0 := time.Now()
		err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
			if bc.PrewarmMinerRootComputer(tx) {
				log.Info("miner speculative computer pre-warmed", "elapsed", time.Since(t0))
			}
			return nil
		})
		if err != nil && bc.ctx.Err() == nil {
			log.Warn("miner speculative computer pre-warm failed", "err", err)
		}
	}
	// After every startup repair: alignCanonicalToAppliedOnStartup can pull
	// the committed head back, and the blocks above it are re-committed
	// later; a floor taken before the repair would silence their logs.
	bc.startCommitLogs()
	// One Add per goroutine started right here — an Add larger than the
	// number of goroutines makes Close()'s wg.Wait() block forever and every
	// shutdown die on the 30s watchdog (observed fleet-wide when the third
	// loop was removed but the Add(3) stayed behind).
	bc.wg.Add(2)
	go bc.runLoop()
	go bc.updateFutureBlocksLoop()
	return nil
}

// healPlainStateAheadOfMarkerOnStartup detects and repairs the half-healed
// shape the old marker-only discontinuity realign left behind (observed live:
// a validator whose marker and tree sat at height T while PlainState still
// held blocks above T — every block it built carried stale nonces and the
// whole network rejected them). The changeset head is the detector:
// writeBlockWithState persists PlainState, changesets and marker in one
// transaction, so a changeset block above the marker proves PlainState is
// ahead. Roll it back to the marker; catch-up re-imports forward from there.
func (bc *BlockChain) healPlainStateAheadOfMarkerOnStartup() {
	if !bc.qmdbEnabled || bc.qmdbRootComputer == nil {
		return
	}
	healed := false
	if err := bc.ChainDB.Update(bc.ctx, func(tx kv.RwTx) error {
		appliedNum, appliedHash, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil || !ok {
			return err
		}
		last, err := highestChangesetBlock(tx)
		if err != nil || last <= appliedNum {
			return err
		}
		log.Warn("PlainState is ahead of the applied marker (half-healed discontinuity); rolling it back",
			"plainState", last, "marker", appliedNum)
		if err := realignAppliedToTree(tx, appliedNum, appliedHash, bc.qmdbHistoryRequested); err != nil {
			return err
		}
		healed = true
		return nil
	}); err != nil {
		log.Error("PlainState/marker startup heal failed — the node may build on phantom state", "err", err)
	}
	if healed {
		bc.clearReadThroughCache()
	}
}

// verifyAppliedStateOnStartup cross-checks the QMDBApplied marker against the
// state the QMDB tree ACTUALLY holds (its root vs the applied block's
// header.Root). Observed live: a node's applied marker sat on a tx-bearing
// block whose transactions were never executed here — the marker said
// 13017704 while the world state was 13017703's, so the known-block replay
// decision skipped the block forever and every later replay failed with
// nonce-too-high. Root cause still under investigation (see the fingerprint
// log in writeBlockWithState); this check makes any such divergence
// self-healing: step the marker back to the parent when the tree root
// matches the parent's, so catch-up re-fetches and re-EXECUTES the block.
func (bc *BlockChain) verifyAppliedStateOnStartup() {
	if !bc.qmdbEnabled || bc.qmdbRootComputer == nil {
		return
	}
	if err := bc.ChainDB.Update(bc.ctx, func(tx kv.RwTx) error {
		appliedNum, appliedHash, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil || !ok || appliedNum == 0 {
			return err
		}
		hdr := rawdb.ReadHeader(tx, appliedHash, appliedNum)
		if hdr == nil {
			return nil
		}
		treeRoot := bc.qmdbRootComputer.Root()
		// The executed roots: a header's own Root before the deferred
		// execution fork, the stored result after it.
		hdrRoot, hok := bc.executedRootIn(tx, hdr)
		if hok && treeRoot == hdrRoot {
			return nil // marker and executed state agree
		}
		parent := rawdb.ReadHeader(tx, hdr.ParentHash, appliedNum-1)
		parentRoot, pok := types.Hash{}, false
		if parent != nil {
			parentRoot, pok = bc.executedRootIn(tx, parent)
		}
		if parent != nil && pok && treeRoot == parentRoot {
			log.Warn("applied marker was one block ahead of the executed state; rolling PlainState and marker back",
				"marker", appliedNum, "markerRoot", fmt.Sprintf("%x", hdr.Root[:8]),
				"treeRoot", fmt.Sprintf("%x", treeRoot[:8]))
			return realignAppliedToTree(tx, appliedNum-1, hdr.ParentHash, bc.qmdbHistoryRequested)
		}
		// Root cause found (qs-canon-probe -qmdbroot/-qmdbdiff): failed-block
		// executions used to leave their appends on the live tree (no undo row
		// ever persisted → unrevertable), and the mid-run recovery reload kept
		// a stale in-RAM index — both fixed (insertChain peel +
		// QMDBRootComputer.LoadFrom index rebuild). Stores that diverged
		// BEFORE those fixes carry the divergence baked into the persisted
		// layout, so this line keeps firing on them after every restart; it is
		// historical damage, not fresh. Chain validity is still enforced by
		// per-block execution (ValidateState). A re-replay/resync of the
		// store is the only way to clear it.
		log.Warn("applied marker does not match the reloaded QMDB tree root (pre-fix divergence baked into this store)",
			"marker", appliedNum, "markerRoot", fmt.Sprintf("%x", hdr.Root[:8]),
			"treeRoot", fmt.Sprintf("%x", treeRoot[:8]))
		return nil
	}); err != nil {
		log.Error("applied-state verification failed", "err", err)
	}
}

// alignCanonicalToAppliedOnStartup pulls the canonical head BACK to the QMDB
// applied head when a pre-guard bug (embedded-QC canonicalization of a stored
// but never-executed block) left canonical/HeadBlockHash ahead of the executed
// chain. Such a database is wedged: catch-up starts above the unexecuted span,
// every replayed block fails with nonce-too-high (the span's transactions are
// missing from the world state), and nothing re-executes the span because the
// canonical head claims it is already done. Truncating canonical back to the
// applied head makes the next catch-up re-fetch and EXECUTE the span. Runs
// before the linkage repair so the repair walks from the corrected head.
func (bc *BlockChain) alignCanonicalToAppliedOnStartup() {
	if !bc.qmdbEnabled {
		return
	}
	if err := bc.ChainDB.Update(bc.ctx, func(tx kv.RwTx) error {
		appliedNum, appliedHash, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil || !ok {
			return err
		}
		headHash := rawdb.ReadHeadBlockHash(tx)
		headNum := rawdb.ReadHeaderNumber(tx, headHash)
		if headNum == nil || *headNum <= appliedNum {
			return nil // canonical at or behind the executed chain — healthy
		}
		blk, berr := rawdb.ReadBlockByHash(tx, appliedHash)
		if berr != nil || blk == nil {
			return fmt.Errorf("applied head block %d/%x unreadable: %w", appliedNum, appliedHash[:8], berr)
		}
		log.Warn("canonical head ran ahead of the executed chain; pulling it back to the applied head",
			"canonicalHead", *headNum, "appliedHead", appliedNum)
		if terr := rawdb.TruncateCanonicalHash(tx, appliedNum+1, false); terr != nil {
			return terr
		}
		rawdb.WriteHeadBlockHash(tx, appliedHash)
		if werr := rawdb.WriteHeadHeaderHash(tx, appliedHash); werr != nil {
			return werr
		}
		// The HotStuffCommittedHead marker is NOT written here: no commit QC
		// stands behind the applied head, which may be a block executed but
		// never committed, or a sibling of the committed one. The marker
		// keeps its last QC-backed value (written only by CommitToCanonical
		// and a verified snapshot-join anchor). When it sits above the
		// applied head, its canonical rows are gone until the next commit
		// rewrites them: late commits of the span below it are skipped
		// (commit_conflict.go), the committed-head vote rule walks the
		// marker's stored ancestry, and Profile-1 range serving fails closed
		// until then.
		bc.currentBlock.Store(blk)
		n42HeadNumberGauge.Set(blk.Number64().Uint64())
		return nil
	}); err != nil {
		log.Error("align canonical to applied failed", "err", err)
	}
}

// canonicalRepairMaxScan caps the startup canonical-linkage walk. The walk's
// real terminator is the consensus-era boundary (the first header without the
// hotstuff N42H extra magic — replay-written canonical rows below it were never
// touched by any consensus-era writer); the cap is defense so a pathological
// table cannot turn startup into a 13M-header walk. NOTE: damage is NOT
// necessarily adjacent to the head — observed live: a non-linked span at
// head-2334 buried under 2.3k clean blocks (the network kept producing above
// it), which both a fixed depth (1024) and a quiet-streak heuristic missed.
const canonicalRepairMaxScan = 1_000_000

// hotstuffExtraMagic mirrors hotstuff.extraMagic ("N42H") — checked inline to
// avoid an internal -> consensus/hotstuff import (same pattern as internal/sync).
var hotstuffExtraMagic = []byte("N42H")

// repairCanonicalLinkageOnStartup heals holes in the canonical number→hash
// mapping: heights where canonical[n]'s parent is not canonical[n-1]. The old
// CommitToCanonical walk-back exited silently when an ancestor's BODY was
// missing locally, freezing such a hole permanently (its stop condition assumed
// prefix consistency). A holed chain is served by-number to catch-up peers as a
// non-linked sequence, wedging them (observed live at 13014242/243). The walk
// repairs every inconsistent link within canonicalRepairDepth of the head using
// header parent hashes — the header of a canonical block is always local.
func (bc *BlockChain) repairCanonicalLinkageOnStartup() {
	if err := bc.ChainDB.Update(bc.ctx, func(tx kv.RwTx) error {
		// Head via HeadBlockHash — the key CommitToCanonical writes. Older
		// leader-driven databases did not maintain HeadHeaderHash, so heal that
		// compatibility marker before walking the canonical lineage.
		headHash := rawdb.ReadHeadBlockHash(tx)
		headNum := rawdb.ReadHeaderNumber(tx, headHash)
		if headNum == nil || *headNum == 0 {
			return nil
		}
		if rawdb.ReadHeadHeaderHash(tx) != headHash {
			if werr := rawdb.WriteHeadHeaderHash(tx, headHash); werr != nil {
				return werr
			}
			log.Warn("canonical repair: advanced stale header-head marker to committed block head",
				"number", *headNum, "hash", fmt.Sprintf("%x", headHash[:8]))
		}
		// A snapshot-installed node holds headers only from HeadersFrom up; the
		// walk must not look at (or write) the row below that floor.
		// A malformed pivot marker must not abort the repair (and with it the
		// HeadHeaderHash heal above): walk without a floor, as before the
		// floor existed. On a snapshot datadir that may relink the row just
		// below the window (harmless, RPC guards below headersFrom); the walk
		// then stops at the first missing header.
		bounds, _, berr := rawdb.ReadSnapshotBounds(tx)
		if berr != nil {
			log.Warn("canonical repair: snapshot pivot marker unreadable, repairing without the header floor", "err", berr)
			bounds = rawdb.SnapshotBounds{}
		}
		num := *headNum
		curHash := headHash
		repaired, scanned := 0, 0
		for num > 0 && scanned < canonicalRepairMaxScan {
			// Note: a stale canonical row at HeadersFrom-1 written by an older
			// build is deliberately left as is. It is harmless (RPC guards
			// below headersFrom) and not worth a cleanup write here.
			if bounds.IsSnapshot() && num <= bounds.HeadersFrom {
				log.Info("canonical repair: reached snapshot header floor", "number", bounds.HeadersFrom)
				break
			}
			hdr := rawdb.ReadHeader(tx, curHash, num)
			if hdr == nil {
				log.Error("canonical repair: header missing for canonical block, stopping",
					"number", num, "hash", fmt.Sprintf("%x", curHash[:8]))
				return nil
			}
			// Crossed below the consensus era into the replay prefix: those
			// canonical rows were written once by the replay tool and never
			// touched since — nothing to repair, and the prefix is millions of
			// blocks deep.
			if len(hdr.Extra) < len(hotstuffExtraMagic) ||
				!bytes.Equal(hdr.Extra[:len(hotstuffExtraMagic)], hotstuffExtraMagic) {
				break
			}
			below, berr := rawdb.ReadCanonicalHash(tx, num-1)
			if berr != nil {
				return berr
			}
			if below != hdr.ParentHash {
				if werr := rawdb.WriteCanonicalHash(tx, hdr.ParentHash, num-1); werr != nil {
					return werr
				}
				log.Warn("canonical repair: relinked broken canonical mapping",
					"number", num-1, "was", fmt.Sprintf("%x", below[:8]),
					"now", fmt.Sprintf("%x", hdr.ParentHash[:8]))
				repaired++
			}
			curHash = hdr.ParentHash
			num--
			scanned++
		}
		if repaired > 0 {
			log.Warn("canonical repair: completed", "relinked", repaired, "scanned", scanned)
		}
		return nil
	}); err != nil {
		log.Error("canonical repair failed", "err", err)
	}
}

// revertSpeculativeOnStartup restores the HotStuff-2 restart invariant: a
// recovering validator trusts only COMMITTED blocks. Speculative imports move
// the applied world state ahead of the canonical (= commit-driven) head; after
// a crash those uncommitted blocks — possibly losing sibling candidates — must
// be reverted so the node rejoins the network from its last committed state
// and converges via consensus (proposals + JustifyQC), not by replaying stale
// local candidates against live traffic.
//
// Only the applied state is reverted: the blocks' headers and bodies stay
// stored. Consensus may still extend one of them (it can carry the highest
// QC, round S132), and the lag executor then executes it again from storage
// before its child (lag_replay.go).
func (bc *BlockChain) revertSpeculativeOnStartup() {
	var (
		appliedNum  uint64
		appliedHash types.Hash
		haveMarker  bool
	)
	_ = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		n, h, ok, err := rawdb.ReadQMDBApplied(tx)
		if err == nil && ok {
			appliedNum, appliedHash, haveMarker = n, types.Hash(h), true
		}
		return nil
	})
	if !haveMarker {
		return // fresh / non-speculative data — nothing tracked to revert
	}
	cur := bc.CurrentBlock()
	if cur == nil {
		return
	}
	canonNum := cur.Number64().Uint64()
	canonHash := cur.Hash()
	if appliedHash == canonHash {
		return // applied == committed: clean shutdown
	}
	log.Info("startup: reverting speculative (uncommitted) blocks to last committed head",
		"applied", appliedNum, "appliedHash", appliedHash.Hex()[:12],
		"committed", canonNum, "committedHash", canonHash.Hex()[:12])
	// CommitToCanonical only canonicalizes applied blocks, so the committed
	// head is on the applied lineage and the branch-switch unwind reaches it
	// directly. If the DB was left mid-switch in a state where it does not,
	// don't block startup — consensus catch-up aligns the branch later.
	if err := bc.AlignAppliedBranch(canonNum+1, canonHash); err != nil {
		log.Warn("startup speculative revert incomplete; consensus catch-up will align the branch", "err", err)
	}
}

func (bc *BlockChain) Close() error {
	// A write handed to the ordered writer lands before the store closes, and
	// no import hands off another one after it: imports stop, and an import
	// in progress (it holds bc.lock) finishes first -- bounded, so a stuck
	// import cannot hang the shutdown.
	bc.StopInsert()
	locked := false
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if locked = bc.lock.TryLock(); locked {
			break
		}
	}
	bc.waitLagWrite()
	if locked {
		bc.lock.Unlock()
	}
	// Outside bc.lock: the hook commits to canonical, which needs the MDBX
	// writer and the live chain context, not the import lock.
	if fn := bc.lagExec.drainedHook.Load(); fn != nil {
		(*fn)()
	}
	bc.lagPipeClose()
	bc.cancel()
	bc.wg.Wait()
	if bc.freezer != nil {
		if err := bc.freezer.Close(); err != nil {
			log.Warn("Failed to close freezer", "err", err)
		}
	}
	return nil
}

// StopInsert signals that block insertion should be aborted.
func (bc *BlockChain) StopInsert() {
	atomic.StoreInt32(&bc.procInterrupt, 1)
}

func (bc *BlockChain) insertStopped() bool {
	return atomic.LoadInt32(&bc.procInterrupt) == 1
}

// =============================================================================
// Background Loops
// =============================================================================

func (bc *BlockChain) runLoop() {
	defer func() {
		bc.cancel()
		bc.StopInsert()
		bc.wg.Done()
	}()

	for {
		select {
		case <-bc.ctx.Done():
			return
		case err, ok := <-bc.errorCh:
			if ok {
				log.Errorf("receive error from action, err:%v", err)
				return
			}
		}
	}
}

func (bc *BlockChain) updateFutureBlocksLoop() {
	futureTimer := time.NewTicker(2 * time.Second)
	defer futureTimer.Stop()
	defer bc.wg.Done()

	for {
		select {
		case <-futureTimer.C:
			bc.processFutureBlocks()
		case <-bc.ctx.Done():
			return
		}
	}
}

func (bc *BlockChain) processFutureBlocks() {
	if bc.futureBlocks.Len() == 0 {
		return
	}

	currentNumber, err := requireBlockNumber(bc.CurrentBlock(), "current block number unavailable")
	if err != nil {
		log.Warn("Skipping future block processing", "err", err)
		return
	}

	blocks := make([]block.IBlock, 0, bc.futureBlocks.Len())
	for _, key := range bc.futureBlocks.Keys() {
		if value, ok := bc.futureBlocks.Get(key); ok {
			if _, err := requireBlockNumber(value, "future block number unavailable"); err != nil {
				log.Warn("Dropping future block with unavailable number", "hash", key, "err", err)
				bc.futureBlocks.Remove(key)
				continue
			}
			blocks = append(blocks, value)
		}
	}
	sort.Slice(blocks, func(i, j int) bool {
		return blocks[i].Number64().Cmp(blocks[j].Number64()) < 0
	})

	if len(blocks) == 0 {
		return
	}
	firstNumber, err := requireBlockNumber(blocks[0], "future block number unavailable")
	if err != nil {
		log.Warn("Skipping future block processing", "err", err)
		return
	}
	// Gate on the APPLIED head, not the canonical one: under HotStuff the
	// canonical head trails the applied head by the two-chain commit lag, so
	// a queued proposal (applied+1) always read as canonical+3 and never left
	// the queue. Round 35zzc: after a leg restart every follower held its
	// commit vote for a block whose parent it had just imported through
	// fetch-on-miss, the queued child was never retried, the view timed out,
	// and the fleet crawled one block per timeout for twelve minutes.
	headNum := currentNumber.Uint64()
	if an, ok := bc.appliedHeadNumber(); ok && an > headNum {
		headNum = an
	}
	if firstNumber.Uint64() > headNum+1 {
		return
	}

	// Insert one block at a time: under HotStuff the queue can hold SEVERAL
	// same-height sibling candidates (competing views), and a batch insert
	// trips InsertChain's contiguity check ("non contiguous insert: item 0 is
	// #N, item 1 is #N") — rejecting the WHOLE batch forever, in a retry loop.
	// Per-block inserts let each candidate succeed or fail on its own; a block
	// that imports (or is already known) leaves the queue, a still-unready one
	// stays for the next pass.
	inserted := 0
	for _, b := range blocks {
		if bc.futureGate.holds(b.Number64().Uint64()) {
			continue // sync Range mode: the sync importer owns this height
		}
		// Retry with branch-switch authority only a block queued by a
		// consensus-driven import; a pushed, gossiped or range-fetched block
		// retries as it arrived, without it (future_authority.go).
		var err error
		if bc.futureRetryAuthorized(b.Hash()) {
			_, err = bc.InsertChainAuthorized([]block.IBlock{b})
		} else {
			_, err = bc.InsertChain([]block.IBlock{b})
		}
		if err != nil {
			log.Debug("insert future block failed", "number", b.Number64().Uint64(),
				"hash", b.Hash().Hex()[:12], "err", err)
			continue
		}
		bc.futureBlocks.Remove(b.Hash())
		bc.futureAuth.drop(b.Hash())
		inserted++
		if hook := bc.futureHook.Load(); hook != nil {
			(*hook)(b)
		}
	}
	if inserted > 0 {
		log.Infof("insert %d future block(s) success from %d queued", inserted, len(blocks))
	}
}

// runNewBlockMessage, persistBlock and NewBlockHandler were the legacy
// proto (msg_proto.NewBlockMessageData) direct-push receive path. They have been
// removed: block delivery now travels as ETH-standard RLP end to end — SealedBlock
// RLP-encodes once and reaches peers via directPushBlock (RPCBlockPushTopicV1,
// decoded by ReadChunkedBlock) and the RLP gossip fallback (BroadcastBlock).

// knownBlockNeedsAuthorizedReplay reports whether an already-stored block's
// STATE is not on the applied lineage — i.e. the QMDB applied head sits below
// it or has followed a sibling branch — so an authorized import must re-process
// it (unwind the sibling branch + re-execute) instead of skipping it as known.
// Canonical membership is NOT the test: the canonical row can point at this
// block while the applied state is still on a losing branch (they are maintained
// by different writers and can diverge by more than one block after repeated
// view changes or restarts).
func (bc *BlockChain) knownBlockNeedsAuthorizedReplay(blk block.IBlock) bool {
	if !bc.qmdbEnabled {
		return false
	}
	need := false
	_ = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		appliedNum, appliedHash, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil || !ok {
			return nil // fresh replay data: stored == applied
		}
		n := blk.Number64().Uint64()
		if n > appliedNum {
			need = true // above the applied head: state never applied
			return nil
		}
		// Walk the actual applied lineage rather than consulting the canonical
		// table. CommitToCanonical can already have rewritten canonical rows to
		// the winning branch while QMDB still sits on a multi-block losing
		// branch. Checking only n == appliedNum skipped the winning ancestor in
		// that state, leaving its child future-queued with unknown-ancestor on
		// every catch-up attempt.
		curNum, curHash := appliedNum, appliedHash
		for curNum > n {
			hdr := rawdb.ReadHeader(tx, curHash, curNum)
			if hdr == nil {
				// Do not silently skip a block when the applied marker's lineage is
				// incomplete. Authorized replay will return the actionable lineage
				// error without treating the incoming block as invalid.
				need = true
				return nil
			}
			curHash = hdr.ParentHash
			curNum--
		}
		need = curHash != blk.Hash()
		return nil
	})
	return need
}

// canonicalByCommitOnly reports whether this chain's canonical mapping, head
// pointers and in-memory head are advanced exclusively by the consensus commit
// (CommitToCanonical) rather than by import-time fork choice — true for
// leader-driven engines (HotStuff). Import paths must not touch
// HeaderCanonical/HeadBlockHash/currentBlock when this is set.
func (bc *BlockChain) canonicalByCommitOnly() bool {
	return LogsEventAtCommit(bc.engine)
}

// CanonicalByCommitOnly is canonicalByCommitOnly for the RPC layer: true when
// the canonical head is the consensus-committed head (HotStuff).
func (bc *BlockChain) CanonicalByCommitOnly() bool { return bc.canonicalByCommitOnly() }

// CommitToCanonical forces the HotStuff-committed block to be the canonical
// head. The miner can produce several candidate blocks at a height and the local
// node may have inserted a different one as canonical (via resultLoop) than the
// one consensus actually committed; this reconciles the two so every node's
// canonical chain follows the single committed chain. The committed block must
// already be in the DB (inserted by the leader's seal or received via direct
// push); if it isn't, this returns an error and the caller skips (it imports and
// retries once the block arrives). It walks back from the committed block,
// rewriting the canonical number→hash mapping until it reaches an ancestor that
// is already canonical, then updates the head pointers.
func (bc *BlockChain) CommitToCanonical(hash types.Hash) error {
	return bc.CommitToCanonicalWith(hash, nil)
}

// CommitToCanonicalWith is CommitToCanonical with an optional hook run INSIDE
// the canonicalization transaction, after the canonical rows and head pointers
// are written.
//
// It exists because the consensus layer used to persist its state in a write
// transaction of its own, immediately after this one. Two transactions per
// committed block, and a profile at the 480M tier showed mdbx_txn_begin for
// WRITE transactions costing 20.4% of all node CPU -- more than the page
// writes themselves -- because MDBX has a single writer and charges txn_begin
// in proportion to freelist pressure. The consensus write carried 415 bytes
// and dirtied 16 KB; the head-pointer write carried 176 bytes and dirtied
// 36 KB. Folding one into the other removes a whole transaction per block.
//
// It also closes a crash window: canonical head and consensus state now move
// together. A crash between the two transactions left a node whose persisted
// view/lock did not match its applied chain -- exactly the restart failure the
// persistence code documents.
//
// The hook MUST NOT call back into anything that takes a lock the caller could
// already hold: it runs while this goroutine owns the MDBX writer, so blocking
// on a mutex whose holder is waiting for the writer deadlocks the node. Resolve
// every value the hook needs BEFORE calling. A hook error is logged and
// swallowed, never propagated: canonicalization must not fail because a
// bookkeeping write did, which is exactly what the separate transaction
// guaranteed before.
func (bc *BlockChain) CommitToCanonicalWith(hash types.Hash, inTx func(kv.RwTx) error) error {
	if canonFoldOn && bc.qmdbEnabled && !bc.E1Light() {
		// N42_CANON_FOLD (canon_fold.go): into the ordered write in flight,
		// or refused without the writer when not applied yet.
		if handled, err := bc.commitToCanonicalFold(hash, inTx); handled {
			return err
		}
	}
	var committedNumber uint64
	var notify bool
	var committedBlk *block.Block
	// The committed-head marker before this commit's write, for the
	// first-write INFO line logged after the transaction commits.
	var markerPrev types.Hash
	var seq uint64
	// Phase timings: this runs inline on HotStuff's serial output loop, and its
	// two transaction-count-proportional steps (reading the block's bodies and
	// writing one TxLookup row per transaction) are what set the block cycle at
	// a high gas ceiling -- measured at 2.7 s mean of a 3.53 s cycle.
	var dRead, dWalk, dLookup, dLock, dBody, dPreRead time.Duration
	var indexed []*block.Block
	tCommit := time.Now()
	// The committed block is two views old and almost always the instance
	// this node imported, still in the block cache with every transaction
	// hash memoised. Reading it from MDBX instead decoded 163,000
	// transactions (80 ms cold) and then hashed each of them again for the
	// transaction index (~200 ms, serial) -- inside the HotStuff loop, before
	// the next view could start (round 35zg's commit-to-canonical phases).
	var cached *block.Block
	if bc.blockCache != nil {
		if b, ok := bc.blockCache.Get(hash); ok && b != nil {
			cached = b
		}
	}
	if cached == nil && commitDupFast {
		// The block is not cached: settle a duplicate commit, or read the
		// block, on a read transaction instead of under the MDBX writer.
		dup, dupNumber, blk, perr := bc.commitPreRead(hash)
		if perr != nil {
			return perr
		}
		if dup {
			log.Info("commit-to-canonical phases",
				"number", dupNumber, "dup", true, "total", time.Since(tCommit))
			return nil
		}
		cached = blk
		if fn := commitAfterPreReadForTest; fn != nil {
			fn()
		}
		dPreRead = time.Since(tCommit)
		tCommit = time.Now()
	}
	err := bc.ChainDB.Update(kv.WithRwTag(bc.ctx, "canon"), func(tx kv.RwTx) error {
		tEnter := time.Now()
		dLock = tEnter.Sub(tCommit)
		defer func() { dBody = time.Since(tEnter) }()
		tRead := time.Now()
		blk := cached
		if blk == nil && commitDupFast && bc.blockCache != nil {
			// The pre-read ran before the block was stored: this commit then
			// queued for the writer behind the block's own write, which has
			// cached the imported instance by now (E1N26 run 48 B1: 233 such
			// commits decoded 326,000 transactions here, 55-516 ms each).
			if b, ok := bc.blockCache.Get(hash); ok && b != nil {
				blk = b
			}
		}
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
		dRead = time.Since(tRead)
		if blk == nil {
			return fmt.Errorf("committed block %s not in db", hash.Hex())
		}
		committedNumber = blk.Number64().Uint64()
		// Fail closed on a commit that does not extend the committed chain
		// (commit_conflict.go): refuse before any row is touched, and before
		// the applied-lineage guard turns it into an endless retry.
		if skip, cerr := commitConflictsWithFloor(tx, hash, blk.ParentHash(), committedNumber); cerr != nil {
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
		// An E=1 light node applies nothing; the executor's result stands
		// for the execution (e1.go).
		if bc.qmdbEnabled && !bc.E1Light() {
			if err := requireAppliedCommitLineage(bc.ctx, tx, hash, committedNumber); err != nil {
				return err
			}
		}
		// Monotonicity guard: a commit for a height at or below the current
		// committed head whose block is ALREADY canonical is a late or duplicate
		// commit (the embedded-QC catch-up path racing the live Decide). The
		// higher commit's walk already canonicalized this lineage; re-running
		// would truncate the newer rows above it.
		hn := rawdb.ReadHeaderNumber(tx, rawdb.ReadHeadBlockHash(tx))
		if hn != nil && *hn >= blk.Number64().Uint64() {
			if existing, rerr := rawdb.ReadCanonicalHash(tx, blk.Number64().Uint64()); rerr == nil && existing == hash {
				// HotStuff imports every candidate as a side block, so the normal
				// writeHeadBlock path never creates TxLookup entries. Without the
				// tail indexer, repair them even for an idempotent/duplicate commit
				// (this also self-heals databases produced before commit-time
				// indexing was added). With the indexer on, the tail/segment tiers
				// own the lookups and the normal path writes none: rewriting one row
				// per transaction here held the MDBX writer for 5-27 s on a
				// 163,000-tx block while a lagging node re-committed it. The write
				// is timed as txlookup, not folded into the body phase.
				if bc.txIndexer == nil {
					tLookup := time.Now()
					rawdb.WriteTxLookupEntries(tx, blk)
					dLookup = time.Since(tLookup)
				}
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
		// Ancestors this walk made canonical: their own commit never ran
		// (a crash between their import and their commit, or one commit for
		// a whole catch-up batch), so their TxLookup rows are written below
		// with the committed block's. Collected newest first.
		var walked []numHash
		// Blocks the walk displaced from a height: their TxLookup rows still
		// name that height and are removed below, before the new rows land.
		var replaced []numHash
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
				if curHash != hash && curNum > 0 {
					walked = append(walked, numHash{curNum, curHash})
				}
				if existing != (types.Hash{}) && curNum > 0 {
					replaced = append(replaced, numHash{curNum, existing})
				}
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
		dWalk = time.Since(tWalk)
		// Canonical rows ABOVE the committed height are dead-branch leftovers
		// (written by the retired import-time reorg path, or by an interrupted
		// higher rewrite). The canonical table must be exactly the committed-
		// chain prefix, or the by-number range server hands catching-up peers a
		// non-linked tail. TruncateCanonicalHash deletes every row >= from, so
		// one call self-heals a previously poisoned table.
		//
		// Follow-up, deliberately open: the truncated blocks' TxLookup rows
		// stay. They give no wrong answer (a row names only a height and the
		// reader checks that canonical block's transactions), but they are
		// not cleaned up, unlike the rows of blocks the walk above displaces.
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
		if !committedHeadFirstWriteLogged.Load() {
			markerPrev = rawdb.ReadHotStuffCommittedHead(tx)
		}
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
		// A displaced block's rows point at a height whose canonical block no
		// longer holds those transactions. Table rows exist on either path
		// (legacy import-time writers, or a node that ran without the tail
		// tier), so they are removed on both.
		if err := deleteDisplacedTxLookup(tx, replaced); err != nil {
			return err
		}
		// Every block this commit made canonical is indexed, oldest first:
		// the tail tier requires consecutive heights, and a gap reset it.
		ancestors := make([]*block.Block, 0, len(walked))
		for i := len(walked) - 1; i >= 0; i-- {
			anc := bc.cachedOrReadBlock(tx, walked[i])
			if anc == nil {
				// Not an error: failing the commit over an index row would
				// stall consensus. The startup TxLookup repair (table) or the
				// tail rebuild (tail tier) fills it once the body is local.
				log.Warn("commit-to-canonical: walked ancestor has no local body, its transactions stay unindexed until repaired",
					"number", walked[i].num, "hash", walked[i].hash)
				continue
			}
			ancestors = append(ancestors, anc)
		}
		if bc.txIndexer == nil {
			for _, anc := range ancestors {
				rawdb.WriteTxLookupEntries(tx, anc)
			}
			rawdb.WriteTxLookupEntries(tx, blk)
		} else {
			indexed = append(ancestors, blk)
		}
		dLookup = time.Since(tLookup)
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
		committedNumber = blk.Number64().Uint64()
		committedBlk = blk
		notify = true
		seq = bc.commitSeq.Add(1)
		if inTx != nil {
			if herr := inTx(tx); herr != nil {
				log.Warn("commit-to-canonical: in-transaction hook failed",
					"number", committedNumber, "err", herr)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if committedBlk != nil && committedHeadFirstWriteLogged.CompareAndSwap(false, true) {
		log.Info("committed-head marker: first write in this process", "number", committedNumber,
			"hash", committedBlk.Hash(), "previous", markerPrev)
	}
	if committedBlk != nil {
		// CommitToCanonical runs on several goroutines (HotStuff's decide
		// paths). Publish in commit order: a commit that lost the race to
		// a newer one must not move the in-memory head back.
		bc.commitPublishMu.Lock()
		if seq > bc.commitPublished {
			bc.commitPublished = seq
			bc.currentBlock.Store(committedBlk)
			n42HeadNumberGauge.Set(committedBlk.Number64().Uint64())
			bc.framesCommitted(committedBlk)
		}
		bc.commitPublishMu.Unlock()
		// The announcer reads the durable committed head itself, so wakes
		// from concurrent commits cannot reorder its events.
		bc.queueCommitLogs()
	}
	// lock: waiting for MDBX's single writer. body: the closure. The remainder
	// (total-lock-body) is mdbx_txn_commit -- writing and fsyncing the pages the
	// closure dirtied, which for one TxLookup row per transaction is thousands
	// of random-key B-tree inserts.
	total := time.Since(tCommit)
	for _, ib := range indexed {
		txs := ib.Transactions()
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
		bc.txIndexer.Add(ib.Number64().Uint64(), hashes)
	}
	log.Info("commit-to-canonical phases",
		"number", committedNumber, "lock", dLock, "read", dRead, "walk", dWalk,
		"txlookup", dLookup, "body", dBody, "commit", total-dLock-dBody, "total", total, "preRead", dPreRead)
	// HotStuff imports candidates as side blocks and advances the canonical
	// head only here. Notify after the database transaction commits: the
	// import-time canonical callback is intentionally bypassed on this path.
	if notify {
		bc.notifyBlockCommitted(committedNumber)
		// Every validator must retire executed pool transactions and refresh
		// head subscribers. A local seal is only a speculative candidate on
		// HotStuff; followers never emit that miner event at all.
		//
		// TrySend, not Send: this runs on the HotStuff output loop, which must
		// not wait on any subscriber. ChainHighestBlock subscribers are
		// buffered and need the newest head, not every head: a full one has
		// its oldest queued head replaced by this one. (The filter system's
		// newHeads streams may thus skip a head if its loop is 10 behind.)
		//
		// In commit order, like currentBlock above: sent only while this
		// commit is still the newest published one, under commitPublishMu,
		// so a commit that lost the race to a newer one never sends its
		// older head after the newer head (TrySend does not block). The
		// send stays here, after the transaction index update, so a head
		// subscriber can look up the head's transactions by hash.
		bc.commitPublishMu.Lock()
		if seq == bc.commitPublished {
			event.GlobalEvent.TrySend(common.ChainHighestBlock{Block: *committedBlk, Inserted: true})
		}
		bc.commitPublishMu.Unlock()
	}
	return nil
}

// numHash names a block by height and hash.
type numHash struct {
	num  uint64
	hash types.Hash
}

// cachedOrReadBlock returns the block from the in-process cache when it is
// there (the steady case: this process imported it), else from the database.
func (bc *BlockChain) cachedOrReadBlock(tx kv.Getter, nh numHash) *block.Block {
	if bc.blockCache != nil {
		if b, ok := bc.blockCache.Get(nh.hash); ok && b != nil {
			return b
		}
	}
	return rawdb.ReadBlock(tx, nh.hash, nh.num)
}

// deleteDisplacedTxLookup removes the TxLookup rows of blocks a canonical walk
// displaced. A row is keyed by transaction hash and holds only a height, so a
// displaced block's row would send a lookup to the new canonical block at that
// height, which does not hold the transaction. Only rows still naming the
// displaced height are removed: a transaction the new chain also carries gets
// its row back when the new blocks are indexed right after this.
func deleteDisplacedTxLookup(tx kv.RwTx, displaced []numHash) error {
	for _, d := range displaced {
		old := rawdb.ReadBlock(tx, d.hash, d.num)
		if old == nil {
			continue
		}
		for _, txn := range old.Transactions() {
			key := txn.Hash()
			v, err := tx.GetOne(modules.TxLookup, key.Bytes())
			if err != nil {
				return err
			}
			if len(v) == 0 || new(uint256.Int).SetBytes(v).Uint64() != d.num {
				continue
			}
			if err := rawdb.DeleteTxLookupEntry(tx, key); err != nil {
				return err
			}
		}
	}
	return nil
}

// LowestSiblingAtHeight returns the locally-known block at `number` with the
// lowest hash among those whose parent is `parentHash`, and whether one exists.
// The leader uses it (fix A) to converge on a single same-height candidate: when
// a height misses its first commit, later views' leaders each build a divergent
// block, scattering import-gated votes so no candidate reaches quorum. Having
// every leader re-propose the same deterministic (lowest-hash) candidate stacks
// the votes on one block. Header enumeration is a cheap number-prefix cursor
// scan (siblings share the number prefix in the Headers table).
func (bc *BlockChain) LowestSiblingAtHeight(number uint64, parentHash types.Hash) (block.IBlock, bool) {
	var result block.IBlock
	if err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		headers, err := rawdb.ReadHeadersByNumber(tx, number)
		if err != nil {
			return err
		}
		var lowest types.Hash
		found := false
		for _, h := range headers {
			if h.ParentHash != parentHash {
				continue
			}
			hh := h.Hash()
			// A sibling this node failed to validate is never the one to
			// converge on: round 26 locked a fleet on exactly such a block.
			if rawdb.IsBadHeaderMarked(tx, hh) {
				continue
			}
			// A block this node built and wrote itself is not a candidate
			// until the fleet vouched for it (the mark clears on commit):
			// the builder never verifies its own block, and rounds 35zq /
			// 35zw re-proposed a rejected own build after a restart.
			if rawdb.IsOwnUnverifiedMarked(tx, hh) {
				continue
			}
			bc.badSiblingsMu.RLock()
			_, bad := bc.badSiblings[hh]
			bc.badSiblingsMu.RUnlock()
			if bad {
				continue
			}
			if !found || bytes.Compare(hh.Bytes(), lowest.Bytes()) < 0 {
				lowest, found = hh, true
			}
		}
		if !found {
			return nil
		}
		blk, err := rawdb.ReadBlockByHash(tx, lowest)
		if err != nil {
			return err
		}
		if blk != nil {
			result = blk
		}
		return nil
	}); err != nil {
		return nil, false
	}
	if result == nil {
		return nil, false
	}
	return result, true
}

// SetCommitteePool injects the BLS committee-evidence builder. With it set, each
// persisted block also writes its consensus evidence (continuing the resealed
// chain's multi-sig). Pass nil to disable.
func (bc *BlockChain) SetCommitteePool(pool CommitteeEvidenceBuilder) {
	bc.committeePool = pool
}

// CommitteePool returns the configured committee-evidence builder, or nil.
func (bc *BlockChain) CommitteePool() CommitteeEvidenceBuilder {
	return bc.committeePool
}

// ReadConsensusEvidence reads the stored consensus evidence for a block number,
// satisfying the hotstuff.CEReader interface (parent-CE lookup for the
// ParentBeaconRoot link).
func (bc *BlockChain) ReadConsensusEvidence(blockNum uint64) (*rawdb.ConsensusEvidence, error) {
	tx, err := bc.ChainDB.BeginRo(bc.ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return rawdb.ReadConsensusEvidence(tx, blockNum)
}

// =============================================================================
// Peer and P2P
// =============================================================================

func (bc *BlockChain) AddPeer(hash string, remoteBlock uint64, peerID peer.ID) error {
	if bc.genesisBlock.Hash().String() != hash {
		return errors.New("failed to addPeer, err: genesis block different")
	}
	bc.lock.Lock()
	defer bc.lock.Unlock()
	if _, ok := bc.peers[peerID]; ok {
		return errors.New("failed to addPeer, err: the peer already exists")
	}

	log.Debugf("local height:%d --> remote height: %d", bc.CurrentBlock().Number64(), remoteBlock)
	bc.peers[peerID] = true
	return nil
}

func (bc *BlockChain) SealedBlock(b block.IBlock) error {
	// Reliable direct push to each connected peer. Single-publisher gossip is
	// unreliable for HotStuff block delivery — when only the current leader
	// publishes the block topic, the gossipsub mesh doesn't form and followers
	// never receive the block (so they can't import/vote on the hash-only
	// Proposal). Mirrors the Rust node's send_block_direct_reliable.
	// Encode the block to ETH-standard RLP once and reuse the bytes for both the
	// direct push and the gossip fallback (the hash is keccak(rlp(header)), so the
	// same bytes are semantically identical on every path). Avoids re-encoding the
	// block twice per seal on the producer's hot path.
	data, err := rlp.EncodeToBytes(b)
	if err != nil {
		return err
	}
	// Defence in depth: the miner budgets the packed size against the same bound
	// (see miner/block_size.go), so this must never trigger. If it does, fail
	// loudly here instead of letting both delivery paths reject the block and
	// livelock import-gated voting with only a low-level encoder error to go on.
	if limit := encoder.MaxWireMessageSize(); uint64(len(data)) > limit {
		log.Error("sealed block exceeds p2p wire limit and cannot propagate",
			"number", b.Number64().Uint64(), "hash", b.Hash().Hex(),
			"txs", len(b.Transactions()), "size", len(data), "limit", limit)
		return fmt.Errorf("sealed block %d is %d bytes, above the %d byte p2p wire limit", b.Number64().Uint64(), len(data), limit)
	}
	// A frame-referenced block (P1b) encodes as its header plus the ordered
	// frame-hash list (block.blockRLP.FrameHashes, no transaction data):
	// tens of bytes per frame instead of the transactions, which every
	// validator already holds as frames or pulls over FRQ1. The HotStuff
	// proposal itself carries only the block hash and TxHash, so this small
	// push is how the hash list reaches the followers; the full body is never
	// sent. Ordinary blocks push their full body as before.
	if body, ok := b.Body().(*block.Body); ok && body.IsFrameBody() {
		log.Debug("sealed frame block push", "number", b.Number64().Uint64(), "frames", len(body.FrameHashes),
			"txs", len(body.Txs), "bytes", len(data))
	}
	peerCount := bc.directPushBlock(b, data)
	// Gossip as a best-effort fallback, off the seal path: the direct pushes
	// are already in flight, and compressing and publishing an ~18 MB block
	// here held the Proposal back (part of the leader's ~180 ms push phase).
	//
	// S15b (docs/QS_BLOCK_TIME_BUDGET.md 6cg): this same ~18-26 MB gossip
	// publish (and, on every OTHER node, the receive side's validation/
	// forwarding of it) rides the identical per-peer GossipSub streams the
	// consensus messages (Proposal/Vote/PrepareQC/CommitVote/Decide) use,
	// and 6cg's block profile shows the gossiped copy and the direct push of
	// the SAME block contending for bc.lock on InsertChain. Hypothesis G is
	// that this head-of-line-blocks the vote round-trip. N42_BLOCK_GOSSIP_FALLBACK=0
	// skips this publish once the direct push was actually dispatched to at
	// least one connected peer (peerCount>0) -- when there were zero peers,
	// gossip is the only path left and always runs, switch or no switch.
	// Default (unset or "1"): unchanged behaviour, always gossip.
	if bc.p2p != nil {
		number := b.Number64().Uint64()
		if shouldGossipBlock(blockGossipFallbackEnabled(), peerCount) {
			go func() {
				if err := bc.p2p.BroadcastBlock(bc.ctx, data); err != nil {
					log.Warn("sealed block gossip fallback failed", "number", number, "err", err)
				}
			}()
		} else {
			blockGossipFallbackSkipped.Add(1)
			log.Debug("block gossip fallback skipped: direct push dispatched", "number", number, "peers", peerCount)
		}
	}
	return nil
}

// blockGossipFallbackOnce/On/Skipped back blockGossipFallbackEnabled, S15b's
// experiment switch (see the comment in SealedBlock above). Read once at
// start-up like this codebase's other N42_* switches (e.g.
// internal/miner/push_order.go's PushBeforeWrite); Skipped is a lightweight
// counter, not logged per block, for whoever wants to confirm the switch
// actually fired without grepping Debug-level logs.
var (
	blockGossipFallbackOnce    sync.Once
	blockGossipFallbackOn      bool
	blockGossipFallbackSkipped atomic.Int64
)

// parseBlockGossipFallback is N42_BLOCK_GOSSIP_FALLBACK's parser: anything
// but the literal "0" (including unset, "") keeps today's behaviour.
func parseBlockGossipFallback(v string) bool {
	return v != "0"
}

// shouldGossipBlock is the pure decision blockGossipFallbackEnabled's switch
// feeds SealedBlock: gossip when the fallback is on, OR when the direct push
// reached no peers at all -- in that case gossip is the only delivery path
// left, switch or no switch.
func shouldGossipBlock(fallbackEnabled bool, peerCount int) bool {
	return fallbackEnabled || peerCount == 0
}

// blockGossipFallbackEnabled reports whether SealedBlock's gossip fallback
// runs unconditionally (true, the default/unset/"1" case) or only when the
// direct push reached zero peers ("0"). N42_BLOCK_GOSSIP_FALLBACK=0 is an
// experiment, not a production default: it trades the fallback's redundancy
// for removing its ~18-26 MB publish from the same GossipSub streams the
// vote round-trip uses (6cg).
func blockGossipFallbackEnabled() bool {
	blockGossipFallbackOnce.Do(func() {
		blockGossipFallbackOn = parseBlockGossipFallback(os.Getenv("N42_BLOCK_GOSSIP_FALLBACK"))
		if !blockGossipFallbackOn {
			log.Info("block gossip fallback disabled (N42_BLOCK_GOSSIP_FALLBACK=0)")
		}
	})
	return blockGossipFallbackOn
}

// directPushBlock opens a stream to each connected peer and writes the block as
// a single chunked response (status code + fork digest + encoded block) — the
// same wire format ReadChunkedBlock decodes in the sync block-push handler. The
// RLP-encoded block bytes are passed in (encoded once by SealedBlock).
//
// Returns the number of connected peers a push was DISPATCHED to (goroutines
// launched), not confirmed delivered -- each send is fire-and-forget on its
// own goroutine (that is the whole point: SealedBlock must not block on
// network I/O), so per-peer success is only known later, asynchronously, and
// cheap dispatch-time visibility is what S15b's gossip-fallback switch needs
// (see blockGossipFallbackEnabled). 0 when p2p is unavailable, the fork
// digest cannot be computed, or there are no connected peers.
func (bc *BlockChain) directPushBlock(b block.IBlock, data []byte) int {
	if bc.p2p == nil {
		return 0
	}
	digest, err := utils.CreateForkDigest(b.Number64(), bc.genesisBlock.Hash())
	if err != nil {
		return 0
	}
	protoID := protocol.ID(p2p.RPCBlockPushTopicV1 + bc.p2p.Encoding().ProtocolSuffix())
	peers := bc.p2p.Peers().Connected()
	log.Info("direct-push block", "number", b.Number64().Uint64(), "peers", len(peers))
	for _, pid := range peers {
		go func(pid peer.ID) {
			ctx, cancel := context.WithTimeout(bc.ctx, 5*time.Second)
			defer cancel()
			stream, err := bc.p2p.Host().NewStream(ctx, pid, protoID)
			if err != nil {
				log.Info("direct-push stream failed", "peer", pid.String()[:12], "err", err)
				return
			}
			defer func() { _ = stream.Close() }()
			if _, err := stream.Write([]byte{0x00}); err != nil { // success status code
				return
			}
			if _, err := stream.Write(digest[:]); err != nil {
				return
			}
			if _, err := encoder.EncodeWithMaxLengthLimit(stream, &rawBlockBytes{data: data}, encoder.MaxBlockChunkSize); err != nil {
				// Surfacing this matters: a silent failure here (e.g. an
				// oversized block) leaves the follower with an opaque
				// "failed to read varint: EOF" and no local explanation.
				log.Error("direct-push encode failed", "peer", pid.String()[:12],
					"number", b.Number64().Uint64(), "size", len(data), "err", err)
				return
			}
		}(pid)
	}
	return len(peers)
}

// rawBlockBytes carries pre-encoded RLP block bytes through the SSZ length/snappy
// framing of EncodeWithMaxLength without imposing an SSZ schema. Mirrors the sync
// package's rawSSZBytes; defined here to avoid an import cycle with internal/sync.
type rawBlockBytes struct{ data []byte }

func (r *rawBlockBytes) MarshalSSZ() ([]byte, error)             { return r.data, nil }
func (r *rawBlockBytes) MarshalSSZTo(buf []byte) ([]byte, error) { return append(buf, r.data...), nil }
func (r *rawBlockBytes) SizeSSZ() int                            { return len(r.data) }
func (r *rawBlockBytes) UnmarshalSSZ(buf []byte) error {
	r.data = append([]byte(nil), buf...)
	return nil
}

func (bc *BlockChain) SetEngine(engine interface{}) {
	if e, ok := engine.(consensus.Engine); ok {
		bc.engine = e
	}
}

// =============================================================================
// Chain Queries (simple)
// =============================================================================

func (bc *BlockChain) LatestBlockCh() (block.IBlock, error) {
	select {
	case <-bc.ctx.Done():
		return nil, errors.New("the main chain is closed")
	case blk, ok := <-bc.latestBlockCh:
		if !ok {
			return nil, errors.New("the main chain is closed")
		}
		return blk, nil
	}
}

// InsertHeader is not implemented (light client mode unsupported).
func (bc *BlockChain) InsertHeader(headers []block.IHeader) (int, error) {
	return 0, errors.New("InsertHeader not implemented: light client mode is not yet supported")
}

// InsertBlock is deprecated; use InsertChain.
func (bc *BlockChain) InsertBlock(blocks []block.IBlock, isSync bool) (int, error) {
	return 0, fmt.Errorf("deprecated: use InsertChain instead, got %d blocks", len(blocks))
}

func (bc *BlockChain) skipBlock(err error) bool {
	return errors.Is(err, ErrKnownBlock)
}

// ReorgNeeded determines if a reorg should occur based on block numbers and difficulty.
func (bc *BlockChain) ReorgNeeded(current block.IBlock, header block.IBlock) bool {
	switch current.Number64().Cmp(header.Number64()) {
	case 1:
		return false
	case 0:
		return current.Difficulty().Cmp(header.Difficulty()) < 0
	}
	return true
}

// SetHead resets the canonical head to a specific block number.
func (bc *BlockChain) SetHead(head uint64) error {
	newHeadBlock, err := bc.GetBlockByNumber(uint256.NewInt(head))
	if err != nil {
		return err
	}
	if newHeadBlock == nil {
		return fmt.Errorf("block #%d not found", head)
	}
	return bc.ChainDB.Update(bc.ctx, func(tx kv.RwTx) error {
		return rawdb.WriteHeadHeaderHash(tx, newHeadBlock.Hash())
	})
}

// AddFutureBlock queues a block for future processing if it is within the allowed window.
// PoS blocks (difficulty == 0) are never queued.
func (bc *BlockChain) AddFutureBlock(blk block.IBlock) error {
	max := uint64(time.Now().Unix() + maxTimeFutureBlocks)
	if blk.Time() > max {
		return fmt.Errorf("future block timestamp %v > allowed %v", blk.Time(), max)
	}
	// Note: difficulty-0 (PoS/HotStuff) blocks are NOT skipped. HotStuff blocks
	// pushed directly from the leader can arrive before their parent and must be
	// queued so processFutureBlocks imports them once the parent lands; skipping
	// them here would silently drop out-of-order blocks and stall the follower.
	concreteBlock, err := requireConcreteBlock(blk, "unexpected block type")
	if err != nil {
		return err
	}
	blockNumber, err := requireBlockNumber(concreteBlock, "block number unavailable")
	if err != nil {
		return err
	}
	// The lag executor holds it and imports it once its parent is applied:
	// a future-queue entry would only retry the same import and keep a
	// second reference to a decoded block (P7: S99's leader future-queued
	// 136 163k-tx blocks in 18 minutes, its heap spiking by 60-140M objects
	// in 30 s, while node6 queued 12).
	if bc.LagImportQueued(blk.Hash()) {
		log.Debug("future block left to the lag executor", "hash", blk.Hash(), "number", blockNumber.Uint64())
		return nil
	}
	log.Info("add future block", "hash", blk.Hash(), "number", blockNumber.Uint64(), "stateRoot", blk.StateRoot(), "txs", len(blk.Body().Transactions()))
	bc.futureBlocks.Add(blk.Hash(), concreteBlock)
	return nil
}

// =============================================================================
// Chain Insertion
// =============================================================================

// InsertChain validates contiguity and inserts blocks into the canonical chain.
func (bc *BlockChain) InsertChain(chain []block.IBlock) (int, error) {
	if len(chain) == 0 {
		return 0, nil
	}
	for i := 1; i < len(chain); i++ {
		blk, prev := chain[i], chain[i-1]
		if blk.Number64().Cmp(uint256.NewInt(0).Add(prev.Number64(), uint256.NewInt(1))) != 0 || blk.ParentHash() != prev.Hash() {
			log.Error("Non contiguous block insert",
				"number", blk.Number64().Hex(), "hash", blk.Hash(),
				"parent", blk.ParentHash(),
				"prev number", prev.Number64(), "prev hash", prev.Hash(),
			)
			return 0, fmt.Errorf("non contiguous insert: item %d is #%s [%x..], item %d is #%s [%x..] (parent [%x..])", i-1, prev.Number64().Hex(),
				prev.Hash().Bytes()[:4], i, blk.Number64().Hex(), blk.Hash().Bytes()[:4], blk.ParentHash().Bytes()[:4])
		}
	}
	if err := bc.resolveChainFrames(chain); err != nil {
		return 0, err
	}
	bc.lock.Lock()
	defer bc.lock.Unlock()
	return bc.insertChain(chain, false)
}

// insertChainLag is the lag executor's import of one block: its write may
// be handed to the ordered writer (lag_writer.go), reported in handed.
func (bc *BlockChain) insertChainLag(b block.IBlock, authorizedSwitch bool) (handed bool, err error) {
	return bc.insertChainLagIdle(b, authorizedSwitch, nil)
}

// insertChainLagIdle is insertChainLag filling idle (when set) with the
// frame resolution and bc.lock wait before the import (lag_import_idle.go).
func (bc *BlockChain) insertChainLagIdle(b block.IBlock, authorizedSwitch bool, idle *lagIdleSnap) (handed bool, err error) {
	chain := []block.IBlock{b}
	tResolve := time.Now()
	if err := bc.resolveChainFrames(chain); err != nil {
		return false, err
	}
	tLock := time.Now()
	bc.lock.Lock()
	defer bc.lock.Unlock()
	if idle != nil {
		idle.lockAt = time.Now()
		idle.resolve, idle.lockWait = tLock.Sub(tResolve), idle.lockAt.Sub(tLock)
	}
	lag := &lagInsert{idle: idle}
	_, err = bc.insertChainMode(chain, authorizedSwitch, lag)
	return lag.handed, err
}

// resolveChainFrames resolves every frame body in chain before the import
// takes bc.lock (a pull can wait on peers). It stops at the first block that
// cannot be resolved; the caller imports nothing.
func (bc *BlockChain) resolveChainFrames(chain []block.IBlock) error {
	for _, blk := range chain {
		if err := bc.ResolveFrames(blk); err != nil {
			return err
		}
	}
	return nil
}

// InsertChainAuthorized imports blocks WITH branch-switch authority: if a
// block's parent is a sibling of the applied head, the applied branch is
// reverted onto the incoming branch. Reserved for consensus-driven imports
// (the proposal chain-align in fetch-on-miss); passive paths (gossip, push,
// future-queue) must use InsertChain, which refuses to revert.
func (bc *BlockChain) InsertChainAuthorized(chain []block.IBlock) (int, error) {
	if len(chain) == 0 {
		return 0, nil
	}
	if err := bc.resolveChainFrames(chain); err != nil {
		return 0, err
	}
	// S11: same bc.lock, same diagnostic as AlignAppliedBranch above. A build
	// stall's InsertChainAuthorized call is the "import consensus parent"
	// fallback below AlignAppliedBranch in worker.go's commitWork, so this
	// wait lands in the same accumulator (TakeBuildStallLockWait), read right
	// after each call from the single build goroutine -- routine gossip/sync
	// imports calling this too could in principle add noise here, but that
	// path is reserved for consensus-driven imports, not routine traffic.
	if buildStallDiagEnabled {
		t0 := time.Now()
		bc.lock.Lock()
		bc.buildStallLockWaitNs.Add(int64(time.Since(t0)))
	} else {
		bc.lock.Lock()
	}
	defer bc.lock.Unlock()
	return bc.insertChain(chain, true)
}

func (bc *BlockChain) insertChain(chain []block.IBlock, authorizedSwitch bool) (int, error) {
	return bc.insertChainMode(chain, authorizedSwitch, nil)
}

// insertChainMode is insertChain; lag is non-nil for the lag executor's
// import, whose write may go to the ordered writer.
func (bc *BlockChain) insertChainMode(chain []block.IBlock, authorizedSwitch bool, lag *lagInsert) (int, error) {
	if bc.insertStopped() {
		return 0, nil
	}
	if bc.E1Light() {
		return bc.e1LightQueue(chain), nil
	}
	// Only the child of the block whose write is in flight imports while
	// that write runs; everything else sees the durable state.
	if bc.lagWrite.inflight != nil && !bc.lagWriteFastCandidate(chain, lag) {
		// N42_CATCHUP_SKIP_APPLIED (catchup_skip_applied.go): a catch-up or
		// fetch-on-miss import of blocks already applied or in that write
		// returns what the joined path would, without waiting for it.
		if lag == nil && catchUpSkipAppliedOn && bc.chainAppliedOrInFlightLocked(chain) {
			insertSkippedJoin.Add(1)
			return len(chain), nil
		}
		if lag == nil {
			insertJoinedWrite.Add(1)
		}
		if err := bc.joinLagWrite(); err != nil {
			return 0, err
		}
	}

	var (
		stats     = insertStats{startTime: time.Now()}
		lastCanon block.IBlock
	)
	defer func() {
		_ = lastCanon
	}()

	// Parallel header verification
	headers := make([]block.IHeader, len(chain))
	seals := make([]bool, len(chain))
	for i, blk := range chain {
		headers[i] = blk.Header()
		seals[i] = true
	}
	abort, results := bc.engine.VerifyHeaders(bc, headers, seals)
	defer close(abort)

	it := newInsertIterator(chain, results, bc.validator)
	blk, err := it.next()

	// Skip already-known blocks
	if bc.skipBlock(err) {
		// Leader-driven chains: an already-known block never moves the canonical
		// chain at import time — canonicalization is commit-driven
		// (CommitToCanonical is the single authority). writeKnownBlock would
		// re-enter the reorg/head-write path for a non-canonical sibling and
		// fight the commit authority over the canonical table.
		if bc.canonicalByCommitOnly() {
			for blk != nil && bc.skipBlock(err) {
				// A block that is STORED (even canonical) is not necessarily
				// APPLIED: the QMDB world state may sit on a same-height
				// sibling (the node's own dead candidate). On an AUTHORIZED
				// import (consensus/catch-up named this branch) such a block
				// must NOT be skipped — nothing else will ever move the
				// applied state off the sibling and onto it (observed live: a
				// node held the committed block in its DB, canonical even
				// pointed at it, but the applied head was its own candidate;
				// every fetched range was "already known" at that height and
				// the child failed unknown-ancestor forever). The main loop
				// accepts ErrKnownBlock and performs the unwind + re-exec.
				if authorizedSwitch && bc.knownBlockNeedsAuthorizedReplay(blk) {
					break
				}
				log.Debug("Ignoring already known block", "number", blk.Number64(), "hash", blk.Hash())
				stats.ignored++
				blk, err = it.next()
			}
		} else {
			var (
				reorg         bool
				current       = bc.CurrentBlock()
				currentNumber *uint256.Int
			)
			currentNumber, err = requireBlockNumber(current, "current block number unavailable")
			if err != nil {
				return it.index, err
			}
			for blk != nil && bc.skipBlock(err) {
				reorg, err = bc.forker.ReorgNeeded(current.Header(), blk.Header())
				if err != nil {
					return it.index, err
				}
				if reorg {
					blockNumber, numberErr := requireBlockNumber(blk, "block number unavailable")
					if numberErr != nil {
						return it.index, numberErr
					}
					if blockNumber.Uint64() > currentNumber.Uint64() || bc.GetCanonicalHash(blockNumber) != blk.Hash() {
						break
					}
				}
				log.Debug("Ignoring already known block", "number", blk.Number64(), "hash", blk.Hash())
				stats.ignored++
				blk, err = it.next()
			}
			for blk != nil && bc.skipBlock(err) {
				log.Debug("Writing previously known block", "number", blk.Number64(), "hash", blk.Hash())
				if err := bc.writeKnownBlock(nil, blk); err != nil {
					return it.index, err
				}
				lastCanon = blk
				blk, err = it.next()
			}
		}
	}

	switch {
	case errors.Is(err, ErrPrunedAncestor):
		// Authorized branch switch: the parent's STATE is missing because the
		// applied head is a LOSING same-height sibling of this block (the
		// world state sits on the sibling, so the parent has a header but no
		// state → ErrPrunedAncestor). insertSideChain cannot resolve this —
		// it walks down looking for a stateful ancestor it will never find
		// (QMDB keeps state only at the applied head) and the whole range is
		// rejected forever (observed live: a laggard spinning on
		// pruned-ancestor for every fetched range). The remedy is the same
		// authorized unwind the main loop performs: revert the applied
		// sibling branch so the parent's state is restored, then process this
		// block on the normal path.
		if authorizedSwitch {
			if bn, nerr := requireBlockNumber(blk, "block number unavailable"); nerr == nil {
				if uerr := bc.unwindForReimport(bn.Uint64(), blk.ParentHash(), true); uerr == nil {
					log.Info("authorized sibling switch: applied branch unwound for pruned-ancestor import",
						"number", bn.Uint64(), "hash", blk.Hash().Hex()[:12])
					err = nil // parent state restored — fall through to normal processing
				} else {
					log.Warn("authorized sibling switch failed; falling back to sidechain path",
						"number", bn.Uint64(), "err", uerr)
				}
			}
		}
		if err != nil {
			log.Debug("Pruned ancestor, inserting as sidechain", "number", blk.Number64(), "hash", blk.Hash())
			return bc.insertSideChain(blk, it, authorizedSwitch)
		}

	case errors.Is(err, ErrFutureBlock) || isUnknownAncestorErr(err):
		// Queue any block whose parent we don't have yet (not only when the parent
		// is already queued). Direct-pushed HotStuff blocks can arrive out of order
		// (e.g. block N+1 before N); future-queue them so they import once the
		// parent arrives, instead of rejecting them as bad blocks.
		for blk != nil && (it.index == 0 || isUnknownAncestorErr(err)) {
			log.Debug("Future block, postponing import", "number", blk.Number64(), "hash", blk.Hash())
			if err := bc.addFutureBlock(blk, authorizedSwitch); err != nil {
				return it.index, err
			}
			blk, err = it.next()
		}
		stats.queued += it.processed()
		stats.ignored += it.remaining()
		return it.index, err

	case err != nil && !errors.Is(err, ErrKnownBlock):
		bc.futureBlocks.Remove(blk.Hash())
		stats.ignored += len(it.chain)
		bc.reportBlock(blk, nil, err)
		return it.index, err
	}

	// Process blocks
	// Ahead executions (lag pipeline) taken by this call: their read
	// transactions stay open until the blocks are written.
	var aheadTaken []*aheadExec
	defer func() {
		for _, a := range aheadTaken {
			a.release()
		}
	}()

	evmRecord := func(ctx context.Context, db kv.RwDB, blk block.IBlock, ahead *aheadExec, f func(tx kv.Tx, ibs *state.IntraBlockState, reader state.StateReader, writer state.WriterWithChangeSets) (map[types.Address]*uint256.Int, error)) (*state.IntraBlockState, map[types.Address]*uint256.Int, error) {
		tx, err := db.BeginRo(ctx)
		if err != nil {
			return nil, nil, err
		}
		defer tx.Rollback()

		var ibs *state.IntraBlockState
		var stateReader state.StateReader
		if ahead != nil {
			// Executed ahead on the parent's snapshot (lag_pipeline_exec.go):
			// its state and readers carry over; the root and the write run
			// here, on the live tree, as for any block.
			ibs, stateReader = ahead.ibs, ahead.reader
			// N42_IMPORT_SETCOLD_LEAN: a block executed ahead does not wait
			// here for the previous block's row capture; the source is
			// installed by the next section that takes the tree's lock (its
			// root at the latest). Only for a block executed ahead: its
			// readers are lock-taking lookup sources with their own
			// transaction, while the plain path's N42_STATE_READ_QMDB reader
			// reads the tree without the lock and relies on this wait
			// (qmdb_cold_lean.go).
			bc.attachImportState(ibs, tx, blk.Time(), true)
		} else {
			ibs, stateReader = bc.importState(ctx, db, tx, blk.Time(), nil)
			// The root takes the block's prefetched credits without
			// materialising them; CommitBlock does, in the write. Profile 1
			// keeps the plain per-transaction finalize.
			ibs.SetDetachedPendingCredits(bc.qmdbEnabled && !bc.chainConfig.IsProfile1())
		}
		bc.lagPipeHook(blk, ibs)
		if bc.qmdbEnabled && bc.qmdbRootComputer != nil {
			// The live tree's cold reader points at tx (attachImportState);
			// detach before the deferred Rollback ends it (defers run LIFO),
			// so no later read faults through a finished tx. The write
			// (writeBlockWithState, lagWriteHandOff) attaches its own.
			defer bc.qmdbRootComputer.SetCold(nil)
		}
		stateWriter := state.NewNoopWriter()

		nopay, err := f(tx, ibs, stateReader, stateWriter)
		if err != nil {
			return nil, nil, err
		}
		return ibs, nopay, nil
	}

	for ; blk != nil && (err == nil || errors.Is(err, ErrKnownBlock)); blk, err = it.next() {
		if bc.insertStopped() {
			log.Debug("Abort during block processing")
			break
		}

		// Import-path phase accounting (observability only). dHdr and dBody were
		// already paid inside the it.next() that produced this block, so they are
		// captured here and added back into the total below.
		tIter := time.Now()
		dHdr, dBody := it.lastVerifyWait, it.lastBodyCheck
		var dAlign, dProcess, dValidate, dWrite time.Duration
		var procPhases ProcessPhases

		// S39 (docs/QS_BLOCK_TIME_BUDGET.md 6dr/6ds): tIter above IS the start
		// of InsertChain's own per-block processing -- 6dr's own
		// "MISSING-STAMP", distinct from the block-push handler's
		// socket-receipt "arrived" stamp and from whatever lock/queue wait
		// sits between the handler's own SetQueueTMs (just before this call)
		// and here.
		if contentionDiagEnabled {
			if b, ok := blk.(interface{ SetInsertStartTMs(int64) }); ok {
				b.SetInsertStartTMs(tIter.UnixMilli())
			}
		}

		log.Tracef("Current block: number=%v, hash=%v, difficult=%v | Insert block block: number=%v, hash=%v, difficult= %v",
			bc.CurrentBlock().Number64(), bc.CurrentBlock().Hash(), bc.CurrentBlock().Difficulty(), blk.Number64(), blk.Hash(), blk.Difficulty())

		// Out-of-order direct-pushed block: if the parent isn't imported yet,
		// future-queue this block instead of executing it. EVM execution would fail
		// to read the missing parent state and report a bad block; queuing lets it
		// import once the parent arrives and processFutureBlocks retries it. This is
		// the norm for HotStuff blocks pushed directly from the leader, which can
		// arrive before their parent.
		if n := blk.Number64().Uint64(); n > 0 && !bc.HasBlock(blk.ParentHash(), n-1) {
			if aerr := bc.addFutureBlock(blk, authorizedSwitch); aerr != nil {
				return it.index, aerr
			}
			stats.queued++
			continue
		}

		// ZK fast path: if the block has a valid ZK proof and ZK verification
		// is enabled, skip EVM re-execution and trust the proven state root.
		hasZKProof := bc.zkProving && blk.Body() != nil && len(blk.Body().ZKProof()) > 0
		if hasZKProof {
			if bc.tryZKFastPath(blk) {
				start := time.Now()
				wstart := time.Now()
				status, werr := bc.writeBlockWithState(blk, nil, nil, nil, nil)
				if werr != nil {
					return it.index, werr
				}
				blockWriteTimer.Observe(float64(time.Since(wstart)))
				blockInsertTimer.Observe(float64(time.Since(start)))
				stats.processed++
				if status == CanonStatTy {
					lastCanon = blk
				}
				log.Info("Block accepted via ZK proof (EVM skipped)", "number", blk.Number64(), "hash", blk.Hash())
				continue
			}
			// Proof exists but verification failed.
			if bc.zkRequireProof {
				log.Warn("Block rejected: ZK proof verification failed", "number", blk.Number64(), "hash", blk.Hash())
				return it.index, errZKProofRequired
			}
			// Not required — fall through to EVM execution.
		} else if bc.zkRequireProof {
			// No proof present but required.
			log.Warn("Block rejected: ZK proof required but not provided", "number", blk.Number64(), "hash", blk.Hash())
			return it.index, errZKProofRequired
		}

		start := time.Now()
		var receipts block.Receipts
		var logs []*block.Log
		var usedGas uint64
		concreteBlock, err := requireConcreteBlock(blk, "unexpected block type")
		if err != nil {
			return it.index, err
		}
		concreteHeader, err := requireConcreteHeader(concreteBlock.Header(), "unexpected block header type")
		if err != nil {
			return it.index, err
		}
		blockNumber, err := requireBlockNumber(blk, "block number unavailable")
		if err != nil {
			return it.index, err
		}

		// Applied-evidence known-block gate. The validator's ErrKnownBlock uses
		// HasBlockAndState = IsCanonicalHash, which on a commit-authority-only
		// chain is FALSE for a block that was just written but not yet
		// committed — so a concurrent re-import of the very block this node
		// just applied (fetch-on-miss racing the leader's own write; observed
		// live) sailed past every known-block skip, and unwindForReimport
		// "branch-switched" the block onto itself: a pointless revert+re-execute
		// of an identical block that destabilized the live tree under the
		// next build. A block whose state IS the applied lineage needs nothing
		// from this loop.
		if bc.qmdbEnabled && bc.HasAppliedBlock(blk.Hash(), blockNumber.Uint64()) {
			log.Debug("Ignoring already applied block", "number", blockNumber.Uint64(), "hash", blk.Hash())
			stats.ignored++
			continue
		}

		// HotStuff branch switch: if the applied world state is not the state of
		// this block's parent (same-height sibling re-import / view-change
		// re-proposal), cleanly revert applied blocks until it is — the EVM must
		// read the parent's state and the QMDB tree must re-append at identical
		// slots (its root is append-order-dependent). Committed BEFORE evmRecord
		// so the execution's read snapshot sees the reverted state. No-op on the
		// plain forward path.
		tAlign := time.Now()
		// The child of the block whose write is in flight: the tree is exactly
		// its parent (checked), so the marker-based alignment below, which
		// reads the durable marker one block behind, has nothing to do.
		lagFast := bc.lagWrite.inflight != nil && bc.lagWriteFastReady()
		if lagFast {
			bc.lagWrite.overlap.Add(1)
		} else {
			if err := bc.joinLagWrite(); err != nil {
				return it.index, err
			}
		}
		if lagFast {
			// skip the alignment
		} else if uerr := bc.unwindForReimport(blockNumber.Uint64(), blk.ParentHash(), authorizedSwitch); uerr != nil {
			if errors.Is(uerr, consensus.ErrUnknownAncestor) || errors.Is(uerr, errRevertUnavailable) {
				// Either the incoming block's parent is a sibling this node never
				// applied, or the revert hit a recoverable local QMDB condition
				// (stale/missing leaf blob). Both are non-fatal: future-queue the
				// block and let it retry — never crash, never mark it BAD.
				if errors.Is(uerr, errRevertUnavailable) {
					log.Warn("branch-switch revert unavailable; future-queuing block",
						"number", blockNumber.Uint64(), "hash", fmt.Sprintf("%x", blk.Hash().Bytes()[:8]), "err", uerr)
				}
				if aerr := bc.addFutureBlock(blk, authorizedSwitch); aerr != nil {
					return it.index, aerr
				}
				stats.queued++
				continue
			}
			return it.index, uerr
		}

		// Second line of defense against a dangling candidate: a leader whose
		// sealed block lost the view (or never sealed) left that candidate's
		// appends on the live tree; executing the incoming winner on top would
		// compute a shifted root. The miner peels on its own path — this covers
		// the import path racing ahead of it.
		if !lagFast {
			bc.PeelDanglingQMDBAppends()
		}
		// Pre-execution invariant: the live tree must BE the parent's
		// post-state. Any tree/marker discontinuity (observed live: a store
		// rewound by an unwind while the marker claimed blocks the tree never
		// held) would otherwise execute on the wrong base and produce a root
		// the cluster rejects — silently before root verification existed,
		// loudly-but-wastefully after. Realign the marker to the tree and
		// future-queue the block; catch-up then replays forward from the
		// tree's true height.
		if lagFast {
			// checked by lagWriteFastReady
		} else if qerr := bc.ensureQMDBTreeAtParent(blk); qerr != nil {
			if errors.Is(qerr, errQMDBBehindParent) {
				log.Debug("block ahead of the applied state; future-queuing",
					"number", blockNumber.Uint64())
			} else {
				log.Warn("QMDB tree/marker discontinuity before execution; realigned and queueing",
					"number", blockNumber.Uint64(), "err", qerr)
			}
			if aerr := bc.addFutureBlock(blk, authorizedSwitch); aerr != nil {
				return it.index, aerr
			}
			stats.queued++
			continue
		}
		dAlign = time.Since(tAlign)
		// Lag pipeline: this block may have executed ahead, on its parent's
		// snapshot, while the parent was rooted and written.
		tAhead := time.Now()
		ahead := bc.lagPipeTake(blk, blockNumber.Uint64())
		dAheadWait := time.Since(tAhead)
		if lagFast && ahead == nil {
			// The serial path reads the store, which does not hold the
			// parent yet: let its write land first.
			if err := bc.joinLagWrite(); err != nil {
				return it.index, err
			}
		}
		if ahead != nil {
			aheadTaken = append(aheadTaken, ahead)
		}
		// Under deferred execution the write stores the block's executed
		// result; its receipts part needs only the receipts, final once the
		// ahead run collected them, so it is hashed while the state root runs.
		deferredExec := bc.chainConfig != nil && bc.chainConfig.IsDeferredExecution(concreteHeader.Time)
		bc.receiptsFuture = nil
		if ahead != nil && deferredExec && ahead.run != nil {
			bc.receiptsFuture = startReceiptsResult(bc.chainConfig, blockNumber.Uint64(), blk.Hash(), ahead.run.Receipts)
		}
		// N42_LAG_WRITE_EARLY_PREP: the write's preparation may start inside
		// the root (lag_writer.go lagWriteEarlyPrep); earlySlot then holds it.
		var earlySlot *earlyPrepSlot
		earlyPrep := func() *stateWritePrep {
			if earlySlot == nil {
				return nil
			}
			return earlySlot.settle()
		}
		ibs, nopay, err := evmRecord(bc.ctx, bc.ChainDB, blk, ahead, func(tx kv.Tx, ibs *state.IntraBlockState, reader state.StateReader, writer state.WriterWithChangeSets) (map[types.Address]*uint256.Int, error) {
			earlySlot = bc.lagWriteEarlyPrepArm(concreteBlock, ibs, lag, ahead)
			res, xerr := bc.executeImportBlock(tx, ibs, reader, writer, concreteBlock, concreteHeader, nil, ahead)
			receipts, logs, usedGas = res.receipts, res.logs, res.usedGas
			procPhases, dProcess, dValidate = res.phases, res.dProcess, res.dValidate
			return res.nopay, xerr
		})
		if err != nil {
			if ep := earlyPrep(); ep != nil {
				// Nothing writes this block; the preparation reads through
				// the ahead run's transaction, released when this call ends.
				_, _ = ep.wait()
			}
			// The execution tx above rolled back, but the live QMDB tree is
			// NOT transactional: if execution got as far as ComputeRoot (a
			// ValidateState root mismatch always does), the failed block's
			// appends are already on the tree, undo row never persisted —
			// they could never be unwound and every later root would be
			// silently shifted (observed live as disk/tree/cluster
			// divergence). Peel them off with the in-memory undo record.
			bc.receiptsFuture = nil
			bc.revertUncommittedQMDBAppends(blockNumber.Uint64())
			bc.lagPipeSettle(blk.Hash(), false)
			if strings.Contains(err.Error(), "nonce too high") {
				// Execution ran ahead of the applied state (see evmRecord):
				// queue the block for replay once its prefix lands — the same
				// treatment as an unknown ancestor. Under transaction load
				// this fired about once a minute as a transient, self-healing
				// "BAD BLOCK" that was never actually bad.
				log.Debug("nonce gap during execution; future-queuing block",
					"number", blk.Number64().Uint64(), "err", err)
				if aerr := bc.addFutureBlock(blk, authorizedSwitch); aerr != nil {
					return it.index, aerr
				}
				stats.queued++
				continue
			}
			return it.index, err
		}

		// Early vote: execution and state validation just succeeded, which is
		// exactly what the import-gated vote certifies. Fire the consensus
		// notification NOW, on its own goroutine, so the vote round overlaps
		// the ~150-250ms persistence below instead of waiting behind it. A
		// writeBlockWithState failure after this is a local durability
		// problem (the node re-imports on recovery), not a vote-safety one.
		if bc.executedHook != nil {
			if hdr, ok := blk.Header().(*block.Header); ok && hdr != nil {
				h, th, ph, num, extra := blk.Hash(), blk.TxHash(), hdr.ParentHash, hdr.Number.Uint64(), hdr.Extra
				go bc.executedHook(h, th, ph, num, extra)
			}
		}

		if bc.receiptsFuture == nil && deferredExec {
			// Serial path: hashed while the write's earlier tables land.
			bc.receiptsFuture = startReceiptsResult(bc.chainConfig, blockNumber.Uint64(), blk.Hash(), receipts)
		}
		// N42_LAG_RESULT_EARLY: the result is final now; the leader's gate
		// and build may take it before the hand-off's wait for the previous
		// write (lag_gate_applied.go). Withdrawn once the hand-off returned.
		var earlyRes *lagEarlyResult
		if lag != nil {
			earlyRes = bc.lagPublishEarlyResult(concreteBlock, receipts, ibs, usedGas)
		}
		wstart := time.Now()
		var status WriteStatus
		if err = lagPipeInjectedFailure(blk.Hash()); err == nil {
			var ep *stateWritePrep
			if earlySlot != nil {
				// N42_LAG_WRITE_EARLY_PREP_DELAY: an armed preparation the
				// child's launch has not started yet starts now.
				ep = earlySlot.forHandoff()
			}
			if lag != nil && (ep != nil || bc.lagWriteUsable(blk, ibs)) {
				// The ordered writer makes it durable; the next block's root
				// overlaps the write (lag_writer.go).
				var handAhead *aheadExec
				if ahead != nil {
					// Its read transaction stays open until the write is done.
					handAhead = ahead
					aheadTaken = aheadTaken[:len(aheadTaken)-1]
				}
				if err = bc.lagWriteHandOff(concreteBlock, receipts, ibs, nopay, usedGas, handAhead, ep); err == nil {
					lag.handed = true
					status = SideStatTy
				} else if handAhead != nil {
					aheadTaken = append(aheadTaken, handAhead)
				}
			} else {
				status, err = bc.writeBlockWithState(blk, receipts, ibs, nopay, &usedGas)
			}
		} else if ep := earlyPrep(); ep != nil {
			// Not written: let the preparation finish with the state it owns.
			_, _ = ep.wait()
		}
		bc.lagWithdrawEarlyResult(earlyRes)
		bc.receiptsFuture = nil
		if err != nil {
			// writeBlockWithState rolled its tx back, but execution above already
			// put this block's appends on the non-transactional live QMDB tree
			// with the undo still in RAM. Peel them now under bc.lock — the same
			// treatment the execution-failure path (above) and the leader-seal
			// path (WriteBlockWithState) already apply. Leaving them dangling for
			// "the next insertChain's PeelDanglingQMDBAppends" opens a race: a
			// leader WriteBlockWithState acquiring bc.lock first would ComputeRoot
			// over the dangling appends (its checkQMDBLeaderSealParent still sees
			// marker==parent because this tx rolled back), trip the reproduce
			// guard, and StartUndoRecording would overwrite the dangling undo —
			// the appends then become un-peelable and the node wedges until a
			// restart reloads the tree from disk. No-op for non-QMDB / nothing
			// appended.
			//
			// A write error (e.g. a qmdb.LeafSourceError from the dead-row
			// reclaim's reads) is not an execution verdict: the block is not
			// reported, not future-queued, and the sync layer marks bad only
			// consensus.ErrExecutionInvalid. With the tree peeled back to the
			// parent and the reclaim still queued (AbortFlushed), the next
			// delivery of the block re-imports it from scratch: gossip re-push,
			// the sync catch-up from the applied head, or a child's
			// missing-parent fetch. Only a persistent read failure (a broken
			// database) keeps failing, loudly, at this height.
			// TestQMDBWriteReadErrorIsRetriedNotWedged covers the retry.
			bc.revertUncommittedQMDBAppends(blockNumber.Uint64())
			bc.lagPipeSettle(blk.Hash(), false)
			return it.index, err
		}
		bc.lagPipeSettle(blk.Hash(), true)
		dWrite = time.Since(wstart)
		blockWriteTimer.Observe(float64(dWrite))
		blockInsertTimer.Observe(float64(time.Since(start)))

		// One compact, greppable line per imported block — the follower-side
		// counterpart of "miner: build phases" (which covers only the leader's
		// build) and of "blockwrite phases" (which covers only what happens once
		// execution is done). Between them these three lines account for a block
		// end to end on both roles.
		//
		//	hdr   wait on the parallel VerifyHeaders result (HotStuff BLS seal)
		//	body  ValidateBody — recomputes the transaction root over every tx
		//	align QMDB tree/marker alignment: unwindForReimport + dangling-append
		//	      peel + ensureQMDBTreeAtParent. Zero on the plain forward path.
		//	recov parallel sender recovery. Work that used to be hidden inside
		//	      exec, one serial secp256k1 recovery per transaction; the miner
		//	      never pays it because the pool cached the sender at admission.
		//	exec  pure EVM: the per-transaction ApplyTransaction loop. This is the
		//	      like-for-like counterpart of the miner's fillTx.
		//	root  state root #3 (engine.Finalize -> ibs.IntermediateRoot on the
		//	      LIVE commitment tree) — the counterpart of the miner's finalize,
		//	      NOT of fillTx. proc is recov+prep+exec+root, i.e. all of Process.
		//	valid ValidateState: receipt bloom + receipt root.
		//	write writeBlockWithState in full; "blockwrite phases" breaks it down.
		if fn := importPhasesHook; fn != nil {
			var at *AheadTimes
			if ahead != nil {
				at = &AheadTimes{Pre: ahead.pre, Run: ahead.took, Wait: dAheadWait}
			}
			fn(blockNumber.Uint64(), procPhases, dProcess, dValidate, dWrite, at)
		}
		{
			dTotal := dHdr + dBody + time.Since(tIter)
			fields := []interface{}{
				"n", blockNumber.Uint64(), "txs", len(blk.Transactions()), "gas", usedGas,
				"hdr", dHdr, "body", dBody, "align", dAlign,
				"recov", procPhases.Recover, "prefetch", procPhases.Prefetch, "prep", procPhases.Prep,
				"exec", procPhases.Exec, "root", procPhases.Finalize,
				"setup", procPhases.Setup, "collect", procPhases.Collect,
				"proc", dProcess, "valid", dValidate, "write", dWrite, "total", dTotal,
				"tMs", time.Now().UnixMilli(),
			}
			if ahead != nil {
				// Executed ahead: exec/collect above ran while the parent was
				// rooted and written; aheadWait is what this import waited
				// for it, aheadRun its whole run. launch*: the launch against
				// the parent's snapshot publication (lagPipeLaunch); c*/apply*:
				// collect's parts and the MVS fold's split.
				fields = append(fields, "ahead", true, "aheadWait", dAheadWait, "aheadRun", ahead.took, "aheadPre", ahead.pre,
					"queueWaitMs", ahead.queueWait.Milliseconds(),
					"aheadStartTMs", ahead.started.UnixMilli(), "stmEndTMs", tsMs(procPhases.StmEnd),
					"prepStartTMs", tsMs(ahead.prepStart), "prepEndTMs", tsMs(ahead.prepEnd),
					"launchBy", lagLaunchName(ahead.launchBy), "launchLag", ahead.launchLag,
					"childArriveAfterHook", ahead.queuedAfterHook, "childAvailCheck", ahead.availCheck,
					"takeAfterHook", aheadTakeAfterHook(ahead, tAhead),
					"setupAff", procPhases.SetupAffinity, "setupSys", procPhases.SetupBlockStart,
					"cRcpt", procPhases.CollectReceipts, "cApply", procPhases.CollectApply,
					"cPref", procPhases.CollectPrefetch, "cFees", procPhases.CollectFees,
					"applyWalk", procPhases.ApplyWalk, "applyAcct", procPhases.ApplyAccounts, "applySto", procPhases.ApplyStorage,
					"cRcptRun", procPhases.CollectRcptRun, "earlyPub", lagEarlyPublishOn, "finFast", state.FinalizeFastOn(), "foldNJ", state.FoldNoJournalOn())
				// aheadPre's split (r69a): drain, frames, the claim of the
				// preparation (fill: its base prefill part), bind the rest;
				// read per launchBy (N42_AHEAD_PRE_EARLY cuts a late fill).
				fields = append(fields, "aheadPreDrain", ahead.preDrain, "aheadPreFrames", ahead.preFrames,
					"aheadPreClaim", ahead.preClaim, "aheadPreFill", ahead.preFill,
					"aheadPreBind", ahead.pre-ahead.preDrain-ahead.preFrames-ahead.preClaim,
					"aheadPreCut", ahead.preCut, "preEarly", aheadPreEarlyOn, "resultEarly", lagResultEarlyOn)
			}
			// The root's own split (P7: the fleet logged only the total):
			// the wait for the tree's readers, the dirty-set collection, the
			// apply, the snapshot publish, and the credits the root took
			// detached (P4b) against those it materialised as objects.
			if cr := commitment.LastComputeRootPhases(); cr != nil {
				fields = append(fields, "rootLock", cr.LockWait, "rootOps", cr.Collect, "rootApply", cr.Apply,
					// r100a: the root's exclusive hold of the tree lock.
					"rootHold", cr.Hold)
				if cr.Hinted {
					// r100a: the lanes' root ops hint (N42_ROOT_OPS_FROM_RUN,
					// N42_ROOT_OPS_UNLOCKED): the build before the lock, the
					// hint's use, hits, misses, unused entries, why it was not
					// used, the check verdict and its build off the chain.
					fields = append(fields, "rootPreOps", cr.PreOps, "rootHintUsed", cr.HintUsed,
						"rootHintHits", cr.HintHits, "rootHintMisses", cr.HintMisses, "rootHintUnused", cr.HintUnused,
						"rootHintWhy", cr.HintWhy, "rootHintCheck", cr.HintCheck, "rootHintBuild", cr.HintBuild)
				}
			}
			// Finalize's span on an ahead run up to the post-state hook (the
			// child's launch), step by step, then the hook, the root
			// computer and what follows it (ProcessPhases.FinPreHook).
			if rp := procPhases.RootPrep; ahead != nil && !rp.Enter.IsZero() {
				fields = append(fields, "fPreHook", procPhases.FinPreHook, "fBlockEnd", procPhases.FinBlockEnd,
					"fSysCall", procPhases.FinSysCall, "fSysFin", procPhases.FinSysFinalize,
					"fEngine", procPhases.FinEngine, "fPending", rp.Pending, "fDetach", rp.Detach, "fMat", rp.Mat,
					"fMerge", rp.Merge, "fSort", rp.Sort, "fLoop", rp.Loop, "fTail", rp.Tail, "fDirty", rp.Dirty,
					"fHook", rp.Hook, "fCompute", rp.Compute, "fAfter", procPhases.FinAfter)
				if state.FinalizeHoistOn() {
					_, fb := state.FinalizeHoistStats()
					fields = append(fields, "fHoist", rp.Hoisted, "fHoistFb", fb)
					if rp.Hoisted {
						// fDetach's parts: the wait for the hoisted goroutine,
						// its run from the arm, and the arm-to-take gap.
						fields = append(fields, "fHoistWait", rp.HoistWait, "fHoistRun", rp.HoistRun, "fHoistGap", rp.HoistGap)
						hp := rp.HoistParts
						fields = append(fields, "fHoistStart", hp.Start, "fHoistSort", hp.Sort, "fHoistDedupe", hp.Dedupe,
							"fHoistAlloc", hp.Alloc, "fHoistLookup", hp.Lookup, "fHoistLastStart", hp.LastStart,
							"fHoistBusy", hp.Busy, "fHoistListed", hp.Listed, "fHoistCredits", hp.Credits, "fHoistWorkers", hp.Workers)
					}
				}
				// fLoop's object resolution; N42_PREHOOK_CUT's credit inserts
				// (their run from before fSort, and fLoop's wait for them).
				fields = append(fields, "fObjs", rp.Objs, "fCutMode", state.PrehookCutMode())
				if rp.Cut {
					fields = append(fields, "fCredIns", rp.CredIns, "fCredJoin", rp.CredJoin)
				}
				if state.PrehookCreditIndexOn() {
					fields = append(fields, bc.creditIndexLogFields(rp)...)
				}
			}
			if det, mat := state.LastRootCredits(); det+mat > 0 {
				fields = append(fields, "creditsDetached", det, "creditsMaterialised", mat)
			}
			fields = append(fields, "publish", time.Duration(lagPublishNanos.Load()))
			if lag != nil && lag.handed {
				// write above is the hand-off to the ordered writer;
				// handWait is its wait for the previous block's write.
				fields = append(fields, "handed", true, "handWait", time.Duration(bc.lagWrite.lastWait.Load()),
					"handoffUs", bc.lagWrite.lastHandoff.Load()/1000, "handLean", lagHandoffLean)
				// handWait split by the phase the previous write was in.
				fields = append(fields, bc.lagWaitSplitFields()...)
			}
			fields = append(fields, bc.lagPipeLogFields()...)
			if lag != nil && lag.idle != nil {
				// r94a: the import's idle before this block (lag_import_idle.go).
				fields = append(fields, lag.idle.fields(tIter)...)
				lag.idle.loggedAt, lag.idle.loggedSet = time.Now(), true
			}
			if lag != nil {
				// r94a: GC since the previous lag import's line.
				fields = append(fields, gcBlockFields()...)
			}
			fields = append(fields, senderSrcLogFields()...)
			if procPhases.Skipped > 0 {
				fields = append(fields, "skipped", procPhases.Skipped)
			}
			// S32 (docs/QS_BLOCK_TIME_BUDGET.md 6di/6dj,
			// N42_BLOCK_DECODE_REUSE_POOL): counters only, no per-block info
			// log of their own -- how many of this block's transactions were
			// reused from the pool vs freshly decoded on the block-push
			// receive path. Zero/zero for a block that took any other path
			// (gossip, catch-up fetch) or arrived with the switch off.
			if rs, ok := blk.(interface{ DecodeReuseStats() (int, int) }); ok {
				reused, decoded := rs.DecodeReuseStats()
				fields = append(fields, "reuse", reused, "dec", decoded)
			}
			// S39 (docs/QS_BLOCK_TIME_BUDGET.md 6dr/6ds): the named hand-off
			// stamps a follower's block-push receive path recorded, gated on
			// the WRITER's own N42_CONTENTION_DIAG (internal/sync's and this
			// package's own copies) -- all zero for a block that took a
			// different path (gossip, catch-up fetch) or arrived with the
			// diag off, exactly like reuse/dec above. rxEnd/decStart/decEnd
			// bracket the chunk read and full decode; chkStart/chkEnd bracket
			// CheckDeferredBlock; q is the instant the handler called
			// InsertChain; insStart is this loop's own tIter, the
			// "MISSING-STAMP" 6dr asked for -- q -> insStart is the lock/
			// queue wait between the handler and InsertChain's own
			// processing. insDispatch (S42, N42_DEFERRED_CHECK_CONCURRENT) is
			// set at the same call site as q; comparing it against
			// chkStart/chkEnd shows whether the check ran sequentially before
			// InsertChain (today) or concurrently beside it.
			if is, ok := blk.(interface {
				ImportStamps() (rxEnd, decStart, decEnd, chkStart, chkEnd, q, insDispatch, insStart int64)
			}); ok {
				rxEnd, decStart, decEnd, chkStart, chkEnd, q, insDispatch, insStart := is.ImportStamps()
				fields = append(fields,
					"rxEndTMs", rxEnd, "decStartTMs", decStart, "decEndTMs", decEnd,
					"chkStartTMs", chkStart, "chkEndTMs", chkEnd,
					"qTMs", q, "insDispatchTMs", insDispatch, "insStartTMs", insStart)
			}
			// Cumulative non-lag imports that skipped / joined the write in
			// flight (N42_CATCHUP_SKIP_APPLIED, catchup_skip_applied.go).
			insSkipJoin, insJoined := InsertJoinStats()
			fields = append(fields, "insSkipJoin", insSkipJoin, "insJoinedWrite", insJoined)
			fields = append(fields, bc.setColdLogFields()...)
			fields = append(fields, headerVerifyLogFields()...)
			if dTotal >= slowBlockThreshold {
				log.Info("blockimport phases", fields...)
			} else {
				log.Debug("blockimport phases", fields...)
			}
		}
		if body, ok := blk.Body().(*block.Body); ok && body.IsFrameBody() {
			LogFrameSkips("import", blockNumber.Uint64(), len(blk.Transactions()), procPhases.Skipped, &procPhases.SkipReasons)
		}

		stats.processed++
		stats.usedGas += usedGas

		switch status {
		case CanonStatTy:
			log.Trace("Inserted new block ", "number ", blk.Number64(), "hash", blk.Hash(),
				"txs", len(blk.Transactions()), "gas", blk.GasUsed(),
				"elapsed", time.Since(start).Seconds(), "root", blk.StateRoot())
			// HotStuff announces logs at commit instead (commit_logs.go).
			if len(logs) > 0 && !bc.canonicalByCommitOnly() {
				event.GlobalEvent.Send(common.NewLogsEvent{Logs: logs})
			}
			lastCanon = blk
		case SideStatTy:
			log.Debug("Inserted forked block", "number", blk.Number64(), "hash", blk.Hash(),
				"diff", blk.Difficulty(), "elapsed", time.Since(start).Seconds(),
				"txs", len(blk.Transactions()), "gas", blk.GasUsed(), "root", blk.StateRoot())
		default:
			log.Warn("Inserted block with unknown status", "number", blk.Number64(), "hash", blk.Hash(),
				"diff", blk.Difficulty(), "elapsed", time.Since(start).Seconds(),
				"txs", len(blk.Transactions()), "gas", blk.GasUsed(), "root", blk.StateRoot())
		}
	}

	// Queue remaining future blocks
	if blk != nil && errors.Is(err, ErrFutureBlock) {
		if err := bc.addFutureBlock(blk, authorizedSwitch); err != nil {
			return it.index, err
		}
		blk, err = it.next()
		for ; blk != nil && errors.Is(err, ErrUnknownAncestor); blk, err = it.next() {
			if err := bc.addFutureBlock(blk, authorizedSwitch); err != nil {
				return it.index, err
			}
			stats.queued++
		}
	}
	stats.ignored += it.remaining()
	return it.index, err
}

// importExec is what executing an imported block produced.
type importExec struct {
	receipts  block.Receipts
	nopay     map[types.Address]*uint256.Int
	logs      []*block.Log
	usedGas   uint64
	phases    ProcessPhases
	dProcess  time.Duration
	dValidate time.Duration
}

// importParent is an imported block's parent whose write is still in flight
// (range catch-up pipelining): its header and executed result are not in the
// store yet. nil on every other path.
type importParent struct {
	hash   types.Hash
	hdr    *block.Header
	result rawdb.ExecutedResult
}

// executeImportBlock runs an imported block on ibs: the deferred-execution
// header check, Process (state root included) and ValidateState. Errors are
// classified as insertChain has always classified them: a deterministic
// violation is wrapped in consensus.ErrExecutionInvalid (and reported), a
// transient one is returned as is.
func (bc *BlockChain) executeImportBlock(tx kv.Tx, ibs *state.IntraBlockState, reader state.StateReader, writer state.WriterWithChangeSets,
	concreteBlock *block.Block, concreteHeader *block.Header, parent *importParent, ahead *aheadExec) (res importExec, _ error) {
	var blk block.IBlock = concreteBlock
	getHeader := func(hash types.Hash, number uint64) *block.Header {
		if parent != nil && parent.hdr != nil && hash == parent.hash && number == parent.hdr.Number.Uint64() {
			return parent.hdr
		}
		return bc.readHeaderOrPending(tx, hash, number)
	}
	blockHashFunc := GetHashFn(concreteHeader, getHeader)

	// Start state prefetching in background if cache is available.
	if bc.prefetchEnabled && ahead == nil {
		prefetcher := NewStatePrefetcher(bc.chainConfig)
		if bc.prefetchPredictor != nil {
			prefetcher.SetPredictor(bc.prefetchPredictor)
		}
		prefetcher.Prefetch(concreteBlock, reader)
		defer prefetcher.Close()
	}

	if bc.chainConfig != nil && bc.chainConfig.IsDeferredExecution(concreteBlock.Header().(*block.Header).Time) {
		hdr := concreteBlock.Header().(*block.Header)
		var derr error
		if parent != nil && parent.hdr != nil && hdr.ParentHash == parent.hash {
			// The parent's write is in flight: its header and executed
			// result come from the import that handed it off.
			derr = checkDeferredHeaderAgainst(bc.chainConfig, hdr, parent.hdr, func() (rawdb.ExecutedResult, error) {
				return parent.result, nil
			})
		} else {
			parentHdr := bc.readHeaderOrPending(tx, hdr.ParentHash, hdr.Number.Uint64()-1)
			if parentHdr == nil {
				return res, fmt.Errorf("%w: parent header %x of block %d not stored", ErrDeferredResultUnknown, hdr.ParentHash[:8], hdr.Number.Uint64())
			}
			derr = checkDeferredHeader(bc.chainConfig, tx, hdr, parentHdr)
		}
		if derr != nil {
			if errors.Is(derr, ErrDeferredResultUnknown) {
				// The parent is stored but not applied here yet: queue
				// and retry after it lands, like a missing ancestor.
				return res, fmt.Errorf("%w: %w", ErrPrunedAncestor, derr)
			}
			bc.reportBlock(blk, nil, derr)
			return res, fmt.Errorf("%w: %w", consensus.ErrExecutionInvalid, derr)
		}
	}
	pstart := time.Now()
	var err error
	if ahead != nil {
		res.receipts, res.nopay, res.logs, res.usedGas, err = bc.process.(*StateProcessor).FinishParallel(concreteBlock, ibs, ahead.run)
	} else if bc.parallelEVM {
		if sp, ok := bc.process.(*StateProcessor); ok {
			res.receipts, res.nopay, res.logs, res.usedGas, err = sp.ProcessParallel(concreteBlock, ibs, reader, writer, blockHashFunc)
		} else {
			res.receipts, res.nopay, res.logs, res.usedGas, err = bc.process.Process(concreteBlock, ibs, reader, writer, blockHashFunc)
		}
	} else {
		res.receipts, res.nopay, res.logs, res.usedGas, err = bc.process.Process(concreteBlock, ibs, reader, writer, blockHashFunc)
	}
	if err != nil {
		// Only a deterministic execution / consensus violation is a bad
		// block. Transient/internal failures — a nonce-too-high ordering
		// gap (block ran ahead of the executed state), context
		// cancellation, an unavailable ancestor, or a DB/IO error wrapped
		// as consensus.ErrInternal — are RETRYABLE: the outer loop queues
		// or retries them. Marking those BAD cached a healthy block as bad
		// until a restart cleared the LRU (the recurring QMDB pain); the
		// is_validation_error split (mirroring reth) prevents it.
		if consensus.IsInternalError(err) || strings.Contains(err.Error(), "nonce too high") {
			return res, err
		}
		bc.reportBlock(blk, res.receipts, err)
		return res, fmt.Errorf("%w: %w", consensus.ErrExecutionInvalid, err)
	}
	ptime := time.Since(pstart)
	res.dProcess = ptime
	// Split Process into EVM execution vs state root #3. Both the serial
	// Process and the strict parallel run publish their breakdown (the
	// parallel one adds setup and collect).
	if sp, ok := bc.process.(*StateProcessor); ok {
		res.phases = sp.LastPhases()
	}

	vstart := time.Now()
	if err := bc.validator.ValidateState(blk, ibs, res.receipts, res.usedGas); err != nil {
		bc.reportBlock(blk, res.receipts, err)
		return res, fmt.Errorf("%w: %w", consensus.ErrExecutionInvalid, err)
	}
	vtime := time.Since(vstart)
	res.dValidate = vtime

	blockExecutionTimer.Observe(float64(ptime))
	blockValidationTimer.Observe(float64(vtime))
	return res, nil
}

// importState builds the IntraBlockState an imported block executes on:
// the plain state of tx, the configured read wrappers, and the live root
// computers. layers, when set, are unwritten ancestors' post-states laid
// over the store (range catch-up pipelining); nil everywhere else.
func (bc *BlockChain) importState(ctx context.Context, db kv.RwDB, tx kv.Tx, blockTime uint64, layers []*state.PostState) (*state.IntraBlockState, state.StateReader) {
	plainReader := state.NewPlainStateReader(tx)
	var stateReader state.StateReader = plainReader
	// The optional batch reader is limited to a single MDBX database and the
	// serial plain-state path; wrapper caches and the experimental shared-reader
	// parallel executor retain their existing behavior.
	if _, directMDBX := db.(*mdbx.MdbxKV); directMDBX && accountPrefetchWorkers > 0 &&
		!bc.parallelEVM && !bc.prefetchEnabled && commitment.QMDBStateReadMode() == commitment.QMDBReadOff {
		stateReader = &blockAccountPrefetchReader{PlainStateReader: plainReader, ctx: ctx, db: db, viewID: tx.ViewID(), workers: accountPrefetchWorkers}
	}
	if cache := layered.ExtractCache(db); cache != nil {
		stateReader = state.NewCachedStateReader(stateReader, cache)
	}
	// N42_STATE_READ_QMDB (default off) reads accounts and storage slots
	// from the QMDB tree instead of the address-keyed `Account` table.
	// Round 19's write probe put `Account` at 16,096 random-keyed rows a
	// block -- ~64.4 MB of the 71.0 MB MDBX dirties, 90% of the bytes from
	// 10% of the payload -- and the tree already holds the same values in
	// the same encoding. `verify` reads both and reports divergence while
	// still ANSWERING from the plain reader, so an equivalence round cannot
	// change a block's outcome; nothing here stops the plain write.
	if mode := commitment.QMDBStateReadMode(); mode != commitment.QMDBReadOff &&
		bc.qmdbEnabled && bc.qmdbRootComputer != nil {
		if src := bc.qmdbRootComputer.ValueSource(); src != nil {
			stateReader = commitment.NewQMDBStateReader(src, stateReader, mode)
		}
	}
	// Range catch-up pipelining: the parent's unwritten post-state, layered
	// over the store (nil on every other path).
	if len(layers) > 0 {
		stateReader = state.LayerPostStates(layers, stateReader)
	}
	// The parallel processor seeds this layer with the block's
	// delta-credited recipients, read across its workers, so the
	// block-end fold does not read them from the store one by one.
	prefetch := state.NewAccountPrefetch(stateReader)
	stateReader = prefetch
	ibs := state.New(stateReader)
	ibs.SetAccountPrefetch(prefetch)
	if len(layers) > 0 {
		ibs.SetPostStateLayers(layers)
	}
	bc.attachImportState(ibs, tx, blockTime, false)
	return ibs, stateReader
}

// attachImportState points the chain's root computers at tx and ibs at them,
// and applies the block's account rule: what importState does to the state it
// builds, and the import to one executed ahead (lean: see SetColdLean).
func (bc *BlockChain) attachImportState(ibs *state.IntraBlockState, tx kv.Tx, blockTime uint64, lean bool) {
	// Inject root computer for tree-based state root computation.
	// JMT: only for fresh chains where all blocks use JMT from genesis.
	// MPT: always inject when enabled (branches persisted in MDBX).
	if bc.rootComputer != nil && bc.jmtForBlockProcessing {
		ibs.SetRootComputer(bc.rootComputer)
	}
	if bc.mptEnabled && bc.mptRootComputer != nil {
		bc.mptRootComputer.SetReadTx(tx)
		bc.mptRootComputer.SetStateReader(commitment.NewPlainStateMPTReader(tx))
		ibs.SetRootComputer(bc.mptRootComputer)
	}
	if bc.qmdbEnabled && bc.qmdbRootComputer != nil {
		// QMDB faults flushed entries back from the committed positional log
		// via this block's read tx; the in-RAM index keeps key->slot resident.
		if lean && commitment.ImportSetColdLeanOn() {
			bc.qmdbRootComputer.SetColdLean(tx)
		} else {
			bc.qmdbRootComputer.SetCold(tx)
		}
		ibs.SetRootComputer(bc.qmdbRootComputer)
	}
	// The unchanged-account rule (UnchangedAccountNoOpTime) for this
	// block, decided as block production, HotStuff's Finalize and replay
	// decide it, so an APoS engine's Finalize computes the same root.
	ibs.ApplyUnchangedAccountRule(bc.chainConfig, blockTime)
}

// =============================================================================
// Sidechain Insertion
// =============================================================================

func (bc *BlockChain) insertSideChain(blk block.IBlock, it *insertIterator, authorizedSwitch bool) (int, error) {
	var (
		externTd      uint256.Int
		lastBlock     = blk
		current       = bc.CurrentBlock()
		currentNumber *uint256.Int
	)
	err := ErrPrunedAncestor
	currentNumber, err = requireBlockNumber(current, "current block number unavailable")
	if err != nil {
		return 0, err
	}

	for ; blk != nil && errors.Is(err, ErrPrunedAncestor); blk, err = it.next() {
		blockNumber, numberErr := requireBlockNumber(blk, "block number unavailable")
		if numberErr != nil {
			return it.index, numberErr
		}
		if currentNumber.Cmp(blockNumber) >= 0 {
			canonical, err := bc.GetBlockByNumber(blockNumber)
			if err != nil {
				return 0, err
			}
			if canonical != nil && canonical.Hash() == blk.Hash() {
				pt := bc.GetTd(blk.Hash(), blockNumber)
				if pt == nil {
					log.Warn("Missing td for canonical block, skipping sidechain processing", "hash", blk.Hash(), "number", blk.Number64())
					return 0, nil
				}
				externTd = *pt
				continue
			}
			deferredSibling := false
			if h, ok := blk.Header().(*block.Header); ok && bc.chainConfig != nil && bc.chainConfig.IsDeferredExecution(h.Time) {
				deferredSibling = true // siblings carry the same parent root by construction
			}
			if canonical != nil && !deferredSibling && canonical.StateRoot() == blk.StateRoot() {
				log.Warn("Sidechain ghost-state mismatch detected", "number", blk.Number64(), "sideroot", blk.StateRoot(), "canonroot", canonical.StateRoot())
				return it.index, errors.New("sidechain ghost-state mismatch")
			}
		}
		if externTd.Cmp(uint256.NewInt(0)) == 0 {
			if blockNumber.IsZero() {
				return it.index, errors.New("sidechain block has no parent")
			}
			parentTd := bc.GetTd(blk.ParentHash(), uint256.NewInt(0).Sub(blockNumber, uint256.NewInt(1)))
			if parentTd == nil {
				log.Warn("Missing td for parent block, skipping sidechain processing", "parentHash", blk.ParentHash(), "number", blk.Number64())
				return 0, nil
			}
			externTd = *parentTd
		}
		externTd = *externTd.Add(&externTd, blk.Difficulty())

		if !bc.HasBlock(blk.Hash(), blockNumber.Uint64()) {
			start := time.Now()
			if err := bc.writeBlockWithTd(blk, externTd.Clone()); err != nil {
				return it.index, err
			}
			log.Debug("Stored sidechain block", "number", blk.Number64(), "hash", blk.Hash(),
				"diff", blk.Difficulty(), "elapsed", time.Since(start).Seconds(),
				"txs", len(blk.Transactions()), "gas", blk.GasUsed(), "root", blk.StateRoot())
		} else {
			bc.tdCache.Add(blk.Hash(), externTd.Clone())
		}
		lastBlock = blk
	}

	reorg, err := bc.forker.ReorgNeeded(current.Header(), lastBlock.Header())
	if err != nil {
		return it.index, err
	}
	if !reorg {
		localTd := bc.GetTd(current.Hash(), currentNumber)
		log.Info("Sidechain written to disk", "start", it.first().Number64(), "end", it.previous().Number64(), "sidetd", externTd, "localtd", localTd)
		return it.index, err
	}

	var (
		hashes  []types.Hash
		numbers []uint64
	)
	parent := it.previous()
	for parent != nil {
		parentHeader, err := requireConcreteHeader(parent, "unexpected parent header type")
		if err != nil {
			return it.index, err
		}
		parentNumber, err := requireHeaderNumber(parent, "parent header number unavailable")
		if err != nil {
			return it.index, err
		}
		if bc.HasState(parent.StateRoot()) {
			break
		}
		hashes = append(hashes, parent.Hash())
		numbers = append(numbers, parentNumber.Uint64())
		if parentNumber.IsZero() {
			parent = nil
			break
		}
		parent = bc.GetHeader(parentHeader.ParentHash, uint256.NewInt(0).Sub(parentNumber, uint256.NewInt(1)))
	}
	if parent == nil {
		// Semantic sentinel, not a bare error: the side chain's ancestry walks
		// off blocks we don't hold (e.g. a committed same-height sibling whose
		// direct push we missed). The gossip/push handlers future-queue on
		// unknown-ancestor and actively fetch the missing parent by hash;
		// a bare error would mark the block BAD and drop it permanently.
		return it.index, consensus.ErrUnknownAncestor
	}

	var blocks []block.IBlock
	for i := len(hashes) - 1; i >= 0; i-- {
		b := bc.GetBlock(hashes[i], numbers[i])
		blocks = append(blocks, b)

		if len(blocks) >= 2048 {
			log.Info("Importing heavy sidechain segment", "blocks", len(blocks), "start", blocks[0].Number64(), "end", b.Number64())
			if _, err := bc.insertChain(blocks, authorizedSwitch); err != nil {
				return 0, err
			}
			blocks = blocks[:0]
			if bc.insertStopped() {
				log.Debug("Abort during blocks processing")
				return 0, nil
			}
		}
	}
	if len(blocks) > 0 {
		log.Info("Importing sidechain segment", "start", blocks[0].Number64(), "end", blocks[len(blocks)-1].Number64())
		return bc.insertChain(blocks, authorizedSwitch)
	}
	return 0, nil
}

// =============================================================================
// Ancestor Recovery
// =============================================================================

func (bc *BlockChain) recoverAncestors(blk block.IBlock, authorizedSwitch bool) (types.Hash, error) {
	var (
		hashes  []types.Hash
		numbers []uint256.Int
		parent  = blk
	)
	for parent != nil {
		parentNumber, err := requireBlockNumber(parent, "ancestor block number unavailable")
		if err != nil {
			return types.Hash{}, err
		}
		if bc.HasState(parent.Hash()) {
			break
		}
		hashes = append(hashes, parent.Hash())
		numbers = append(numbers, *parentNumber)
		if parentNumber.IsZero() {
			break
		}
		parent = bc.GetBlock(parent.ParentHash(), parentNumber.Uint64()-1)
	}
	if parent == nil {
		// See insertSideChain: unknown-ancestor semantics so callers can
		// future-queue + fetch instead of marking the block bad.
		return types.Hash{}, consensus.ErrUnknownAncestor
	}
	for i := len(hashes) - 1; i >= 0; i-- {
		var b block.IBlock
		if i == 0 {
			b = blk
		} else {
			b = bc.GetBlock(hashes[i], numbers[i].Uint64())
		}
		if _, err := bc.insertChain([]block.IBlock{b}, authorizedSwitch); err != nil {
			return b.ParentHash(), err
		}
	}
	return blk.Hash(), nil
}

// =============================================================================
// Reorg
// =============================================================================

// reorg reconstructs the canonical chain when a fork is detected.
// Instrumented with ReorgAudit for observability.
func (bc *BlockChain) reorg(tx kv.RwTx, oldBlock, newBlock block.IBlock) error {
	audit := GetReorgAudit()
	auditEvent := audit.StartReorg(oldBlock, newBlock)

	var (
		newChain    block.Blocks
		oldChain    block.Blocks
		commonBlock block.IBlock
		deletedTxs  []types.Hash
		addedTxs    []types.Hash
	)
	defer func() {
		audit.EndReorg(auditEvent, commonBlock, oldChain, newChain, len(deletedTxs), len(addedTxs), nil)
	}()

	if oldBlock == nil {
		return errors.New("invalid old chain")
	}
	if newBlock == nil {
		return errors.New("invalid new chain")
	}
	// No-op reorg: old and new head are the same block. The common-ancestor walk
	// would match on its first iteration, leaving both chains empty and tripping
	// the "Impossible reorg" ERROR below — a false alarm that also spins when an
	// applied≠canonical node repeatedly asks to align onto its own canonical head.
	// Nothing to reorg; return quietly (at debug) instead of erroring.
	if oldBlock.Hash() == newBlock.Hash() {
		log.Debug("reorg no-op: old and new head are identical",
			"number", newBlock.Number64(), "hash", newBlock.Hash())
		return nil
	}
	oldNumber, err := requireBlockNumber(oldBlock, "old block number unavailable")
	if err != nil {
		return err
	}
	newNumber, err := requireBlockNumber(newBlock, "new block number unavailable")
	if err != nil {
		return err
	}

	// Reduce the longer chain to match the shorter one
	if oldNumber.Uint64() > newNumber.Uint64() {
		for oldBlock != nil && oldNumber.Uint64() != newNumber.Uint64() {
			oldChain = append(oldChain, oldBlock)
			for _, tx := range oldBlock.Transactions() {
				deletedTxs = append(deletedTxs, tx.Hash())
			}
			if oldNumber.IsZero() {
				break
			}
			oldBlock = bc.GetBlock(oldBlock.ParentHash(), oldNumber.Uint64()-1)
			if oldBlock != nil {
				oldNumber, err = requireBlockNumber(oldBlock, "old block number unavailable")
				if err != nil {
					return err
				}
			}
		}
	} else {
		for newBlock != nil && newNumber.Uint64() != oldNumber.Uint64() {
			newChain = append(newChain, newBlock)
			if newNumber.IsZero() {
				break
			}
			newBlock = bc.GetBlock(newBlock.ParentHash(), newNumber.Uint64()-1)
			if newBlock != nil {
				newNumber, err = requireBlockNumber(newBlock, "new block number unavailable")
				if err != nil {
					return err
				}
			}
		}
	}
	if oldBlock == nil {
		return errors.New("invalid old chain")
	}
	if newBlock == nil {
		return errors.New("invalid new chain")
	}

	var useExternalTx bool
	if tx == nil {
		tx, err = bc.ChainDB.BeginRw(bc.ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback()
	} else {
		useExternalTx = true
	}

	// Walk back both sides to find the common ancestor
	for {
		if oldBlock.Hash() == newBlock.Hash() {
			commonBlock = oldBlock
			break
		}
		oldChain = append(oldChain, oldBlock)
		for _, t := range oldBlock.Transactions() {
			deletedTxs = append(deletedTxs, t.Hash())
		}
		newChain = append(newChain, newBlock)

		oldNumber, err = requireBlockNumber(oldBlock, "old block number unavailable")
		if err != nil {
			return err
		}
		newNumber, err = requireBlockNumber(newBlock, "new block number unavailable")
		if err != nil {
			return err
		}
		if oldNumber.IsZero() || newNumber.IsZero() {
			return errors.New("reached genesis without finding common ancestor")
		}
		oldBlock = rawdb.ReadBlock(tx, oldBlock.ParentHash(), oldNumber.Uint64()-1)
		if oldBlock == nil {
			return errors.New("invalid old chain")
		}
		newBlock = rawdb.ReadBlock(tx, newBlock.ParentHash(), newNumber.Uint64()-1)
		if newBlock == nil {
			return errors.New("invalid new chain")
		}
	}

	// Log the reorg
	if len(oldChain) > 0 && len(newChain) > 0 {
		logFn := log.Info
		msg := "Chain reorg detected"
		if len(oldChain) > 63 {
			msg = "Large chain reorg detected"
			logFn = log.Warn
		}
		logFn(msg, "number", commonBlock.Number64(), "hash", commonBlock.Hash(),
			"drop", len(oldChain), "dropfrom", oldChain[0].Hash(), "add", len(newChain), "addfrom", newChain[0].Hash())
	} else if len(newChain) > 0 {
		log.Info("Extend chain", "add", len(newChain), "number", newChain[0].Number64(), "hash", newChain[0].Hash())
	} else {
		log.Error("Impossible reorg, please file an issue", "oldnum", oldBlock.Number64(), "oldhash", oldBlock.Hash(), "oldblocks", len(oldChain), "newnum", newBlock.Number64(), "newhash", newBlock.Hash(), "newblocks", len(newChain))
	}

	// Insert new chain blocks (except head) in proper order
	for i := len(newChain) - 1; i >= 1; i-- {
		blockNumber, numberErr := requireBlockNumber(newChain[i], "new chain block number unavailable")
		if numberErr != nil {
			return numberErr
		}
		if err := bc.writeHeadBlock(tx, newChain[i]); err != nil {
			return fmt.Errorf("failed to write head block during reorg at %d: %w", blockNumber.Uint64(), err)
		}
		for _, t := range newChain[i].Transactions() {
			addedTxs = append(addedTxs, t.Hash())
		}
	}

	// Clean up stale tx indexes
	for _, t := range types.HashDifference(deletedTxs, addedTxs) {
		rawdb.DeleteTxLookupEntry(tx, t)
	}

	// Delete stale canonical hash markers
	commonNumber, err := requireBlockNumber(commonBlock, "common block number unavailable")
	if err != nil {
		return err
	}
	number := commonNumber.Uint64()
	if len(newChain) > 1 {
		newChainNumber, numberErr := requireBlockNumber(newChain[1], "new chain block number unavailable")
		if numberErr != nil {
			return numberErr
		}
		number = newChainNumber.Uint64()
	}
	for i := number + 1; ; i++ {
		hash, _ := rawdb.ReadCanonicalHash(tx, i)
		if hash == (types.Hash{}) {
			break
		}
		rawdb.TruncateCanonicalHash(tx, i, false)
	}

	if !useExternalTx {
		if err = tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// isUnknownAncestorErr reports whether err signals a missing parent, across the
// several independent "unknown ancestor" errors defined in different packages
// (internal.ErrUnknownAncestor, consensus.ErrUnknownAncestor, consensus/misc,
// plus bare errors.New in apoa/apos). A child that arrives before its parent
// must be future-queued, not reported as a bad block. Matching only
// internal.ErrUnknownAncestor let the consensus-package sentinel returned by
// hotstuff VerifyHeader fall through to reportBlock, spinning a joining node on
// BAD BLOCK while it waited for the gap to fill.
func isUnknownAncestorErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrUnknownAncestor) || errors.Is(err, consensus.ErrUnknownAncestor) {
		return true
	}
	return strings.Contains(err.Error(), "unknown ancestor")
}

// reportBlock logs a bad block error.
func (bc *BlockChain) reportBlock(blk block.IBlock, receipts []*block.Receipt, err error) {
	bc.markBadSibling(blk)
	var receiptString string
	for i, receipt := range receipts {
		receiptString += fmt.Sprintf("\t %d: cumulative: %v gas: %v contract: %v status: %v tx: %v logs: %v bloom: %x state: %x\n",
			i, receipt.CumulativeGasUsed, receipt.GasUsed, receipt.ContractAddress.String(),
			receipt.Status, receipt.TxHash.String(), "Logs", receipt.GetBloom(), receipt.PostState)
	}
	log.Error(fmt.Sprintf(`
########## BAD BLOCK #########

Number: %v
Hash: %#x
%v

Error: %v
##############################
`, blk.Number64().Hex(), blk.Hash(), receiptString, err))
}

// markBadSibling persists a validation failure so this node's leader never
// converges on the stored block again (LowestSiblingAtHeight, and the miner's
// deterministic-rebuild short circuit). Written from its own transaction on
// another goroutine: reportBlock runs inside the import's read transaction.
// The mark is advisory for PROPOSING only -- import never consults it, so a
// transient local failure cannot make this node refuse the committed chain.
func (bc *BlockChain) markBadSibling(blk block.IBlock) {
	if blk == nil {
		return
	}
	hash, number := blk.Hash(), blk.Number64().Uint64()
	bc.badSiblingsMu.Lock()
	if bc.badSiblings == nil {
		bc.badSiblings = make(map[types.Hash]struct{})
	}
	bc.badSiblings[hash] = struct{}{}
	bc.badSiblingsMu.Unlock()
	go func() {
		if err := bc.ChainDB.Update(bc.ctx, func(tx kv.RwTx) error {
			return rawdb.WriteBadHeaderMark(tx, hash, number)
		}); err != nil {
			log.Warn("bad-sibling mark not persisted", "hash", hash.Hex()[:12], "number", number, "err", err)
		}
	}()
}

// BadSibling reports whether this node recorded a validation failure for hash
// (in memory this process, or persisted by an earlier one).
func (bc *BlockChain) BadSibling(hash types.Hash) bool {
	bc.badSiblingsMu.RLock()
	_, ok := bc.badSiblings[hash]
	bc.badSiblingsMu.RUnlock()
	if ok {
		return true
	}
	_ = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		ok = rawdb.IsBadHeaderMarked(tx, hash)
		return nil
	})
	return ok
}

// tryZKFastPath attempts to verify the block's ZK proof. Returns true if
// the proof is valid and EVM re-execution can be skipped.
// unwindForReimport reverts the applied world state to just before block n
// when a block at height >= n has already been applied — the HotStuff
// same-height sibling switch (a view-change re-proposal arriving after a
// competing candidate was speculatively imported). Without this, the sibling
// re-executes on DIRTY state: PlainState keys the loser touched keep its
// values, and the append-order-dependent QMDB tree appends at shifted slots,
// forking its root permanently vs nodes that only ever applied the winner.
//
// Detection is the QMDB undo record itself: every applied block writes one
// (blockchain_write.go), so undo rows at heights >= n mean applied state that
// must be cleanly reverted first. Per reverted height h (newest→oldest):
// QMDB tree via RevertBlock (undo), PlainState via the block's changeset
// pre-values, and the by-number derived rows (receipts/logs truncate, CE,
// the undo row itself). History-index rows are left (inflation only, no
// correctness impact — tracked in the status doc). Forward-path cost: one
// missing-key read of undo[n].
//
// NOTE: the in-memory QMDB tree mutates inside the tx; if the tx later fails
// to commit, tree and disk disagree until restart (LoadFrom rebuilds from
// disk). The error is propagated, so the node does not continue on the
// mismatched state.
// AlignAppliedBranch makes the applied world state be the post-state of
// parentHash (at height childNum-1), reverting any locally-applied uncommitted
// sibling branch first — the precondition for building/executing a block on
// the consensus-mandated parent (HotStuff HighQC block) rather than the local
// head. No-op when already aligned; ErrUnknownAncestor when the parent itself
// was never applied and must import first.
func (bc *BlockChain) AlignAppliedBranch(childNum uint64, parentHash types.Hash) error {
	// Miner alignment races ordinary block import. Both paths can peel or
	// unwind the live QMDB tree, whose in-memory mutations are not covered by
	// the MDBX transaction. Serialize the whole operation with InsertChain and
	// WriteBlockWithState so a leader cannot consume an import's in-flight undo.
	//
	// S11: bc.lock is exactly the mutex a leader build shares with import/
	// write, so time the wait for it when diagnosing a build stall
	// (docs/QS_BLOCK_TIME_BUDGET.md 6by). Off by default -- no timing calls.
	if buildStallDiagEnabled {
		t0 := time.Now()
		bc.lock.Lock()
		bc.buildStallLockWaitNs.Add(int64(time.Since(t0)))
	} else {
		bc.lock.Lock()
	}
	defer bc.lock.Unlock()
	return bc.unwindForReimport(childNum, parentHash, true)
}

// revertUncommittedQMDBAppends peels a FAILED block's appends off the live
// QMDB tree. Execution mutates the tree (ComputeRoot appends) inside a tx that
// then rolls back on validation failure — but the tree itself is not
// transactional, and the block's undo row is only persisted by
// writeBlockWithState, so those appends could never be unwound later: every
// subsequent block would append at shifted slots and the node's roots would
// silently diverge from the cluster until a restart reload. The undo record
// captured by that very ComputeRoot is still in RAM — apply it (memory-only:
// nothing of the block ever reached disk). TakeUndo doubles as the "did
// execution reach ComputeRoot" test: it is cleared by every successful
// writeBlockWithState and by this function, so a non-nil record here always
// belongs to the failed block.
// PeelDanglingQMDBAppends implements common.IBlockChain: revert appends a
// discarded miner candidate left on the live tree (see
// revertUncommittedQMDBAppends — same mechanism, caller-facing entry).
func (bc *BlockChain) PeelDanglingQMDBAppends() {
	bc.revertUncommittedQMDBAppends(0)
}

// ensureQMDBTreeAtParent enforces the pre-execution invariant that the live
// QMDB tree's root equals the incoming block's PARENT header root — i.e. the
// world state actually is the state the block builds on. On a mismatch it
// realigns the applied marker to the height whose header root the tree DOES
// match (walking the parent lineage down through the undo window), so the
// regular catch-up/future-queue machinery replays forward from the tree's
// true position instead of executing on a wrong base. Returns nil when
// aligned (or QMDB inactive / parent unknown — later checks own those).
func (bc *BlockChain) ensureQMDBTreeAtParent(blk block.IBlock) error {
	if !bc.qmdbEnabled || bc.qmdbRootComputer == nil {
		return nil
	}
	parent, err := bc.GetHeaderByHash(blk.ParentHash())
	if err != nil || parent == nil {
		return nil // unknown ancestor is handled by the normal import path
	}
	pHdr, ok := parent.(*block.Header)
	if !ok {
		return nil
	}
	treeRoot := bc.qmdbRootComputer.Root()
	// A header's Root is the state after that block before the deferred
	// execution fork and the PARENT's after it; the tree is compared with
	// each header's EXECUTED root.
	execRootOf := func(h *block.Header) (types.Hash, bool) {
		if bc.chainConfig == nil || !bc.chainConfig.IsDeferredExecution(h.Time) || h.Number.Uint64() == 0 {
			return h.Root, true
		}
		var r rawdb.ExecutedResult
		var found bool
		_ = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
			var err error
			r, found, err = rawdb.ReadExecutedResult(tx, h.Hash())
			return err
		})
		return r.Root, found
	}
	if pr, ok := execRootOf(pHdr); ok && treeRoot == pr {
		return nil
	}
	// Out-of-order arrival, not a discontinuity: the applied state simply has
	// not reached the parent yet (block N+1 gossiped before N imported). The
	// regular future-queue/catch-up path owns this — stay silent.
	if err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		if an, _, ok, aerr := rawdb.ReadQMDBApplied(tx); aerr == nil && ok && an < pHdr.Number.Uint64() {
			return errQMDBBehindParent
		}
		return nil
	}); err != nil {
		return err
	}
	// Walk down from the parent through the undo window looking for the
	// header whose root the tree matches, then roll the OTHER two states back
	// to it. A marker-only realign proved insufficient live: PlainState kept
	// the blocks the tree had lost, catch-up re-executed them on that phantom
	// world state, and the node built nonce-stale blocks the whole network
	// rejected. The realign is now three-state atomic — PlainState unwound
	// block-by-block from its changeset pre-values down to the tree's height,
	// per-block bookkeeping consumed, marker moved — in one transaction, so a
	// failure leaves everything exactly as it was.
	cur := pHdr
	for depth := 0; depth < 256 && cur != nil; depth++ {
		if cr, ok := execRootOf(cur); ok && treeRoot == cr {
			target, targetHash := cur.Number.Uint64(), cur.Hash()
			if werr := bc.ChainDB.Update(bc.ctx, func(tx kv.RwTx) error {
				return realignAppliedToTree(tx, target, targetHash, bc.qmdbHistoryRequested)
			}); werr != nil {
				return fmt.Errorf("tree at %d/%x but three-state realign failed: %w", target, targetHash[:8], werr)
			}
			bc.clearReadThroughCache()
			return fmt.Errorf("tree root %x matches header %d, not the incoming parent %d — PlainState and marker realigned to the tree",
				treeRoot[:8], target, pHdr.Number.Uint64())
		}
		p, perr := bc.GetHeaderByHash(cur.ParentHash)
		if perr != nil || p == nil {
			break
		}
		cur, _ = p.(*block.Header)
	}
	return fmt.Errorf("tree root %x matches no header within the undo window below parent %d/%x",
		treeRoot[:8], pHdr.Number.Uint64(), pHdr.Root[:8])
}

// qmdbRealignMaxDepth caps how many blocks a discontinuity realign may roll
// back. It mirrors (with slack) the 256-block undo/lineage window: a span
// beyond it means the changesets needed for a faithful PlainState rewind may
// already be consumed, and a partial heal is worse than staying wedged behind
// the root/nonce verification walls.
const qmdbRealignMaxDepth = conf.QMDBRealignMaxDepth // full-mode pruning keeps changesets at least this deep

// realignAppliedToTree rolls PlainState and the applied marker back to
// `target` — the height whose header root the live QMDB tree ALREADY holds —
// restoring the tree/PlainState/marker three-state invariant. The tree itself
// is never touched: it is the reference the other two are aligned to.
//
// PlainState's true height is taken from the changeset head, not the marker:
// writeBlockWithState persists PlainState, its changesets and the marker in
// one transaction, so the highest changeset block number IS the last block
// PlainState absorbed — even when an earlier marker-only realign already
// moved the marker away (the half-healed shape observed live on node4).
// Everything above target is unwound via the changeset pre-values and its
// per-block bookkeeping (undo record, consensus evidence, receipts) consumed;
// the re-imported blocks rewrite all of it.
func realignAppliedToTree(tx kv.RwTx, target uint64, targetHash types.Hash, history bool) error {
	from, err := highestChangesetBlock(tx)
	if err != nil {
		return err
	}
	if from > target {
		if from-target > qmdbRealignMaxDepth {
			return fmt.Errorf("refusing to realign %d blocks (PlainState at %d, tree at %d): beyond the changeset window", from-target, from, target)
		}
		for h := from; h > target; h-- {
			if err := commitment.UnwindPlainStateBlock(tx, h); err != nil {
				return fmt.Errorf("plain-state unwind of block %d: %w", h, err)
			}
			if history {
				undo, err := readQMDBUndo(tx, h)
				if err != nil {
					return err
				}
				if err := unjournalQMDBBlock(tx, true, h, undo); err != nil {
					return err
				}
			}
			key := modules.EncodeBlockNumber(h)
			if err := tx.Delete(modules.QMDBUndoWindow, key); err != nil {
				return err
			}
			if err := tx.Delete(modules.ConsensusEvidence, key); err != nil {
				return err
			}
		}
		if err := rawdb.TruncateReceipts(tx, target+1); err != nil {
			return fmt.Errorf("truncate receipts from %d: %w", target+1, err)
		}
	}
	return rawdb.WriteQMDBApplied(tx, target, targetHash)
}

// highestChangesetBlock returns the highest block number present in the
// account/storage changesets — PlainState's true height (see
// realignAppliedToTree). 0 when both tables are empty.
func highestChangesetBlock(tx kv.Tx) (uint64, error) {
	var last uint64
	tables := []string{modules.AccountChangeSet, modules.StorageChangeSet}
	if changeset.Packed() {
		tables[0] = modules.AccountChangePacks
	}
	for _, table := range tables {
		c, err := tx.Cursor(table)
		if err != nil {
			return 0, err
		}
		k, _, err := c.Last()
		c.Close()
		if err != nil {
			return 0, err
		}
		if len(k) >= 8 {
			if n := binary.BigEndian.Uint64(k[:8]); n > last {
				last = n
			}
		}
	}
	// Blocks imported with deferred catch-up history hold their changesets
	// in ChangeSetStaged until the backfill restores them.
	if _, to, ok, err := changeset.StagedRange(tx); err != nil {
		return 0, err
	} else if ok && to > last {
		last = to
	}
	return last, nil
}

// clearReadThroughCache invalidates the layered read-through cache after a
// direct PlainState mutation that bypassed the normal import path.
func (bc *BlockChain) clearReadThroughCache() {
	if cache := layered.ExtractCache(bc.ChainDB); cache != nil {
		cache.Clear()
	}
}

// appliedHeadNumber reports the QMDB applied marker's block number.
func (bc *BlockChain) appliedHeadNumber() (uint64, bool) {
	var num uint64
	var have bool
	_ = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		an, _, ok, err := rawdb.ReadQMDBApplied(tx)
		if err == nil && ok {
			num, have = an, true
		}
		return nil
	})
	return num, have
}

func (bc *BlockChain) AppliedHeadIsExactly(hash types.Hash, number uint64) bool {
	at := false
	_ = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		an, ah, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil || !ok {
			return nil
		}
		at = an == number && types.Hash(ah) == hash
		return nil
	})
	return at
}

// HasAppliedBlock reports whether the block's state has actually been
// EXECUTED onto the world state — it sits on the applied-marker lineage —
// as opposed to merely having its body stored, future-queued, or named by a
// proposal. This is the evidence level consensus voting needs: an import-
// gated vote certified by body presence let a quorum commit a block whose
// state no honest node could ever reach (observed live: a forked leader's
// block was "already imported" on six nodes that had only stored it, got its
// QC, and wedged the whole network's committed head on an inexecutable
// block). Canonical membership is deliberately insufficient: commit can
// rewrite canonical rows before a lagging QMDB state has switched off a losing
// speculative branch. QMDB chains require an applied marker; only non-QMDB
// chains and E=1 light followers retain the stored-header fallback. A light
// follower (N42_E1_SOURCE, bench only) never executes and never writes a
// marker: it stores each block with the executor's result, so a stored header
// is its only, and sufficient, evidence. Without the fallback every commit on
// a follower reads as unexecuted and fires a catch-up range fetch.
func (bc *BlockChain) HasAppliedBlock(hash types.Hash, number uint64) bool {
	applied := false
	_ = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		an, ah, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil {
			return nil
		}
		if !ok {
			applied = (!bc.qmdbEnabled || bc.E1Light()) && rawdb.ReadHeader(tx, hash, number) != nil
			return nil
		}
		if number > an {
			return nil // above the applied head — cannot have been executed
		}
		// The applied marker's lineage is the only execution evidence. Do not
		// trust the canonical table here: CommitToCanonical may already name a
		// winning sibling while QMDB still sits on a losing speculative branch.
		// Walk only the recent undo window; consensus proposals and catch-up
		// branch switches are necessarily within it.
		cur, curN := ah, an
		for curN > number && an-curN < 256 {
			hdr := rawdb.ReadHeader(tx, cur, curN)
			if hdr == nil || hdr.Number == nil || hdr.Number.BitLen() > 64 || hdr.Number.Uint64() != curN || hdr.Hash() != cur {
				return nil
			}
			cur = hdr.ParentHash
			curN--
		}
		applied = curN == number && cur == hash
		return nil
	})
	return applied
}

func (bc *BlockChain) revertUncommittedQMDBAppends(blockNum uint64) {
	if !bc.qmdbEnabled || bc.qmdbRootComputer == nil {
		return
	}
	// A write in flight first: its block is not this one's to peel, and a
	// failed one reloads the tree (which drops these appends too).
	if err := bc.joinLagWrite(); err != nil {
		log.Warn("peel: the write in flight failed; tree reloaded from the store", "err", err)
	}
	// Idempotent with the writeBlockWithState failure path: make sure the
	// staged flush is discarded before the peel — ApplyUndo prunes revived
	// slots out of deadFlushed and must see the re-queued reclaim list.
	bc.qmdbRootComputer.AbortFlushed()
	undo := bc.qmdbRootComputer.TakeUndo()
	if undo == nil {
		return // failed before ComputeRoot — nothing was appended
	}
	err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		// The tree's cold getter still points at the rolled-back execution
		// tx; the boundary-twig reconstruction inside ApplyUndo may fault
		// leaves through it. Re-point at a live tx for the duration.
		bc.qmdbRootComputer.SetCold(tx)
		defer bc.qmdbRootComputer.SetCold(nil)
		return bc.qmdbRootComputer.ApplyUndo(undo)
	})
	if err == nil {
		log.Debug("peeled failed block's appends off the QMDB tree", "number", blockNum)
		return
	}
	log.Warn("failed to peel failed block's QMDB appends; reloading tree from disk",
		"number", blockNum, "err", err)
	if rerr := bc.ChainDB.Update(bc.ctx, func(tx kv.RwTx) error {
		bc.qmdbRootComputer.SetCold(tx)
		defer bc.qmdbRootComputer.SetCold(nil)
		return bc.qmdbRootComputer.LoadFrom(tx)
	}); rerr != nil {
		log.Error("qmdb tree reload after failed block FAILED — state may diverge", "err", rerr)
	}
}

func (bc *BlockChain) unwindForReimport(n uint64, parentHash types.Hash, authorizedSwitch bool) error {
	if !bc.qmdbEnabled || bc.qmdbRootComputer == nil || n == 0 {
		return nil
	}
	if err := bc.joinLagWrite(); err != nil {
		return err
	}
	// The revert chain must start from the tree the applied marker describes.
	// A dangling candidate's appends (a leader whose sealed block lost the
	// view before this switch arrived) sit between the live tree head and the
	// marker's first undo record; reverting over them either wedges (the undo
	// no longer matches the tree head) or leaves a stale lastUndo behind that
	// the NEXT import's peel replays against the rewound tree — observed live
	// as "undo record is ahead of this tree" followed by a disk reload whose
	// root matched no header in the undo window. Peel before unwinding.
	bc.PeelDanglingQMDBAppends()
	// Plain forward import (the incoming block extends the applied head, the
	// common case of every catch-up and follower import): decide it in a
	// read-only transaction. The write transaction below would change nothing
	// on this path, but under the default durable sync mode each one still
	// costs a write-lock round and a commit with fsync (~2.5 ms a block on a
	// from-genesis catch-up). The answer is the one unwindForReimportTx
	// would give at its top, read from the same committed state.
	if fwd, ferr := bc.forwardImportNoop(n, parentHash); ferr == nil && fwd {
		bc.qmdbRootComputer.CommitFlushed()
		return nil
	}
	mutated := false
	var reverted []types.Hash
	err := bc.unwindForReimportTx(n, parentHash, authorizedSwitch, &mutated, &reverted)
	// The speculative computer is NOT voided here any more (359e1f89 did,
	// and ea76069e narrowed it to this path): the post-switch bad roots
	// were builds on a persisted-but-unapplied sibling, fixed by waiting
	// for the applied marker (580d2f32), and the void's full rebuild takes
	// 10-23 s at 13.9M blocks -- long enough to time out the view, whose
	// stale seal then causes the next switch (35o A1: four blocks in a
	// 400 s decay). voidMinerRootTrust stays for an operator/debug path.
	if err != nil && !mutated {
		// Pre-check rejections (finality floor, lineage mismatch → future
		// queue, unauthorized passive switch) fail BEFORE any tree mutation:
		// nothing to restore, and reloading the whole tree for each of them
		// turned routine catch-up traffic into a stream of expensive reloads
		// (observed: 34-54 "failed unwind" reloads per replay, most benign).
		return err
	}
	if err != nil {
		// A multi-block unwind that fails MIDWAY leaves the in-memory QMDB
		// tree holding reverts the rolled-back transaction discarded: block N
		// reverted in memory AND in the tx, block N-1's revert failed, the tx
		// rolled back (disk keeps N applied) — but the memory tree already
		// dropped N. The node then keeps running on the diverged tree and the
		// next FlushTo writes the divergence to disk permanently. Observed
		// live: three nodes whose tree roots matched NO nearby header after a
		// degraded-mesh period of repeated sibling switches, wedged with
		// nonce errors. Reload the tree from disk to restore the invariant —
		// the inline version of the "until restart" the old comment settled
		// for.
		// Use an Update (not a View): the MDBX write lock serializes this
		// reload against any concurrent unwind's tree mutations. And refresh
		// the tree's cold getter FIRST — LoadFrom faults some leaves through
		// the getter the tree already holds, which at this point is a
		// long-dead read transaction from the previous block's execution
		// (observed live: reload panicked on a nil mdbx txn and killed six
		// nodes).
		if rerr := bc.ChainDB.Update(bc.ctx, func(tx kv.RwTx) error {
			bc.qmdbRootComputer.SetCold(tx)
			lerr := bc.qmdbRootComputer.LoadFrom(tx)
			// The tx dies when this callback returns; detach so nothing
			// faults through it before the next block re-points the getter.
			bc.qmdbRootComputer.SetCold(nil)
			return lerr
		}); rerr != nil {
			log.Error("qmdb tree reload after failed unwind FAILED — state may diverge", "err", rerr)
		} else {
			log.Warn("qmdb tree reloaded from disk after failed unwind", "unwindErr", err)
		}
	}
	if err == nil {
		// The unwind's per-block RevertBlock flushed the rewound layout through
		// the now-committed tx and staged its dead-row reclaims; adopt them so a
		// later block's AbortFlushed can't re-queue deletes that are already
		// durable. (A mutated failure took the reload branch above, which resets
		// the staged state; a pre-mutation reject staged nothing.)
		bc.qmdbRootComputer.CommitFlushed()
		// The unwind is durable: tell consensus which applied blocks it
		// reverted, so their import marks no longer stand in for a durable
		// execution (AM35).
		if len(reverted) > 0 && bc.unwoundHook != nil {
			bc.unwoundHook(reverted)
		}
	}
	return err
}

// forwardImportNoop reports, from a read-only transaction, whether
// unwindForReimportTx would return at its top without touching anything for
// block n on parentHash (see appliedHeadForUnwind).
func (bc *BlockChain) forwardImportNoop(n uint64, parentHash types.Hash) (noop bool, err error) {
	err = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		_, _, noop, err = appliedHeadForUnwind(tx, n, parentHash)
		return err
	})
	return noop, err
}

// appliedHeadForUnwind reads the applied head (the QMDB applied marker, or
// the stored head on fresh replay data) and reports whether block n on
// parentHash needs no unwind: it extends the applied head (plain forward
// import), its parent's state is not applied yet (ValidateBody / the future
// queue handle it), or nothing is stored.
func appliedHeadForUnwind(tx kv.Getter, n uint64, parentHash types.Hash) (appliedNum uint64, appliedHash types.Hash, noop bool, err error) {
	appliedNum, appliedHash, ok, err := rawdb.ReadQMDBApplied(tx)
	if err != nil {
		return 0, types.Hash{}, false, err
	}
	if !ok {
		// Fresh replay data: the applied chain is the stored head.
		hn := rawdb.ReadCurrentBlockNumber(tx)
		if hn == nil {
			return 0, types.Hash{}, true, nil
		}
		appliedNum = *hn
		ch, cerr := rawdb.ReadCanonicalHash(tx, appliedNum)
		if cerr != nil {
			return 0, types.Hash{}, false, cerr
		}
		appliedHash = ch
	}
	if appliedNum == n-1 && appliedHash == parentHash {
		return appliedNum, appliedHash, true, nil // plain forward import — the incoming block extends the applied head
	}
	if appliedNum < n-1 {
		return appliedNum, appliedHash, true, nil // parent's state not applied yet — ValidateBody/future-queue handles it
	}
	return appliedNum, appliedHash, false, nil
}

// unwindForReimportTx reverts the applied blocks above n-1 in one write
// transaction. reverted receives their hashes (head first); it is valid only
// when the call returns nil, i.e. once the transaction has committed.
func (bc *BlockChain) unwindForReimportTx(n uint64, parentHash types.Hash, authorizedSwitch bool, mutated *bool, reverted *[]types.Hash) error {
	return bc.ChainDB.Update(bc.ctx, func(tx kv.RwTx) error {
		*reverted = (*reverted)[:0]
		appliedNum, appliedHash, noop, err := appliedHeadForUnwind(tx, n, parentHash)
		if err != nil || noop {
			return err
		}
		// Committed-BLOCK floor (HotStuff-2: only the 2-chain-committed block is
		// final): a block ON the committed chain must never be reverted.
		// Finality evidence is the HotStuffCommittedHead marker — written
		// EXCLUSIVELY by CommitToCanonical, not HeadBlockHash (legacy
		// import-time writers stamped losing siblings into HeadBlockHash and
		// froze such nodes forever). Crucially the floor protects BLOCKS, not
		// HEIGHTS: reverting a losing sibling AT (or below) the committed
		// height, in order to replay the committed block itself, is exactly
		// the recovery path — a height-only check bricked it (observed live:
		// a node whose canonical/marker pointed at the committed 13016802
		// while its applied state sat on a same-height sibling rejected every
		// range with unknown-ancestor; the sibling could never be reverted).
		// The block-identity check runs against the applied lineage AFTER the
		// walk below; here we only resolve the committed height.
		var committedHead uint64
		if ch := rawdb.ReadHotStuffCommittedHead(tx); ch != (types.Hash{}) {
			if hn := rawdb.ReadHeaderNumber(tx, ch); hn != nil {
				committedHead = *hn
			}
		}
		// READ-ONLY pre-check first (no side effects on failure): walk the
		// applied lineage down to height n-1 and require it to BE the incoming
		// block's parent. If it isn't, the parent is a competing sibling this
		// node never applied — it cannot be "unwound into"; it must import
		// first (ErrUnknownAncestor → future-queue), and nothing may be
		// reverted yet (a partial revert with a rolled-back tx would desync the
		// in-memory QMDB tree from disk).
		lineage := make([]types.Hash, 0, appliedNum-(n-1)+1)
		curNum, curHash := appliedNum, appliedHash
		for {
			lineage = append(lineage, curHash)
			if curNum == n-1 {
				break
			}
			hdr := rawdb.ReadHeader(tx, curHash, curNum)
			if hdr == nil {
				return fmt.Errorf("branch switch at %d: applied header %d/%x missing", n, curNum, curHash[:8])
			}
			curNum--
			curHash = hdr.ParentHash
		}
		if curHash != parentHash {
			return fmt.Errorf("branch switch at %d: applied lineage at %d is %x, incoming parent is %x (sibling parent not applied): %w",
				n, n-1, curHash[:8], parentHash[:8], consensus.ErrUnknownAncestor)
		}

		// Committed-BLOCK floor enforcement (see the marker resolution above):
		// none of the applied blocks about to be reverted (heights
		// n..appliedNum, lineage[i] = height appliedNum-i) may sit ON the
		// committed chain — the canonical table is the committed prefix
		// (single writer + truncate), so "at/below the committed height AND
		// canonical" identifies a committed block. Reverting a same-height
		// LOSING sibling is allowed: that is the recovery path.
		for i, h := 0, appliedNum; h >= n; i, h = i+1, h-1 {
			if h > committedHead {
				continue
			}
			ch, cerr := rawdb.ReadCanonicalHash(tx, h)
			if cerr != nil {
				return cerr
			}
			if ch == lineage[i] {
				// Loud, not silent. When this fires for a CONSENSUS-authorized
				// switch (the leader's pre-build align, driven by the persisted
				// LockedQC), the node's consensus state and its applied chain
				// have forked and block production is wedged permanently — the
				// failure that stopped a whole 7-node fleet, visible only as a
				// miner runLoop error. Name the condition and the remedy here,
				// where the condition is actually detected.
				if authorizedSwitch {
					log.Error("CONSENSUS STATE FORKED FROM APPLIED CHAIN: refusing to revert a committed block. "+
						"The consensus-mandated parent is on a branch that would roll back an already-committed "+
						"block, so this node cannot build or import on it and will stop producing. This normally "+
						"means the persisted HotStuff state points at a branch this node never applied. Operator "+
						"action: stop the node and clear the persisted consensus state with "+
						"`go run ./cmd/hotstuff-reset -datadir <datadir>/chaindata -apply` (chain data is untouched).",
						"incoming", n, "incomingParent", fmt.Sprintf("%x", parentHash[:8]),
						"committedHeight", h, "committedBlock", fmt.Sprintf("%x", lineage[i][:8]),
						"appliedHead", appliedNum, "committedHead", committedHead)
				}
				return fmt.Errorf("branch switch at %d rejected: would revert committed block %d/%x: %w",
					n, h, lineage[i][:8], consensus.ErrUnknownAncestor)
			}
		}

		// Only CONSENSUS-DRIVEN imports may revert applied blocks. A passively
		// received block (gossip, direct push, future-queue retry) whose branch
		// requires a revert is a stale sibling candidate from an old view — it
		// carries no new QC and has no authority over the applied head. Letting
		// it switch tugs the network between sibling branches (observed live:
		// a node applied through the CURRENT proposal got reverted 2 deep by a
		// dead same-height candidate, destroying the vote window every round).
		// Authorized callers: the proposal-driven chain-align (fetch-on-miss),
		// the leader's pre-build AlignAppliedBranch, and startup revert — all
		// funnel through InsertChainAuthorized / AlignAppliedBranch.
		if !authorizedSwitch {
			return fmt.Errorf("branch switch at %d requires consensus authority (passive import of a sibling branch): %w",
				n, consensus.ErrUnknownAncestor)
		}

		depth := appliedNum - (n - 1)
		log.Warn("branch switch: unwinding applied blocks to the incoming block's parent",
			"incoming", n, "incomingParent", fmt.Sprintf("%x", parentHash[:8]),
			"appliedHead", appliedNum, "appliedHash", fmt.Sprintf("%x", appliedHash[:8]), "depth", depth)

		// Revert the applied chain head-first down to the parent. Each step
		// needs the applied block's undo record (the window is 256 blocks — a
		// deeper switch is outside HotStuff's view-change reach and is rejected
		// rather than mis-unwound). lineage[i] is the applied hash at height
		// appliedNum-i.
		for i := 0; appliedNum >= n; i++ {
			key := modules.EncodeBlockNumber(appliedNum)
			raw, gerr := tx.GetOne(modules.QMDBUndoWindow, key)
			if gerr != nil {
				return gerr
			}
			if len(raw) == 0 {
				return fmt.Errorf("branch switch at %d: no undo record for applied block %d (beyond the undo window)", n, appliedNum)
			}
			undo, derr := qmdb.UnmarshalBlockUndo(raw)
			if derr != nil {
				return fmt.Errorf("unwind block %d: decode undo: %w", appliedNum, derr)
			}
			if err := bc.qmdbRootComputer.RevertBlock(tx, undo); err != nil {
				// A revert that cannot reconstruct a twig's frozen leaves (stale/
				// missing leaf blob) is a recoverable LOCAL condition, not proof the
				// incoming block is invalid. Tag it so the caller future-queues the
				// block instead of marking it BAD BLOCK — and so a single rogue block
				// can no longer panic-crash the node (the QMDB layer now returns this
				// error rather than panicking). Step 0 of ApplyUndo runs the only
				// fallible reconstruction before mutating, so this first-block failure
				// leaves the in-memory tree untouched; the tx rolls back on return.
				return fmt.Errorf("unwind block %d: qmdb revert: %w: %w", appliedNum, err, errRevertUnavailable)
			}
			// The miner's speculative tree loaded this block from the store;
			// hand it the same undo so its next build peels it too (applied
			// on the build goroutine, never here -- a build may be reading
			// that tree right now).
			bc.queueMinerRewind(undo)
			// The tree is mutated from here on: a failure below this point
			// (or in a LATER iteration) leaves the in-memory tree ahead of
			// the rolled-back transaction — the caller must reload it.
			*mutated = true
			if err := commitment.UnwindPlainStateBlock(tx, appliedNum); err != nil {
				return fmt.Errorf("unwind block %d: plain state: %w", appliedNum, err)
			}
			if err := unjournalQMDBBlock(tx, bc.qmdbHistoryRequested, appliedNum, undo); err != nil {
				return err
			}
			if err := tx.Delete(modules.QMDBUndoWindow, key); err != nil {
				return err
			}
			if err := tx.Delete(modules.ConsensusEvidence, key); err != nil {
				return err
			}
			// lineage[i] passed the committed-block floor above: it is never
			// a committed block.
			*reverted = append(*reverted, lineage[i])
			appliedNum--
			appliedHash = lineage[i+1]
			if err := rawdb.WriteQMDBApplied(tx, appliedNum, appliedHash); err != nil {
				return err
			}
		}
		// Receipts + logs for the reverted range (append-keyed; the re-executed
		// blocks re-append them).
		if err := rawdb.TruncateReceipts(tx, n); err != nil {
			return fmt.Errorf("unwind receipts from %d: %w", n, err)
		}
		// Invalidate any read-through caches that bypassed the unwind.
		if cache := layered.ExtractCache(bc.ChainDB); cache != nil {
			cache.Clear()
		}
		return nil
	})
}

func (bc *BlockChain) tryZKFastPath(blk block.IBlock) bool {
	body := blk.Body()
	if body == nil || len(body.ZKProof()) == 0 {
		return false
	}

	proof, err := zkprover.DecodeProof(body.ZKProof())
	if err != nil {
		log.Debug("Failed to decode ZK proof, falling back to EVM", "block", blk.Number64(), "err", err)
		return false
	}

	if bc.zkVerifier == nil {
		return false
	}
	if !bc.zkVerifier.CryptographicReady() {
		log.Debug("ZK verifier is in side-check mode; skipping ZK fast path", "block", blk.Number64())
		return false
	}
	if err := bc.zkVerifier.Verify(proof, blk.StateRoot(), blk.GasUsed()); err != nil {
		log.Warn("ZK proof verification failed, falling back to EVM", "block", blk.Number64(), "err", err)
		return false
	}

	return true
}

func (bc *BlockChain) syncChain(remoteBlock uint64, peerID peer.ID) {
	log.Debugf("syncChain.......")
}

// txRootBlake3Time is the chain's txRootBlake3Time, or -- on a bench chain
// whose built-in chainspec has none -- N42_TXROOT_BLAKE3_TIME (a Unix
// timestamp), so a fleet can run the BLAKE3 binary transactions root from
// a chosen block time before the chainspec carries the fork. Logged loudly:
// every node of the chain must agree on it.
func txRootBlake3Time(config *params.ChainConfig) uint64 {
	if config.IsProfile1() {
		// Profile 1 has no BLAKE3 transactions root (A12); the env override
		// is refused at start-up (P3).
		return 0
	}
	if config != nil && config.TxRootBlake3Time != nil {
		return gateFrom(config.TxRootBlake3Time)
	}
	if v := os.Getenv("N42_TXROOT_BLAKE3_TIME"); v != "" {
		if !nativeQMDBChain(config) {
			log.Warn("N42_TXROOT_BLAKE3_TIME ignored: not the native QMDB chain")
			return 0
		}
		if t, err := strconv.ParseUint(v, 10, 64); err == nil && t > 0 {
			if config != nil {
				config.TxRootBlake3Time = new(big.Int).SetUint64(t)
			}
			log.Warn("transactions root: BLAKE3 binary root from N42_TXROOT_BLAKE3_TIME (bench override; every node must set the same value)", "time", t)
			return t
		}
		log.Warn("N42_TXROOT_BLAKE3_TIME ignored (not a positive integer)", "value", v)
	}
	return 0
}

// deferredExecutionTime is the chain's deferredExecutionTime, or -- on a
// bench chain whose built-in chainspec has none -- N42_DEFERRED_EXECUTION_TIME
// (a Unix timestamp), applied to the chain config too so every fork check
// in the node sees it. Logged loudly: every node of the chain must agree.
func deferredExecutionTime(config *params.ChainConfig) uint64 {
	if config.IsProfile1() {
		// Profile 1: deferred execution from block 0 (A10); the env override
		// is refused at start-up (P3).
		return 1
	}
	if config != nil && config.DeferredExecutionTime != nil {
		return gateFrom(config.DeferredExecutionTime)
	}
	if v := os.Getenv("N42_DEFERRED_EXECUTION_TIME"); v != "" {
		if !nativeQMDBChain(config) {
			log.Warn("N42_DEFERRED_EXECUTION_TIME ignored: not the native QMDB chain")
			return 0
		}
		if t, err := strconv.ParseUint(v, 10, 64); err == nil && t > 0 {
			if config != nil {
				config.DeferredExecutionTime = new(big.Int).SetUint64(t)
			}
			log.Warn("deferred execution from N42_DEFERRED_EXECUTION_TIME (bench override; every node must set the same value)", "time", t)
			return t
		}
		log.Warn("N42_DEFERRED_EXECUTION_TIME ignored (not a positive integer)", "value", v)
	}
	return 0
}

// nativeQMDBChain: the bench-only fork overrides apply to the native chain
// (QMDB state scheme) only, never to an Ethereum-EL chain.
func nativeQMDBChain(config *params.ChainConfig) bool {
	return config != nil && config.StateScheme == string(params.StateCommitmentPresetQMDB) && !config.EthereumReceiptEncoding()
}

// gateFrom turns a configured fork timestamp into the process-global: a
// present zero means "from genesis" (isForked(0, t) is true for every t),
// which the global expresses as 1, since 0 means "never" there.
func gateFrom(v *big.Int) uint64 {
	if v.Sign() <= 0 {
		return 1
	}
	return v.Uint64()
}

// executedRootIn is ExecutedResultOfHeader's root read inside tx: the
// header's Root before the deferred-execution fork (and for genesis), the
// stored result after it; ok is false when the result is not stored.
func (bc *BlockChain) executedRootIn(tx kv.Getter, h *block.Header) (types.Hash, bool) {
	r, err := ExecutedResultOfHeader(bc.chainConfig, tx, h)
	if err != nil {
		return types.Hash{}, false
	}
	return r.Root, true
}

// committedHeadFirstWriteLogged makes the first committed-head marker write
// of the process log one INFO line (operators check it after a restart or an
// upgrade); later writes are silent.
var committedHeadFirstWriteLogged atomic.Bool
