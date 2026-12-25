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
// Miner orchestrator. Owns the mining loop, accepts new chain-head
// events and delegates block assembly to the worker, block sealing to
// the consensus engine. Exposes Start / Stop / SetEtherbase and wires
// in the optional AIOptimizer for MEV-aware transaction ordering and
// the deferred executor when consensus-execution separation is
// enabled.

package miner

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/cmd/evmsdk"
	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/miner/builder"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	event "github.com/n42blockchain/N42/modules/event/v2"
	"golang.org/x/sync/errgroup"
)

type Miner struct {
	mu       sync.RWMutex
	coinbase types.Address
	engine   consensus.Engine
	worker   *worker
	txsPool  common.ITxsPool

	startCh chan types.Address
	stopCh  chan struct{}

	ctx    context.Context
	cancel context.CancelFunc

	group *errgroup.Group

	// earlyTrigger holds the parent of a leader build trigger that arrived
	// before the worker started (a restarted HotStuff leader can be asked to
	// build within seconds of start). It is handed to the leader-build-failed
	// hook once the worker starts, so consensus re-runs the build while the
	// view still allows a proposal; nil when there is none.
	earlyTrigger atomic.Pointer[types.Hash]
}

// errWorkerNotStarted is reported through the leader-build-failed hook for a
// leader trigger that arrived before the worker was running.
var errWorkerNotStarted = errors.New("miner worker not started when the leader build was triggered")

func NewMiner(ctx context.Context, cfg *conf.Config, bc common.IBlockChain, engine consensus.Engine, txsPool common.ITxsPool, isLocalBlock func(header *block.Header) bool) *Miner {
	group, errCtx := errgroup.WithContext(ctx)
	cancelCtx, cancel := context.WithCancel(errCtx)
	miner := &Miner{
		engine:  engine,
		txsPool: txsPool,
		startCh: make(chan types.Address, 1),
		stopCh:  make(chan struct{}),
		group:   group,
		ctx:     cancelCtx,
		cancel:  cancel,
		worker:  newWorker(cancelCtx, group, cfg.ChainCfg, engine, bc, txsPool, isLocalBlock, false, cfg.Miner),
	}

	return miner
}

func (m *Miner) Start() {
	m.mu.RLock()
	cb := m.coinbase
	m.mu.RUnlock()
	log.Info("start miner", "coinbase", cb)
	m.group.Go(func() error {
		return m.runLoop()
	})
	select {
	case m.startCh <- cb:
	case <-m.ctx.Done():
		log.Warn("miner context cancelled before start completed")
	}
}

func (m *Miner) runLoop() error {
	defer m.cancel()
	defer func() {
		if m.Mining() {
			m.worker.close()
		}
	}()

	downloaderFinishCh := make(chan common.DownloaderFinishEvent, 10)
	downloaderStartCh := make(chan common.DownloaderStartEvent, 10)
	finishSub, _ := event.GlobalEvent.Subscribe(downloaderFinishCh)
	startSub, _ := event.GlobalEvent.Subscribe(downloaderStartCh)
	defer finishSub.Unsubscribe()
	defer startSub.Unsubscribe()

	canStart := false
	shouldStart := false

	for {
		select {
		case <-m.ctx.Done():
			return m.ctx.Err()

		case _, ok := <-downloaderFinishCh:
			if ok {
				canStart = true
				if !m.Mining() && shouldStart {
					// A leader-driven engine (HotStuff) asks for a block per
					// led view; a fixed delay here only loses the views led
					// right after a restart (mxv131 view 430).
					if usesTimerDrivenSealing(m.engine) {
						time.Sleep(5 * time.Second)
					}
					m.mu.RLock()
					cb := m.coinbase
					m.mu.RUnlock()
					m.SetCoinbase(cb)
					m.worker.start()
					m.replayEarlyTrigger()
				}
			}

		case _, ok := <-downloaderStartCh:
			if ok && m.Mining() {
				m.worker.stop()
			}

		case err := <-finishSub.Err():
			return err
		case err := <-startSub.Err():
			return err

		case addr, ok := <-m.startCh:
			if ok {
				m.SetCoinbase(addr)
				if canStart {
					m.worker.start()
					m.replayEarlyTrigger()
				}
				shouldStart = true
			}

		case <-m.stopCh:
			shouldStart = false
			if m.Mining() {
				m.worker.stop()
			}
		}
	}
}

func (miner *Miner) Close() {
	miner.cancel()
	miner.worker.close()
	if err := miner.group.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("miner errgroup returned error", "err", err)
	}
	// S23 (N42_LEADER_WRITE_ASYNC=1): resultLoop has now fully returned (the
	// group.Wait above only returns once every registered goroutine,
	// including resultLoop, has exited), so no new job can arrive on the
	// writer's queue -- safe to close it and wait for whatever is already
	// in flight or queued to finish, so a shutdown never leaves a
	// pushed/proposed block unwritten. 30s is generous next to a single
	// block write (hundreds of ms); a timeout here means something is
	// genuinely wedged, not that this is racing a normal write.
	if miner.worker.asyncWriter != nil {
		if !miner.worker.asyncWriter.Drain(30 * time.Second) {
			log.Error("miner: leader write queue did not drain within 30s on shutdown")
		}
	}
}

func (m *Miner) Mining() bool {
	return m.worker.isRunning()
}

func (m *Miner) SetCoinbase(addr types.Address) {
	m.mu.Lock()
	m.coinbase = addr
	m.mu.Unlock()
	m.worker.setCoinbase(addr)
}

func (m *Miner) PendingBlockAndReceipts() (block.IBlock, block.Receipts) {
	return m.worker.pendingBlockAndReceipts()
}

// TriggerBlockProduction triggers an immediate block production attempt.
// Used by BFT consensus (e.g., HotStuff) to start block building when the
// node becomes the leader for a new view.
// SetLeaderBuildFailedHook registers fn to be told when a leader build pinned
// to a parent is abandoned because that parent is no longer the applied head
// (a passive import moved it mid-build). fn runs on the worker goroutine and
// must not block. nil clears it.
func (m *Miner) SetLeaderBuildFailedHook(fn func(parent types.Hash, err error)) {
	if fn == nil {
		m.worker.leaderBuildFailed.Store(nil)
		return
	}
	m.worker.leaderBuildFailed.Store(&fn)
}

// replayEarlyTrigger hands a leader trigger that arrived before the worker
// started to the leader-build-failed hook. Consensus decides whether the view
// still allows a proposal (it re-checks view, leadership and phase); the
// miner never builds on its own for a stale request.
func (m *Miner) replayEarlyTrigger() {
	p := m.earlyTrigger.Swap(nil)
	if p == nil {
		return
	}
	fn := m.worker.leaderBuildFailed.Load()
	if fn == nil {
		log.Warn("miner: early leader trigger dropped, no rebuild hook", "parent", p.Hex()[:12])
		return
	}
	log.Info("miner: worker started, replaying an early leader trigger", "parent", p.Hex()[:12])
	(*fn)(*p, errWorkerNotStarted)
}

func (m *Miner) TriggerBlockProduction(parentHash types.Hash) {
	if !m.worker.isRunning() {
		ph := parentHash
		m.earlyTrigger.Store(&ph)
		log.Warn("miner: build trigger while worker not running; kept for replay at worker start", "parent", parentHash.Hex()[:12])
		// The worker may have started between the check and the store.
		if m.worker.isRunning() {
			m.replayEarlyTrigger()
		}
		return
	}
	// Preserve an in-flight build when consensus confirms its parent. The
	// queued real request will consume the finished task, still checking the
	// applied head before sealing. Only a stale guess must yield immediately.
	if work := m.worker.activeSpecWork.Load(); work != nil &&
		(parentHash == (types.Hash{}) || work.parentHash != parentHash) {
		work.interrupt.Store(commitInterruptNewHead)
	}
	interrupt := new(atomic.Int32)
	req := &newWorkReq{interrupt: interrupt, noempty: false, timestamp: time.Now().Unix(), parentHash: parentHash, base: m.worker.committedBase(), enqueuedAt: time.Now()}
	select {
	// noempty=false: a leader-driven engine (HotStuff) must produce one block per
	// view to advance the chain, even with an empty mempool. noempty=true would
	// skip empty blocks, so the height would stall whenever there are no pending
	// transactions — exactly the live mainnet_qmdb case.
	// parentHash (when non-zero) pins the proposal to the consensus-mandated
	// parent (the HighQC block) instead of the local head.
	case m.worker.newWorkCh <- req:
		// tMs places the trigger against the QC that caused it: round 35zzq left
		// 406 ms between the QC and the next seal unaccounted for.
		log.Info("miner: build triggered (leader view)", "parent", parentHash.Hex()[:12], "tMs", time.Now().UnixMilli())
	default:
		// The queue slot is taken. If a SPECULATIVE request is what occupies
		// it, evict it — a real trigger must never be dropped in favour of a
		// guess. A real request on the same parent stays: it will produce for
		// this head. One on another parent is replaced: consensus names the
		// parent it can propose on now. A build already running is not
		// touched; the request runs after it.
		select {
		case old := <-m.worker.newWorkCh:
			if !old.speculative && old.parentHash == parentHash {
				// Put the real request back; drop ours as before.
				select {
				case m.worker.newWorkCh <- old:
				default:
				}
				log.Info("miner: build request already pending, trigger skipped")
				return
			}
		default:
		}
		select {
		case m.worker.newWorkCh <- req:
			log.Info("miner: build triggered (leader view, replaced the waiting request)", "parent", parentHash.Hex()[:12])
		default:
			log.Info("miner: build request already pending, trigger skipped")
		}
	}
}

// PrepareSpeculativeBlock asks the worker to build, but not seal, a block
// extending parentHash — called by consensus when this node has just voted for
// that block and expects to lead the next view. Best-effort by design: the
// request is dropped when the worker is busy or the slot is taken, and the
// parked result is used only if the next view confirms the parent.
func (m *Miner) PrepareSpeculativeBlock(parentHash types.Hash) {
	if !m.worker.isRunning() || parentHash == (types.Hash{}) {
		return
	}
	req := &newWorkReq{interrupt: new(atomic.Int32), noempty: false, timestamp: time.Now().Unix(), parentHash: parentHash, base: m.worker.committedBase(), speculative: true, enqueuedAt: time.Now()}
	select {
	case m.worker.newWorkCh <- req:
		log.Debug("miner: speculative build queued", "parent", parentHash.Hex()[:12])
	default:
		// Slot taken by real (or earlier speculative) work — skip the guess.
	}
}

// CommitToCanonical forces the HotStuff-committed block to be the canonical
// head, reconciling the locally-inserted candidate with the committed chain.
func (m *Miner) CommitToCanonical(hash types.Hash) error {
	return m.CommitToCanonicalWith(hash, nil)
}

// QMDBEnabled reports whether the chain keeps an applied head
// (BlockChain.QMDBEnabled).
func (m *Miner) QMDBEnabled() bool {
	c, ok := m.worker.chain.(interface{ QMDBEnabled() bool })
	return ok && c.QMDBEnabled()
}

// CommitLineage places a block named by a verified CommitQC relative to the
// committed chain (BlockChain.CommitLineage). Without chain support the
// answer is "not known".
func (m *Miner) CommitLineage(hash types.Hash) (onChain bool, err error) {
	if c, ok := m.worker.chain.(interface {
		CommitLineage(types.Hash) (bool, error)
	}); ok {
		return c.CommitLineage(hash)
	}
	return false, nil
}

// HasRefusedBlocks is BlockChain.HasRefusedBlocks.
func (m *Miner) HasRefusedBlocks() bool {
	c, ok := m.worker.chain.(interface{ HasRefusedBlocks() bool })
	return ok && c.HasRefusedBlocks()
}

// RefusedCommit is BlockChain.RefusedCommit.
func (m *Miner) RefusedCommit(commits []types.Hash) (refused, commit types.Hash, err error) {
	if c, ok := m.worker.chain.(interface {
		RefusedCommit([]types.Hash) (types.Hash, types.Hash, error)
	}); ok {
		return c.RefusedCommit(commits)
	}
	return types.Hash{}, types.Hash{}, nil
}

// ExecutedHere is BlockChain.ExecutedHere.
func (m *Miner) ExecutedHere(block types.Hash) (bool, error) {
	if c, ok := m.worker.chain.(interface {
		ExecutedHere(types.Hash) (bool, error)
	}); ok {
		return c.ExecutedHere(block)
	}
	return false, nil
}

// OwnExecutionDiffers is BlockChain.OwnExecutionDiffers.
func (m *Miner) OwnExecutionDiffers(commits []types.Hash) (refused, commit types.Hash, evidence string, err error) {
	if c, ok := m.worker.chain.(interface {
		OwnExecutionDiffers([]types.Hash) (types.Hash, types.Hash, string, error)
	}); ok {
		return c.OwnExecutionDiffers(commits)
	}
	return types.Hash{}, types.Hash{}, "", nil
}

// CommitToCanonicalWith forwards an in-transaction hook to the chain, letting
// consensus persist its state inside the canonicalization transaction instead
// of opening a second one per committed block. Falls back to the plain call
// when the chain does not support it (and drops the hook, whose caller then
// persists separately).
func (m *Miner) CommitToCanonicalWith(hash types.Hash, inTx func(kv.RwTx) error) error {
	type canonicalCommitterWithTx interface {
		CommitToCanonicalWith(types.Hash, func(kv.RwTx) error) error
	}
	type canonicalCommitter interface {
		CommitToCanonical(types.Hash) error
	}
	if cw, ok := m.worker.chain.(canonicalCommitterWithTx); ok {
		return cw.CommitToCanonicalWith(hash, inTx)
	}
	if cc, ok := m.worker.chain.(canonicalCommitter); ok {
		return cc.CommitToCanonical(hash)
	}
	return nil
}

// HeldBlock returns the block hash when the chain holds it (header and
// body), nil otherwise. A restarted HotStuff leader reads the block it is
// bound to in its start view through it (hotstuff.HeldBlockRepusher).
func (m *Miner) HeldBlock(hash types.Hash) block.IBlock {
	b, err := m.worker.chain.GetBlockByHash(hash)
	if err != nil || b == nil || b.Hash() != hash {
		return nil
	}
	return b
}

// RepushBlock pushes a held block to the peers again, as the worker does
// when it re-proposes an already-imported block.
func (m *Miner) RepushBlock(b block.IBlock) error {
	return m.worker.chain.SealedBlock(b)
}

// SetZKProverService sets the ZK prover service on the miner's worker.
// Must be called before Start() for the miner to submit proof requests.
func (m *Miner) SetZKProverService(svc interface {
	SubmitBlock(blockHash types.Hash, blockNum uint64, guestInput []byte) error
}) {
	m.worker.zkProverService = svc
}

// AIOptimizer is the interface for AI-enhanced transaction ordering.
type AIOptimizer interface {
	OptimizeOrdering(txs []*transaction.Transaction, baseFee *uint256.Int) []*transaction.Transaction
}

// SetAIOptimizer sets the AI block optimizer on the miner's worker.
// When set, the optimizer is used to reorder transactions for improved block value.
func (m *Miner) SetAIOptimizer(optimizer AIOptimizer) {
	m.worker.aiOptimizer = optimizer
}

// BundlePool returns the MEV bundle pool for submitting transaction bundles.
func (m *Miner) BundlePool() *builder.BundlePool {
	return m.worker.bundlePool
}

// SetMobilePacketSink wires the mobile-verification packet consumer
// (docs/mobile-attestation-design.md §4). A non-nil sink turns on
// read-log capture during block building; each sealed block's
// StreamPacket is handed to the sink with its number. Must be set
// before the worker starts building.
func (m *Miner) SetMobilePacketSink(sink func(pkt *evmsdk.StreamPacket, blockNumber uint64)) {
	m.worker.mobilePacketSink = sink
}

// SetMobileAnchorRoot wires the provider of the committed mobile-registry
// accumulator root the leader stamps into the header when the MobileAnchor
// fork is active (n42 native chain, phase 6c). Must be set before building.
func (m *Miner) SetMobileAnchorRoot(fn func() *types.Hash) {
	m.worker.mobileAnchorRoot = fn
}
