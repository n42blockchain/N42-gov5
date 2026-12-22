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

package miner

import (
	"errors"
	"fmt"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// Leader build under deferred depth k > 1 (docs/QS_MULTI_MILLION_DESIGN.md
// P2a item c). The leader fills frames and proposes without executing them:
// the header carries this node's executed result of block N-k (the lag gate
// in the consensus service waits for it), the body the frame hashes picked
// in arrival order, and the block is executed later by the chain's lag
// executor like any follower's. Frames are atomic and the skip rule settles
// stale or unfunded transactions at execution on every node alike, so the
// fill does not pre-execute: the per-transaction pre-check of section 5.2
// would only decide which whole frames to take, and taking them in arrival
// order is what keeps each sender's nonces contiguous. The pool's own
// transactions (local frames) are trimmed against the latest executed state
// and against the local frames still in flight in unexecuted blocks.

// frameAssembler builds a frame block without execution (the HotStuff
// adapter).
type frameAssembler interface {
	AssembleWithoutExecution(chain consensus.ChainHeaderReader, header *block.Header, frameHashes []types.Hash, frameData [][]byte) (block.IBlock, error)
}

// availabilityNotifier tells the engine this node holds its own unexecuted
// block (the leader's Round-2 gate under vote on availability).
type availabilityNotifier interface {
	NotifyBlockAvailable(hash, parent types.Hash)
}

// lagBuildEnabled reports whether this worker builds without executing:
// deferred depth above 1 (or the depth-1 pipeline), frame blocks on, a frame store attached and an
// engine that can assemble a frame block.
func (w *worker) lagBuildEnabled() bool {
	if !block.LagBuild() || !internal.FrameBlocksEnabled() {
		return false
	}
	bc, ok := w.chain.(*internal.BlockChain)
	if !ok || bc.FrameStore() == nil {
		return false
	}
	_, ok = w.engine.(frameAssembler)
	return ok
}

// ownSealedHeader resolves a header this node sealed and has not written.
func (w *worker) ownSealedHeader(hash types.Hash) *block.Header {
	if b := w.ownSealed(hash); b != nil {
		h, _ := b.Header().(*block.Header)
		return h
	}
	return nil
}

// laggedExecutedResult is the executed result a header built on
// header.ParentHash must carry at the depth that applies to it: the
// parent's at depth 1 (parentExecutedResult), else the block the lag
// reports, from this node's own sealed results or the store. The depth-1
// pipeline takes the second path too: its parent's result is known in
// memory before its write is durable, as the gate (LagReady) saw it.
func (w *worker) laggedExecutedResult(tx kv.Getter, header *block.Header) (rawdb.ExecutedResult, error) {
	if block.DeferredDepthAt(header.Number.Uint64()) <= 1 && !block.K1Pipeline() {
		return w.parentExecutedResult(tx, header)
	}
	bc, ok := w.chain.(*internal.BlockChain)
	if !ok {
		return w.parentExecutedResult(tx, header)
	}
	target, err := bc.LaggedTarget(tx, header, w.ownSealedHeader)
	if err != nil {
		return rawdb.ExecutedResult{}, err
	}
	w.mu.RLock()
	r, ok := w.sealedExec[target.Hash()]
	w.mu.RUnlock()
	if ok {
		return r, nil
	}
	return bc.ExecutedOrSeededResult(tx, target)
}

// commitWorkLagged builds, seals and proposes a frame block on parentHash
// without executing it.
func (w *worker) commitWorkLagged(parentHash types.Hash, timestamp int64, triggerAt time.Time) error {
	start := time.Now()
	bc := w.chain.(*internal.BlockChain)
	w.mu.RLock()
	coinbase := w.coinbase
	w.mu.RUnlock()
	if w.isRunning() && coinbase == (types.Address{}) {
		return errors.New("coinbase is empty")
	}
	var parent *block.Header
	if parentHash == (types.Hash{}) {
		if cur := w.chain.CurrentBlock(); cur != nil {
			parent, _ = cur.Header().(*block.Header)
		}
	} else if parent = w.ownSealedHeader(parentHash); parent == nil {
		if h, _ := bc.GetHeaderByHash(parentHash); h != nil {
			parent, _ = h.(*block.Header)
		}
	}
	if parent == nil || parent.Number == nil {
		return fmt.Errorf("lag build: parent %x not known", parentHash[:8])
	}
	header, err := w.laggedHeader(parent, timestamp, coinbase)
	if err != nil {
		return err
	}
	number := header.Number.Uint64()
	if err := w.paceBlock(number); err != nil {
		return err
	}
	tFill := time.Now()
	tx, err := w.chain.DB().BeginRo(w.ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := w.laggedExecutedResult(tx, header)
	if err != nil {
		// The consensus lag gate admits the build only once the block the
		// header reports is executed here; this is a race with a reorg.
		return fmt.Errorf("lag build: deferred execution: %w", err)
	}
	header.Root, header.ReceiptHash, header.Bloom, header.GasUsed = res.Root, res.ReceiptHash, res.Bloom, res.GasUsed
	w.stampMobileRoot(header)

	st := bc.FrameStore()
	var (
		iblock    block.IBlock
		local, gw framePick
		hashes    []types.Hash
	)
	md := w.takeDraft(parent.Hash())
	if md != nil {
		if iblock = w.commitDraft(bc, tx, md, header, parent); iblock == nil {
			md = nil
		}
	}
	if md != nil {
		// N42_K1_PIPELINE: the block is the draft that runs already.
		md.gw.settle(st)
		st.Claim(md.hashes)
		local, gw, hashes = md.local, md.gw, md.hashes
		gw.wait.headSeat = -1
	} else {
		env := &environment{coinbase: coinbase, header: header}
		budget := fillGasBudget(header.GasLimit)
		inFlight := bc.FramesInFlight()
		maxFrames := frameBlockMaxFrames()
		// Pool transactions against the latest executed state; the ones a
		// local frame of an unexecuted block holds are left out.
		ibs := state.New(state.NewPlainStateReader(tx))
		var own types.Address
		local, own = w.fillLocalFrames(env, ibs, st, inFlight, budget, maxFrames)
		gw = w.pickGatewayFrames(bc, tx, parent.Hash(), parent.Number.Uint64(), st, inFlight, own, budget-local.gas, maxFrames-len(local.hashes))
		hashes = append(local.hashes, gw.hashes...)
		if iblock, err = w.assembleLagged(header, hashes, append(local.raws, gw.raws...)); err != nil {
			return err
		}
	}
	dFill := time.Since(tFill)
	bc.MarkFramesInFlight(hashes, number)
	w.markLocalFramesInFlight(local.hashes, number)
	heldN, heldFilled := countHeldBuild(gw)
	ss := st.Stats()
	log.Info("miner: lag build", "n", number, "parent", parent.Hash().Hex()[:12], "frames", len(hashes),
		"localFrames", len(local.hashes), "txs", local.txs+gw.txs, "gasEst", local.gas+gw.gas,
		"reports", number-uint64(block.DeferredDepthAt(number)), "fill", dFill, "total", time.Since(start),
		"storeFrames", st.Len(), "heldGateways", gw.held, "heldReady", gw.heldReady, "heldUnready", gw.heldUnready,
		"capped", gw.capped, "hurried", gw.hurried, "heldBuilds", heldN, "heldFilled", heldFilled,
		"storePinned", ss.Pending, "storeCommitted", ss.Committed, "storeWithSenders", ss.WithSenders, "storeBytes", ss.Bytes,
		"scanned", gw.scanned, "skipped", gw.skipped,
		"headAgeUs", gw.wait.headAge.Microseconds(), "headRunning", gw.wait.headRunning, "headClaimed", gw.wait.claimed, "headSeat", gw.wait.headSeat,
		"heldWaitUs", gw.wait.waited.Microseconds(), "heldRepicks", gw.wait.repicks, "heldLocal", gw.wait.local,
		"heldGain", gw.wait.gained, "heldExpired", gw.wait.expired, "draft", md != nil, "tMs", time.Now().UnixMilli())

	select {
	case w.taskCh <- &task{block: iblock, createdAt: time.Now(), lagged: true, draft: md.draftOf(), buildBeginAt: start, triggerAt: triggerAt}:
	case <-w.ctx.Done():
		return w.ctx.Err()
	}
	return nil
}

// laggedHeader is the header of parent's child, without the result fields,
// the mobile registry root and the transactions root.
func (w *worker) laggedHeader(parent *block.Header, timestamp int64, coinbase types.Address) (*block.Header, error) {
	header := &block.Header{
		ParentHash: parent.Hash(),
		Coinbase:   coinbase,
		Number:     new(uint256.Int).AddUint64(parent.Number, 1),
		GasLimit:   CalcGasLimit(parent.GasLimit, w.minerConf.GasCeil),
		Time:       uint64(timestamp),
		Difficulty: uint256.NewInt(0),
		BaseFee:    uint256.NewInt(0),
	}
	if parent.Time >= header.Time {
		header.Time = parent.Time + 1
	}
	if w.chainConfig.IsLondon(header.Number.Uint64()) {
		header.BaseFee, _ = uint256.FromBig(misc.CalcBaseFee(w.chainConfig, parent))
		if !w.chainConfig.IsLondon(parent.Number.Uint64()) {
			header.GasLimit = CalcGasLimit(parent.GasLimit*params.ElasticityMultiplier, w.minerConf.GasCeil)
		}
	}
	if err := w.engine.Prepare(w.chain, header); err != nil {
		return nil, fmt.Errorf("lag build: prepare: %w", err)
	}
	return header, nil
}

// stampMobileRoot stamps the committed mobile registry root where the fork
// asks for it.
func (w *worker) stampMobileRoot(header *block.Header) {
	if w.mobileAnchorRoot != nil && w.chainConfig.IsMobileRegistryRootInHeader(header.Time) {
		header.MobileRegistryRoot = w.mobileAnchorRoot()
	}
}

// finishLaggedSeal hands a sealed block built without execution to the
// network and to consensus, and to the chain's lag executor to execute.
func (w *worker) finishLaggedSeal(blk block.IBlock, sealhash types.Hash, task *task) {
	bc, ok := w.chain.(*internal.BlockChain)
	concrete, ok2 := blk.(*block.Block)
	if !ok || !ok2 {
		return
	}
	// N42_K1_PIPELINE: the block's draft runs already; the run is the block's
	// from here on.
	bound := bc.BindDraft(task.draft, concrete)
	bc.RememberAvailable(concrete)
	// N42_OWN_BLOCK_PREP: the preparation a foreign block gets at its
	// availability check starts here, before the push and the queueing.
	ownPrep := !bound && bc.PrepareOwnBlock(concrete)
	tPush := time.Now()
	if err := w.chain.SealedBlock(blk); err != nil {
		log.Warn("miner: lag block push failed", "err", err)
	}
	dPush := time.Since(tPush)
	if an, ok := w.engine.(availabilityNotifier); ok {
		an.NotifyBlockAvailable(blk.Hash(), blk.ParentHash())
	}
	if bsn, ok := w.engine.(blockSealNotifier); ok {
		bsn.NotifyBlockSealed(blk.Hash(), blk.TxHash())
	}
	// The leader's own block reaches its lag executor in process: no
	// network round trip and no availability check (handoff=local);
	// handoffLag runs from the build's start to the enqueue.
	bc.EnqueueLagImport(concrete)
	tEnq := time.Now()
	w.mu.Lock()
	delete(w.pendingTasks, sealhash)
	w.mu.Unlock()
	var handoffLag time.Duration
	if !task.buildBeginAt.IsZero() {
		handoffLag = tEnq.Sub(task.buildBeginAt)
	}
	log.Info("miner: lag block sealed and proposed", "n", blk.Number64().Uint64(), "hash", blk.Hash().Hex()[:12],
		"push", dPush, "total", time.Since(task.createdAt), "handoff", "local", "handoffLag", handoffLag,
		"sealToEnqueue", tEnq.Sub(task.createdAt), "ownPrep", ownPrep, "draft", bound, "tMs", time.Now().UnixMilli())
}

// markLocalFramesInFlight records the pool transactions of local frames a
// block at number took, so later builds leave them out until that block is
// committed (lag mode: the pool only drops them on the head move after
// execution).
func (w *worker) markLocalFramesInFlight(frames []types.Hash, number uint64) {
	if len(frames) == 0 {
		return
	}
	lf := &w.localFrames
	lf.mu.Lock()
	defer lf.mu.Unlock()
	if lf.inFlightTxs == nil {
		lf.inFlightTxs = make(map[types.Hash]uint64)
	}
	for _, f := range frames {
		for _, h := range lf.txsOf[f] {
			lf.inFlightTxs[h] = number
		}
	}
}

// dropInFlightPending removes from pending the leading transactions of each
// account that a local frame of an unexecuted block holds, and forgets the
// entries at or below the committed height (committed: the pool drops them
// itself; orphaned: their transactions are due again).
func (w *worker) dropInFlightPending(pending map[types.Address][]*transaction.Transaction, committed uint64) int {
	lf := &w.localFrames
	lf.mu.Lock()
	defer lf.mu.Unlock()
	for h, n := range lf.inFlightTxs {
		if n <= committed {
			delete(lf.inFlightTxs, h)
		}
	}
	if len(lf.inFlightTxs) == 0 {
		return 0
	}
	dropped := 0
	for addr, txs := range pending {
		i := 0
		for i < len(txs) {
			if _, ok := lf.inFlightTxs[txs[i].Hash()]; !ok {
				break
			}
			i++
		}
		if i == 0 {
			continue
		}
		dropped += i
		if i == len(txs) {
			delete(pending, addr)
		} else {
			pending[addr] = txs[i:]
		}
	}
	return dropped
}
