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
// Shared types, configuration and sentinel errors for the N42
// transaction pool: TxPoolConfig defaults, TxStatus enum, journal
// entry record, and ErrAlreadyKnown / ErrUnderpriced / ErrTxPoolFull
// style errors consumed by both the local pool and the encrypted
// variant.

package txspool

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/metrics"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/contracts/deposit"
	"github.com/n42blockchain/N42/params"
)

const (
	// txSlotSize is used to calculate how many data slots a single transaction
	// takes up based on its size. The slots are used as DoS protection, ensuring
	// that validating a new transaction remains a constant operation (in reality
	// O(maxslots), where max slots are 4 currently).
	txSlotSize = 32 * 1024

	// txMaxSize is the maximum size a single transaction can have. This field has
	// non-trivial consequences: larger transactions are significantly harder and
	// more expensive to propagate; larger transactions also take more resources
	// to validate whether they fit into the pool or not.
	txMaxSize = 4 * txSlotSize // 128KB
)

var (
	ErrAlreadyKnown       = errors.New("already known")
	ErrInvalidSender      = errors.New("invalid sender")
	ErrOversizedData      = errors.New("oversized data")
	ErrNegativeValue      = errors.New("negative value")
	ErrGasLimit           = errors.New("exceeds block gas limit")
	ErrUnderpriced        = errors.New("transaction underpriced")
	ErrTxPoolOverflow     = errors.New("txpool is full")
	ErrReplaceUnderpriced = errors.New("replacement transaction underpriced")
	ErrFeeCapVeryHigh     = errors.New("max fee per gas higher than 2^256-1")
	ErrNonceTooLow        = errors.New("nonce too low")
	ErrNonceTooHigh       = errors.New("nonce too high")
	ErrInsufficientFunds  = errors.New("insufficient funds for gas * price + value")
	ErrTipAboveFeeCap     = errors.New("max priority fee per gas higher than max fee per gas")

	// ErrLegacyBlobSidecar rejects a version-0 (EIP-4844) blob sidecar once
	// the head is in Osaka; from then on only version-1 (cell proof)
	// sidecars are carried. Submissions over RPC are converted before they
	// reach the pool.
	ErrLegacyBlobSidecar = errors.New("legacy blob sidecar unsupported after Osaka")

	// EIP-7702 (SetCode) authorization pool restrictions — mirror go-ethereum's
	// legacypool. Prevent an attacker from stacking transactions on an account
	// that has an in-flight delegation, or reserving an authority with multiple
	// in-flight transactions.
	ErrInflightTxLimitReached    = errors.New("in-flight transaction limit reached for delegated accounts")
	ErrAuthorityReserved         = errors.New("authority already reserved")
	ErrOutOfOrderTxFromDelegated = errors.New("origin account that has gapped nonce cannot be delegated")
	ErrSetCodeTxCreate           = errors.New("setcode transaction cannot be used to create contract")
	ErrSetCodeTxNoAuth           = errors.New("setcode transaction with no authorization list")
	// ErrSelfSponsoredSetCode: on Profile 1 the deferred includability check
	// (authority_is_sender) refuses any block holding a SetCode tx whose
	// authority is also a sender in the block, its own sender included, so
	// such a tx could never be included and would sit pending forever.
	ErrSelfSponsoredSetCode = errors.New("self-sponsored authorization is not includable on Profile 1")

	// ErrProfile1UnprotectedLegacy is the pool's refusal of a legacy
	// transaction without a chain id on Profile 1 (round 7 item 7).
	ErrProfile1UnprotectedLegacy = errors.New("legacy transaction without chain id is not includable on Profile 1")
	// ErrProfile1SenderCode is the pool's refusal of a sender that has code
	// or an EIP-7702 delegation in the pool's state on Profile 1 (item 8).
	ErrProfile1SenderCode = errors.New("sender with code or delegation is not includable on Profile 1")

	pendingGauge = prometheus.GetOrCreateCounter("txpool_pending", true)
	queuedGauge  = prometheus.GetOrCreateCounter("txpool_queued", true)
	localGauge   = prometheus.GetOrCreateCounter("txpool_local", true)

	txpoolAddedTotal       = prometheus.GetOrCreateCounter("txpool_added_total")
	txpoolDroppedTotal     = prometheus.GetOrCreateCounter("txpool_dropped_total")
	txpoolRejectedTotal    = prometheus.GetOrCreateCounter("txpool_rejected_total")
	txpoolUnderpricedTotal = prometheus.GetOrCreateCounter("txpool_underpriced_total")
	txpoolOverflowTotal    = prometheus.GetOrCreateCounter("txpool_overflow_total")
)

type txspoolResetRequest struct {
	oldBlock, newBlock block.IBlock
}

// TxsPoolConfig contains the configuration for the transaction pool.
type TxsPoolConfig struct {
	Locals   []types.Address
	NoLocals bool

	PriceLimit uint64
	PriceBump  uint64

	AccountSlots uint64
	GlobalSlots  uint64
	AccountQueue uint64
	GlobalQueue  uint64
	PendingBytes uint64 // 0: no limit
	QueueBytes   uint64 // 0: no limit

	Lifetime time.Duration

	// DynamicSizing enables memory-aware pool capacity adjustment.
	// When enabled, the pool periodically checks heap usage and scales
	// GlobalSlots between MinGlobalSlots and GlobalSlots.
	DynamicSizing  bool   `json:"dynamic_sizing" yaml:"dynamic_sizing"`
	MinGlobalSlots uint64 `json:"min_global_slots" yaml:"min_global_slots"`
	MemoryLimitMB  uint64 `json:"memory_limit_mb" yaml:"memory_limit_mb"`
}

// DefaultTxPoolConfig contains the default configuration for the transaction pool.
//
// The capacity fields can be raised from the environment. Nothing plumbs this
// config from the node configuration -- NewTxsPool uses the defaults verbatim
// -- so without these there is no way to size the pool at all. The stock
// capacity is about 6,000 transactions in total, which is smaller than a single
// block once the gas ceiling is raised: at 480M gas a block holds 22,857, so a
// throughput test spends its time being rejected rather than measuring
// anything. Same idiom as N42_STRESS_GASLIMIT and N42_MAX_GOSSIP_MB, and the
// same caveat: sizing the pool up costs memory, roughly proportional to the
// number of transactions held.
var DefaultTxPoolConfig = applyTxPoolEnvOverrides(TxsPoolConfig{
	PriceLimit: 1,
	PriceBump:  10,

	AccountSlots: 16,
	GlobalSlots:  4096 + 1024,
	AccountQueue: 64,
	GlobalQueue:  1024,

	Lifetime: 3 * time.Hour,

	DynamicSizing:  false,
	MinGlobalSlots: 1024,
	MemoryLimitMB:  4096, // 4GB default memory limit
})

// FromConf converts the node's pool configuration, applying the environment
// overrides on top. The environment path predates the config path and stays as
// an escape hatch for raising capacity without editing a config file; an
// explicit configuration still wins over the built-in defaults.
func FromConf(c conf.TxPoolConfig) TxsPoolConfig {
	return applyTxPoolEnvOverrides(TxsPoolConfig{
		PriceLimit:     c.PriceLimit,
		PriceBump:      c.PriceBump,
		AccountSlots:   c.AccountSlots,
		GlobalSlots:    c.GlobalSlots,
		AccountQueue:   c.AccountQueue,
		GlobalQueue:    c.GlobalQueue,
		PendingBytes:   c.PendingBytes,
		QueueBytes:     c.QueueBytes,
		Lifetime:       c.Lifetime,
		DynamicSizing:  c.DynamicSizing,
		MinGlobalSlots: c.MinGlobalSlots,
		MemoryLimitMB:  c.MemoryLimitMB,
	})
}

// applyTxPoolEnvOverrides raises pool capacity from the environment. Values
// below the built-in default are ignored: these knobs exist to make room for a
// deep backlog, not to shrink the pool by accident.
func applyTxPoolEnvOverrides(c TxsPoolConfig) TxsPoolConfig {
	set := func(dst *uint64, name string) {
		v := os.Getenv(name)
		if v == "" {
			return
		}
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil || n <= *dst {
			return
		}
		*dst = n
	}
	set(&c.GlobalSlots, "N42_TXPOOL_GLOBAL_SLOTS")
	set(&c.GlobalQueue, "N42_TXPOOL_GLOBAL_QUEUE")
	set(&c.AccountSlots, "N42_TXPOOL_ACCOUNT_SLOTS")
	set(&c.AccountQueue, "N42_TXPOOL_ACCOUNT_QUEUE")
	set(&c.PendingBytes, "N42_TXPOOL_PENDING_BYTES")
	set(&c.QueueBytes, "N42_TXPOOL_QUEUE_BYTES")
	// N42_TXPOOL_NOLOCALS=1: treat RPC-submitted transactions as remote --
	// no locals set, no journal, and no RemoteToLocals sweep of the whole
	// pool every time a sender is seen for the first time. Round 35z3's
	// profile: that sweep (accountSet.containsTx over 600k transactions per
	// new sender) was 3 s of the 8.3 s the insert path held the pool lock
	// in a 15 s window, on a bench whose 8,000 senders are all new.
	if v := os.Getenv("N42_TXPOOL_NOLOCALS"); v == "1" || v == "true" {
		c.NoLocals = true
	}
	if c.MinGlobalSlots > c.GlobalSlots {
		c.MinGlobalSlots = c.GlobalSlots
	}
	return c
}

// TxsPool contains all currently known transactions.
type TxsPool struct {
	config      TxsPoolConfig
	chainconfig *params.ChainConfig

	bc common.IBlockChain

	currentState  ReadState
	pendingNonces *txNoncer
	// pendingSnap is the pending map as of the last reorg, published for
	// Pending(false) to hand out without taking the pool lock: the lock is
	// held by the inserts (two generators, ~250 batches a second) and by
	// the reorg (~430 ms a block under lock at 140k-transaction blocks),
	// and the leader's build waited 1-2 s in Pending() for it (round 35i).
	// The slices are the lists' flatten caches, which are never mutated in
	// place (Put/Filter drop the cache; Forward reslices), so a snapshot
	// stays valid after the lists move on.
	pendingSnap atomic.Pointer[map[types.Address][]*transaction.Transaction]
	// legacySidecarsConverted is set at the first reset onto an Osaka head,
	// when the version-0 blob sidecars then in the pool are queued for
	// conversion (see convertLegacySidecars).
	legacySidecarsConverted atomic.Bool
	// amsterdamSwept is set at the first reset onto an Amsterdam head of a
	// Profile 1 chain (see dropRefusedByAmsterdam). Guarded by mu.
	amsterdamSwept bool
	// reorgWaiting is set while a reorg waits for pool.mu; inserters yield
	// to it (see addTxs).
	reorgWaiting atomic.Bool
	// insertGate serialises inserters ahead of pool.mu (see addTxs).
	insertGate    sync.Mutex
	currentMaxGas uint64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.RWMutex

	// Fork indicators.
	istanbul bool
	eip2718  bool
	eip1559  bool

	locals  *accountSet
	pending map[types.Address]*txsList
	queue   map[types.Address]*txsList
	// codeSwept is set once the Profile 1 full sweep for pooled senders
	// with code has run (first reset); later resets check only authorities.
	codeSwept bool
	beats     map[types.Address]time.Time
	all       *txLookup
	priced    *txPricedList
	gasPrice  *uint256.Int

	// Channels for scheduling.
	reqResetCh     chan *txspoolResetRequest
	reqPromoteCh   chan *accountSet
	queueTxEventCh chan *transaction.Transaction
	reorgDoneCh    chan chan struct{}

	changesSinceReorg int
	// unpromoted holds the senders that addTxsLocked queued transactions of since
	// the last run of runReorg. Guarded by mu.
	unpromoted *accountSet

	deposit *deposit.Deposit

	// Dynamic sizing: effective slots may be lower than config.GlobalSlots
	// when memory pressure is detected.
	effectiveGlobalSlots atomic.Uint64

	// schedulerLive is set once scheduleLoop is running. Every ingestion path
	// ends in requestPromoteExecutables, an unbuffered send on reqPromoteCh
	// that only scheduleLoop drains — so ingesting before it exists blocks the
	// caller forever. NewTxsPool orders the two correctly; this flag makes a
	// re-introduction a logged, survivable skip instead of a node that never
	// finishes starting.
	schedulerLive atomic.Bool
}

// addressByHeartbeat is an account address tagged with its last activity timestamp.
type addressByHeartbeat struct {
	address   types.Address
	heartbeat time.Time
}

type addressesByHeartbeat []addressByHeartbeat

func (a addressesByHeartbeat) Len() int           { return len(a) }
func (a addressesByHeartbeat) Less(i, j int) bool { return a[i].heartbeat.Before(a[j].heartbeat) }
func (a addressesByHeartbeat) Swap(i, j int)      { a[i], a[j] = a[j], a[i] }
