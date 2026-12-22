// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/frame/store"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/state"
)

// The miner's half of a draft (N42_K1_PIPELINE, internal/k1_draft.go): it
// builds block N, without the result fields, when N-1 is queued for
// execution here and this node expects to lead N, and seals N from it once
// N-1's result is known. Until the seal the draft only reads: the frame
// store, the in-flight set, the pool and the local frames' sequence are
// changed by commitDraft, in the build that seals the block.

// leadPredictor is the engine's guess whether this node proposes the child
// of parent.
type leadPredictor interface {
	ExpectsToLeadChildOf(parent *block.Header) bool
}

// minerDraft is one draft and the picks it was built from.
type minerDraft struct {
	parent types.Hash
	done   chan struct{} // closes when the build ended

	// Set before done closes; d is nil when no draft came of it.
	d         *internal.Draft
	locals    []localFrame
	localSeq  uint64 // the local sequence the frames were numbered from
	local, gw framePick
	hashes    []types.Hash
	raws      [][]byte
}

type minerDrafts struct {
	mu  sync.Mutex
	cur *minerDraft
}

// attachDrafts makes the chain offer every queued block as a draft's parent.
func (w *worker) attachDrafts() {
	bc, ok := w.chain.(*internal.BlockChain)
	if !ok || !block.K1Pipeline() {
		return
	}
	if _, ok := w.engine.(leadPredictor); !ok {
		return
	}
	bc.SetDraftHook(w.buildDraft)
}

// buildDraft builds the draft of parent's child, if this node expects to
// lead it.
func (w *worker) buildDraft(parent *block.Block) {
	ph, ok := parent.Header().(*block.Header)
	lp, ok2 := w.engine.(leadPredictor)
	if !ok || !ok2 || !w.isRunning() || !w.lagBuildEnabled() || !lp.ExpectsToLeadChildOf(ph) ||
		w.firstSealedOnParent(parent.Hash()) != nil {
		return
	}
	md := &minerDraft{parent: parent.Hash(), done: make(chan struct{})}
	w.drafts.mu.Lock()
	if cur := w.drafts.cur; cur != nil && cur.parent == md.parent {
		select {
		case <-cur.done:
			if cur.d != nil && w.chain.(*internal.BlockChain).DraftLive(cur.d) {
				w.drafts.mu.Unlock()
				return
			}
		default:
			w.drafts.mu.Unlock()
			return
		}
	}
	w.drafts.cur = md
	w.drafts.mu.Unlock()
	defer close(md.done)
	defer func() {
		if r := recover(); r != nil {
			log.Errorf("panic building a draft: %v\nstack: %s", r, debug.Stack())
		}
	}()
	if err := w.fillDraft(md, ph); err != nil {
		log.Debug("miner: no draft", "parent", md.parent.Hex()[:12], "err", err)
	}
}

// fillDraft picks md's frames, fixes its header and hands it to the chain.
func (w *worker) fillDraft(md *minerDraft, parent *block.Header) error {
	begun := time.Now()
	bc := w.chain.(*internal.BlockChain)
	w.mu.RLock()
	coinbase := w.coinbase
	w.mu.RUnlock()
	header, err := w.laggedHeader(parent, begun.Unix(), coinbase)
	if err != nil {
		return err
	}
	w.stampMobileRoot(header)
	tx, err := w.chain.DB().BeginRo(w.ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	st := bc.FrameStore()
	inFlight := bc.FramesInFlight()
	budget := fillGasBudget(header.GasLimit)
	maxFrames := frameBlockMaxFrames()
	var own types.Address
	md.localSeq = w.localFrames.seq.Load()
	md.locals, own = w.planLocalFrames(header, state.NewPlainStateReader(tx), inFlight, budget, maxFrames, md.localSeq)
	for _, f := range md.locals {
		md.local.hashes = append(md.local.hashes, f.hash)
		md.local.raws = append(md.local.raws, f.raw)
		md.local.gas += f.gas
		md.local.txs += len(f.txs)
	}
	md.gw = w.scanGatewayFrames(bc, tx, parent.Hash(), parent.Number.Uint64(), st, inFlight, own,
		budget-md.local.gas, maxFrames-len(md.local.hashes))
	md.hashes = append(append([]types.Hash(nil), md.local.hashes...), md.gw.hashes...)
	md.raws = append(append([][]byte(nil), md.local.raws...), md.gw.raws...)
	if len(md.hashes) == 0 {
		return errors.New("no frames")
	}
	blk, err := w.assembleLagged(header, md.hashes, md.raws)
	if err != nil {
		return err
	}
	d, err := bc.StartDraft(blk, begun)
	if err != nil {
		return err
	}
	md.d = d
	log.Info("miner: draft built", "n", header.Number.Uint64(), "parent", md.parent.Hex()[:12], "frames", len(md.hashes),
		"localFrames", len(md.locals), "txs", md.local.txs+md.gw.txs, "held", md.gw.held, "capped", md.gw.capped,
		"took", time.Since(begun), "tMs", time.Now().UnixMilli())
	return nil
}

// planLocalFrames is fillLocalFrames without its effects: it packs the
// frames the pool gives the next block, numbered from seq on, and leaves the
// store, the sequence and the bookkeeping to commitDraft.
func (w *worker) planLocalFrames(header *block.Header, reader state.StateReader, inFlight func(types.Hash) bool,
	budget uint64, maxFrames int, seq uint64) ([]localFrame, types.Address) {
	s := w.localFrames.signer.Load()
	if s == nil || w.txsPool == nil || maxFrames <= 0 {
		return nil, types.Address{}
	}
	pending := w.pendingForFrames(reader)
	if len(pending) == 0 {
		return nil, s.Address
	}
	frames, err := packLocalFrames(s, func() uint64 { seq++; return seq }, pending, header.BaseFee, min(framePoolGas(header.GasLimit), budget))
	if err != nil {
		log.Warn("miner: draft local frames not built", "n", header.Number.Uint64(), "err", err)
	}
	for i := range frames {
		if i == maxFrames || (inFlight != nil && inFlight(frames[i].hash)) {
			return frames[:i], s.Address
		}
	}
	return frames, s.Address
}

// scanGatewayFrames is pickGatewayFramesOnce without its effects.
func (w *worker) scanGatewayFrames(bc *internal.BlockChain, tx kv.Getter, parentHash types.Hash, parentNumber uint64,
	st *store.Store, inFlight func(types.Hash) bool, exclude types.Address, budget uint64, maxFrames int) framePick {
	if internal.OrphanReinjectOn() {
		if onChain, ok := bc.ChainFramesAbove(tx, parentHash, parentNumber, w.ownSealed); ok {
			return scanFramesOnChain(st, onChain, exclude, budget, maxFrames)
		}
	}
	return scanFramesReady(st, inFlight, exclude, budget, maxFrames)
}

// takeDraft returns the draft built on parent, waiting for one being built,
// or nil.
func (w *worker) takeDraft(parent types.Hash) *minerDraft {
	if !block.K1Pipeline() {
		return nil
	}
	w.drafts.mu.Lock()
	md := w.drafts.cur
	w.drafts.mu.Unlock()
	if md == nil || md.parent != parent {
		return nil
	}
	select {
	case <-md.done:
	case <-w.ctx.Done():
		return nil
	}
	if md.d == nil {
		return nil
	}
	return md
}

// commitDraft makes the block header describes from md, or returns nil (md
// is then dropped) when it cannot: the header differs from the draft's in
// something the execution reads, or a frame of the draft is no longer free.
// On success the draft's local frames are in the store.
func (w *worker) commitDraft(bc *internal.BlockChain, tx kv.Getter, md *minerDraft, header, parent *block.Header) block.IBlock {
	blk, err := w.assembleLagged(block.CopyHeader(header), md.hashes, md.raws)
	if err != nil {
		bc.DropDraftEnv(md.d)
		return nil
	}
	if ok, why := bc.DraftMatches(md.d, blk); !ok {
		log.Info("miner: draft not used", "n", header.Number.Uint64(), "why", why)
		bc.DropDraftEnv(md.d)
		return nil
	}
	if err := w.claimDraftFrames(bc, tx, md, header.Number.Uint64(), parent); err != nil {
		log.Info("miner: draft not used", "n", header.Number.Uint64(), "why", err)
		bc.DropDraftFrames(md.d)
		return nil
	}
	return blk
}

// claimDraftFrames checks that md's gateway frames are still what a build on
// parent may take and puts its local frames into the store.
func (w *worker) claimDraftFrames(bc *internal.BlockChain, tx kv.Getter, md *minerDraft, number uint64, parent *block.Header) error {
	st := bc.FrameStore()
	taken := func(h types.Hash) bool { return st.Included(h) }
	inFlight := bc.FramesInFlight()
	onChain, walked := map[types.Hash]struct{}(nil), false
	if internal.OrphanReinjectOn() {
		onChain, walked = bc.ChainFramesAbove(tx, parent.Hash(), parent.Number.Uint64(), w.ownSealed)
	}
	if walked {
		// As the pick: only this chain's frames and the committed ones.
		taken = func(h types.Hash) bool { _, on := onChain[h]; return on || st.IsCommitted(h) }
	} else {
		included := taken
		taken = func(h types.Hash) bool { return inFlight(h) || included(h) }
	}
	for _, h := range md.gw.hashes {
		if !st.Has(h) || taken(h) {
			return fmt.Errorf("frame %x is no longer free", h[:6])
		}
	}
	for _, h := range md.local.hashes {
		if inFlight(h) || st.Included(h) {
			return fmt.Errorf("local frame %x is no longer free", h[:6])
		}
	}
	n := uint64(len(md.locals))
	if n == 0 {
		return nil
	}
	if !w.localFrames.seq.CompareAndSwap(md.localSeq, md.localSeq+n) {
		return errors.New("the local frame sequence moved")
	}
	for _, f := range md.locals {
		if !w.admitLocalFrame(st, f, number) {
			return fmt.Errorf("local frame %x refused by the store", f.hash[:6])
		}
	}
	return nil
}

// draftOf returns md's draft; md may be nil.
func (md *minerDraft) draftOf() *internal.Draft {
	if md == nil {
		return nil
	}
	return md.d
}

// dropUnsealedDraft drops the draft on parent when it is still live: the
// block sealed on parent was not made from it, or was not kept.
func (w *worker) dropUnsealedDraft(parent types.Hash) {
	bc, ok := w.chain.(*internal.BlockChain)
	if !ok || !block.K1Pipeline() {
		return
	}
	w.drafts.mu.Lock()
	md := w.drafts.cur
	w.drafts.mu.Unlock()
	if md == nil || md.parent != parent {
		return
	}
	select {
	case <-md.done:
		bc.DropDraftNotSealed(md.d)
	default:
	}
}

// assembleLagged assembles a frame block without executing it.
func (w *worker) assembleLagged(header *block.Header, hashes []types.Hash, raws [][]byte) (*block.Block, error) {
	if len(hashes) > 0 {
		// An empty build is an ordinary empty block (block.NewLaggedBlock).
		header.SetFrameTxRoot(block.FrameTxRoot(hashes))
	}
	ib, err := w.engine.(frameAssembler).AssembleWithoutExecution(w.chain, header, hashes, raws)
	if err != nil {
		return nil, err
	}
	blk, ok := ib.(*block.Block)
	if !ok {
		return nil, fmt.Errorf("lag build: assembled a %T", ib)
	}
	return blk, nil
}
