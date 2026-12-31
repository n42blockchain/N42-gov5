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
// Core BlockChain value types, constants and configuration knobs
// (BodyCacheLimit, ReceiptsCacheLimit, MaxFutureBlocks, snapshot
// settings). Kept in a separate file so blockchain.go stays focused
// on lifecycle while tests can reference the constants directly.

package internal

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/holiman/uint256"
	"github.com/libp2p/go-libp2p/core/peer"
	prometheus "github.com/n42blockchain/N42/common/metrics"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/exex"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/zkverifier"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/rawdb/freezer"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/modules/state/snapshot"
	"github.com/n42blockchain/N42/modules/state/witness"
	"github.com/n42blockchain/N42/params"
)

// =============================================================================
// Blockchain Errors
// =============================================================================

var (
	ErrKnownBlock           = errors.New("block already known")
	ErrUnknownAncestor      = errors.New("unknown ancestor")
	ErrPrunedAncestor       = errors.New("pruned ancestor")
	ErrFutureBlock          = errors.New("block in the future")
	ErrInvalidNumber        = errors.New("invalid block number")
	ErrInvalidTerminalBlock = errors.New("insertion is interrupted")
	errChainStopped         = errors.New("blockchain is stopped")
	errInsertionInterrupted = errors.New("insertion is interrupted")
	errBlockDoesNotExist    = errors.New("block does not exist in blockchain")
	errZKProofRequired      = errors.New("block rejected: valid ZK proof required but not provided")
	// errRevertUnavailable marks a branch-switch revert that could not complete
	// due to a recoverable local state condition (e.g. a QMDB twig whose leaf
	// blob is stale/missing) rather than the block being invalid. Treated like an
	// unknown ancestor: future-queue and retry instead of marking the block BAD.
	errRevertUnavailable = errors.New("branch-switch revert unavailable (recoverable)")
	// errQMDBBehindParent: the live tree simply has not reached the incoming
	// block's parent yet (out-of-order arrival) — future-queue silently, this
	// is not a tree/marker discontinuity.
	errQMDBBehindParent = errors.New("qmdb applied state behind the incoming parent")
	// ErrStaleSeal: a leader's sealed block reached the write path after the
	// applied head had already moved past its parent (a competing same-height
	// candidate imported first). The seal lost the race - the miner drops it
	// quietly; nothing is wrong with the node.
	ErrStaleSeal = errors.New("sealed block is stale (applied head moved past its parent)")
)

// =============================================================================
// Metrics
// =============================================================================

var (
	headBlockGauge = prometheus.GetOrCreateCounter("chain_head_block", true)
	// n42_head_number is the profile-1 J2 common metric: the canonical head block number.
	n42HeadNumberGauge    = prometheus.GetOrCreateCounter("n42_head_number", true)
	headGasUsedGauge      = prometheus.GetOrCreateCounter("chain_head_gas_used", true)
	headGasLimitGauge     = prometheus.GetOrCreateCounter("chain_head_gas_limit", true)
	headTransactionsGauge = prometheus.GetOrCreateCounter("chain_head_transactions", true)
	blockInsertTimer      = prometheus.GetOrCreateHistogram("chain_inserts")
	blockValidationTimer  = prometheus.GetOrCreateHistogram("chain_validation")
	blockExecutionTimer   = prometheus.GetOrCreateHistogram("chain_execution")
	blockWriteTimer       = prometheus.GetOrCreateHistogram("chain_write")

	blockCacheHits    = prometheus.GetOrCreateCounter("cache_block_hits", true)
	blockCacheMisses  = prometheus.GetOrCreateCounter("cache_block_misses", true)
	headerCacheHits   = prometheus.GetOrCreateCounter("cache_header_hits", true)
	headerCacheMisses = prometheus.GetOrCreateCounter("cache_header_misses", true)
	tdCacheHits       = prometheus.GetOrCreateCounter("cache_td_hits", true)
	tdCacheMisses     = prometheus.GetOrCreateCounter("cache_td_misses", true)
)

// =============================================================================
// WriteStatus and Cache Constants
// =============================================================================

type WriteStatus byte

const (
	NonStatTy WriteStatus = iota
	CanonStatTy
	SideStatTy
)

// blockCacheLimit is a count of FULLY DECODED blocks, so what it retains scales
// with block size: a decoded transaction is several times its wire encoding
// (uint256 fields, not bytes), and at the bench fleet's 22,857-transaction
// blocks 512 of them is gigabytes. On a chain of small blocks the constant is
// nothing, which is why it reads as harmless.
//
// A peer client hit the identical defect from the other side -- an RPC block
// cache keeping the last 256 blocks with their decoded transactions, ~33 GB a
// node of blocks nobody queried -- and cutting it to 4 took their windows from
// ~119k to ~191k TPS, because the retained anonymous memory was evicting the
// page cache their importer's mmap needed. See docs/QS_TPS_BENCHMARK.md.
//
// N42_BLOCK_CACHE_BLOCKS exists to bookend the same question here without
// rebuilding between legs, which would make the binary a second variable. It is
// a benchmark instrument, not a tuning knob: the default is unchanged and
// nothing in production should set it until a round says what the right number
// is. Whether this cache is even full on the import path is UNMEASURED -- its
// largest filler (HasBlockAndState) stopped decoding blocks earlier today.
var blockCacheLimit = envInt("N42_BLOCK_CACHE_BLOCKS", 512)

const (
	receiptsCacheLimit  = 256
	maxFutureBlocks     = 256
	maxTimeFutureBlocks = 5 * 60 // 5 minutes

	headerCacheLimit  = 1024
	tdCacheLimit      = 512
	numberCacheLimit  = 2048
	witnessCacheLimit = 256
)

// =============================================================================
// BlockChain Struct
// =============================================================================

type BlockChain struct {
	// badSiblings: blocks this process failed to validate (see markBadSibling).
	badSiblingsMu sync.RWMutex
	badSiblings   map[types.Hash]struct{}

	// catchUpHistDefer counts range catch-up imports in flight that asked
	// for deferred history (see DeferHistoryForCatchUp).
	catchUpHistDefer      atomic.Int32
	catchUpDeferHistoryOn atomic.Bool
	catchUpHistDeferEnd   atomic.Int64 // unix nanos of the last deferral release

	// commitSeq numbers CommitToCanonicalWith transactions in MDBX commit
	// order (assigned inside the write transaction, under the writer lock).
	// commitPublishMu guards commitPublished, the newest sequence whose
	// block was published as currentBlock, so commits running on different
	// goroutines publish their head in commit order: a slower, older commit
	// can no longer overwrite a newer committed head in memory.
	commitSeq       atomic.Uint64
	commitPublishMu sync.Mutex
	commitPublished uint64

	// commitLogsWake wakes the commit-time log announcer (HotStuff only,
	// see commit_logs.go); nil elsewhere.
	commitLogsWake chan struct{}

	chainConfig  *params.ChainConfig
	ctx          context.Context
	cancel       context.CancelFunc
	genesisBlock block.IBlock
	blocks       []block.IBlock
	headers      []block.IHeader
	currentBlock atomic.Pointer[block.Block]
	ChainDB      kv.RwDB
	engine       consensus.Engine

	// Transaction-lookup indexing, when a tier outside this package owns it.
	// Declared as an interface rather than imported: internal/txlookup reaches
	// internal/ethel, which imports this package, so depending on the
	// implementation directly would close an import cycle -- and committing a
	// block has no business knowing what an index is.
	txIndexer TxIndexer

	// Pool-backed sender cache for block import; see SenderHintSource.
	senderHints SenderHintSource

	// executedHook, when set, fires the moment a block's execution and state
	// validation succeed during import — BEFORE writeBlockWithState. Wired to
	// the consensus early-vote path so the vote round overlaps persistence.
	executedHook atomic.Pointer[func(hash, txHash, parentHash types.Hash, number uint64, extra []byte)]

	// unwoundHook, when set, receives the hashes of the applied blocks a
	// branch-switch unwind reverted, after the unwind transaction committed.
	// Wired to the consensus engine so its per-block import marks are
	// dropped: a reverted block's state, receipts and applied marker are
	// gone, and a re-proposal of it must wait for a new durable import.
	unwoundHook atomic.Pointer[func(hashes []types.Hash)]

	insertLock    chan struct{}
	latestBlockCh chan block.IBlock
	// leaderBuild is the build that holds lock now, nil for an import
	// (leader_build_parent.go). Guarded by lock.
	leaderBuild *leaderBuild
	// importing is the header of the block for which insertChain moves the applied
	// state now, nil outside of it. Guarded by lock.
	importing block.IHeader
	lock      sync.Mutex

	peers map[peer.ID]bool

	p2p p2p.P2P

	errorCh chan error

	process           Processor
	parallelEVM       bool
	prefetchEnabled   bool
	prefetchPredictor *PrefetchPredictor

	freezer       freezer.FreezerAPI
	ancientReader *freezer.AncientReader

	exexManager           *exex.Manager
	onBlockCommittedMu    sync.RWMutex
	onBlockCommitted      func(number uint64) // optional, package-agnostic canonical-commit hook (any node, not just the leader)
	snapshotTree          *snapshot.Tree
	jmtCommitment         *commitment.JMTCommitment
	jmtEnabled            bool
	jmtForBlockProcessing bool   // true for fresh chains (private/dev) where JMT is used from genesis
	jmtStoreRefresh       func() // called after block commit to refresh JMT backing store tx

	bmtCommitment *commitment.BMTCommitment
	bmtEnabled    bool

	verkleCommitment *commitment.VerkleCommitment
	verkleEnabled    bool

	mptRootComputer *commitment.MPTRootComputer
	mptEnabled      bool

	qmdbRootComputer *commitment.QMDBRootComputer
	minerRC          *commitment.QMDBRootComputer // persistent speculative-build computer (guarded by minerRCMu; see NewMinerRootComputer)
	minerRCMu        sync.Mutex                   // serializes the startup pre-warm against the first leader build; guards minerLoaded, minerLoadedSlot
	minerPendingUndo []minerRewind                // reverted blocks the miner tree has not peeled yet (guarded by minerUndoMu; newest last)
	noBlockBuilding  bool                         // set before Start: the start makes no minerRC, the first build would
	minerTree        bool                         // minerRC exists, so branch switches are queued for it (guarded by minerUndoMu)
	minerLoaded      minerHead                    // the applied head minerRC was last loaded at (guarded by minerRCMu)
	minerLoadedSlot  uint64                       // minerRC's append cursor at minerLoaded (guarded by minerRCMu)
	minerIndexBad    atomic.Bool                  // an own block was refused for its root and no build has seen it yet
	minerRebuiltFor  atomic.Pointer[time.Time]    // end of the last index rebuild, from the first one for a refused own block on; nil once an own block is written
	// Lock order: bc.lock or minerRCMu first, then minerUndoMu, which is held
	// only to touch the fields it guards, never while taking another lock.
	// minerRCMu is held for a whole reload, seconds in the worst case, so it is
	// never taken under bc.lock: imports, and the votes that need them, would
	// wait for the builder.
	minerUndoMu sync.Mutex
	qmdbEnabled bool

	// Opt-in QMDB full-history journal (qmdb_history.go): requested by the
	// flag, active once Start validated/seeded it.
	qmdbHistoryRequested bool
	qmdbHistoryReseed    bool
	qmdbHistoryActive    atomic.Bool

	// Range catch-up pipelining (catchup_pipeline.go): the switch
	// (--sync.catchup-pipeline, default off), and the barrier a failed tree
	// reload after a failed pipelined write leaves until a reload succeeds.
	catchUpPipe          atomic.Bool
	catchUpPipeReloadBad atomic.Bool
	catchUpPipeBatch     atomic.Int32
	catchUpCoalesce      atomic.Bool

	// S11 diagnostics (N42_BUILD_STALL_DIAG=1 only; see docs/QS_BLOCK_TIME_BUDGET.md
	// 6by). buildStallLockWaitNs accumulates the time AlignAppliedBranch and
	// InsertChainAuthorized spend blocked on bc.lock -- the mutex both the
	// miner build path and ordinary block import/write share.
	// buildStallRootLockWaitNs is the same for minerRCMu (shared with the
	// startup pre-warm, PrewarmMinerRootComputer). internal/miner/worker.go
	// drains both with TakeBuildStallLockWait / TakeBuildStallRootLockWait
	// into its "miner: prefill phases" line. Always zero when the switch is
	// off -- no atomic writes on that path.
	buildStallLockWaitNs     atomic.Int64
	buildStallRootLockWaitNs atomic.Int64

	ltHashCommitment   *commitment.LtHashCommitment
	ltHashEnabled      bool
	rootComputer       state.RootComputer
	stateProofProvider StateProofProvider

	witnessCache *lru.Cache[types.Hash, *witness.BlockWitness]

	zkProving      bool
	zkRequireProof bool
	zkVerifier     *zkverifier.Verifier

	wg sync.WaitGroup

	// futureAuth: future-queued hashes retried WITH branch-switch authority
	// (future_authority.go). futureQueuePassive is set, under bc.lock, while
	// a range catch-up import runs so the blocks it queues stay passive.
	futureAuth futureAuthority
	// futureGate: optional sync-mode hold on future-queue retries
	// (SetFutureInsertGate, sync S5 Range handover).
	futureGate futureInsertGate
	// executeGate is asked before each block is executed (SetExecuteGate).
	executeGate atomic.Pointer[func(header block.IHeader) error]
	// headerRefusal refuses blocks by their header alone (SetHeaderRefusal).
	headerRefusal atomic.Pointer[func(header block.IHeader) error]
	// futureHook (AM42) is told about each block the future queue inserted,
	// so the sync layer can notify consensus and run the profile-1 check.
	futureHook         atomic.Pointer[func(block.IBlock)]
	futureQueuePassive bool

	procInterrupt int32
	futureBlocks  *lru.Cache[types.Hash, *block.Block]
	strayHeaders  *lru.Cache[types.Hash, strayHeader] // headers of refused or parentless blocks (commit_conflict.go)
	refused       refusedBlocks                       // blocks that the own execution refused (own_execution.go)
	// conflictLog limits the line about a refused commit that is tried again.
	conflictLog  consensus.RareLog
	receiptCache *receiptsCache
	blockCache   *blockLRU
	// executedHints: under deferred execution, the result the leader's build
	// computed for a block it sealed, taken by that block's write
	// (RememberExecutedResult / takeExecutedResultHint).
	executedHints sync.Map

	headerCache *lru.Cache[types.Hash, *block.Header]
	numberCache *lru.Cache[types.Hash, uint64]
	tdCache     *lru.Cache[types.Hash, *uint256.Int]

	forker    *ForkChoice
	validator Validator

	// committeePool, when set, builds the per-block BLS committee evidence (the
	// simulated 200K-voter / 512-committee multi-sig carried over from the replay
	// reseal) and persists it alongside each block. Optional — nil leaves the
	// chain's write path unchanged.
	committeePool CommitteeEvidenceBuilder

	pushFailures directPushFailures // pushes that peers didn't take
}

// CommitteeEvidenceBuilder builds the consensus evidence for a freshly persisted
// block, folding in any real validator signatures collected for it (identical to
// the all-simulated evidence when none). Implemented by *blspool.Pool (via
// BuildBlockEvidence); an interface keeps the blockchain decoupled from the
// blspool package and its BLS types.
type CommitteeEvidenceBuilder interface {
	BuildBlockEvidence(blockNum uint64, blockHash, receiptRoot types.Hash) (*rawdb.ConsensusEvidence, error)
}

type insertStats struct {
	queued, processed, ignored int
	usedGas                    uint64
	lastIndex                  int
	startTime                  time.Time
}

// envInt reads a positive integer from the environment, falling back to def on
// anything unset, unparseable or non-positive. Used only for benchmark
// instruments; a production value belongs in conf, not here.
func envInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}
