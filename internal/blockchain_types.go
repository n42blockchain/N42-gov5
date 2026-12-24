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
	"github.com/n42blockchain/N42/lib/qmdb"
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

	// Frame-referenced blocks (P1b); see frame_blocks.go.
	frames frameBlockState

	// Execution off the consensus path (P2a); see lag_pipeline.go.
	avail   availableState
	lagExec lagExecutor
	lagPipe lagPipeline
	// lagGate stamps the leader's gate for its diagnostic line.
	lagGate lagGateStamps
	// creditReads is what the last import line said of the credit index's reads.
	creditReads creditIndexReadLog
	// lagWrite: the lag executor's ordered writer (lag_writer.go).
	lagWrite lagWriter
	// canonFold: canonical commits folded into the ordered writer's
	// transactions (N42_CANON_FOLD, canon_fold.go).
	canonFold canonFoldState

	// framesEarly holds the frames writes started when a block was queued
	// (N42_FRAMES_WRITE_EARLY, frames_early.go).
	framesEarly framesEarlyMap
	// lagEarlyDelay: N42_LAG_WRITE_EARLY_PREP_DELAY's pairing of a block's
	// armed preparation with its child's launch (lag_writer.go).
	lagEarlyDelay lagEarlyDelay
	// senderJobs: per-block sender recovery started when a block is queued
	// for the lag executor (sender_prewarm.go).
	senderJobs senderJobs
	// aheadPreps: per-block preparation of a queued child's parallel run
	// (ahead_prep.go).
	aheadPreps aheadPreps

	// executedHook, when set, fires the moment a block's execution and state
	// validation succeed during import — BEFORE writeBlockWithState. Wired to
	// the consensus early-vote path so the vote round overlaps persistence.
	executedHook func(hash, txHash, parentHash types.Hash, number uint64, extra []byte)

	// unwoundHook, when set, receives the hashes of the applied blocks a
	// branch-switch unwind reverted, after the unwind transaction committed.
	// Wired to the consensus engine so its per-block import marks are
	// dropped: a reverted block's state, receipts and applied marker are
	// gone, and a re-proposal of it must wait for a new durable import.
	unwoundHook func(hashes []types.Hash)

	insertLock    chan struct{}
	latestBlockCh chan block.IBlock
	lock          sync.Mutex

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
	minerPendingUndo []*qmdb.BlockUndo            // branch-switch undo records the miner tree has not applied yet (guarded by minerRCMu; newest last)
	minerRCMu        sync.Mutex                   // serializes the startup pre-warm against the first leader build
	qmdbEnabled      bool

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
	// futureHook (AM42) is told about each block the future queue inserted,
	// so the sync layer can notify consensus and run the profile-1 check.
	futureHook         atomic.Pointer[func(block.IBlock)]
	futureQueuePassive bool

	procInterrupt int32
	futureBlocks  *lru.Cache[types.Hash, *block.Block]
	receiptCache  *receiptsCache
	blockCache    *blockLRU
	// executedHints: under deferred execution, the result the leader's build
	// computed for a block it sealed, taken by that block's write
	// (RememberExecutedResult / takeExecutedResultHint).
	executedHints sync.Map
	// receiptsFuture: the receipts root and bloom of the block insertChain
	// is importing, computed on its own goroutine while the state root and
	// the write's other tables run (under bc.lock; nil outside an import).
	receiptsFuture *receiptsResultFuture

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
	// e1Src overrides N42_E1_SOURCE for this chain (tests; e1.go).
	e1Src atomic.Pointer[string]
	// e1Early holds a light node's fetched results until their block is
	// stored (N42_E1_EARLY; e1.go): hash -> rawdb.ExecutedResult.
	e1Early sync.Map
	// e1Prefetch holds the blocks a light node fetches results for ahead of
	// its stores (N42_E1_PREFETCH; e1.go): hash -> block number.
	e1Prefetch sync.Map
	// e1Ahead writes a light node's queued frames to the frame store ahead
	// of their blocks' imports (N42_E1_LIGHT_FRAMES_AHEAD; e1_frames_ahead.go).
	e1Ahead e1FramesAhead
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
