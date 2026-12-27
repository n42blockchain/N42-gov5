// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/internal/frame/frametest"
	"github.com/n42blockchain/N42/internal/frame/store"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// TestLagPipelineCloseDropsAheadRun: a block that runs ahead when the chain
// closes is never imported; Close drops the run and ends its transaction.
func TestLagPipelineCloseDropsAheadRun(t *testing.T) {
	const (
		frames   = 4
		perFrame = 100
	)
	defer SetFrameBlocksForTest(true)()
	defer block.SetVoteOnAvailabilityForTest(true)()
	defer block.SetDeferredDepthForTest(2, 0)()
	defer commitment.SetQMDBStateReadModeForTest(commitment.QMDBReadOn)()
	defer SetLagPipelineForTest(true)()
	prevWait := lagPipeChildWaitForTest
	lagPipeChildWaitForTest = 2 * time.Second
	defer func() { lagPipeChildWaitForTest = prevWait }()
	prevGas := lagChainGasLimit
	lagChainGasLimit = 1_000_000_000
	defer func() { lagChainGasLimit = prevGas }()

	keys := frametest.Keys(t, 65, 91)
	lc := newLagChainKeys(t, keys[1:])
	lc.bc.SetParallelEVM(true)
	st := store.NewWithKeep(64<<20, 16)
	lc.bc.SetFrameStore(st)
	fb := frametest.NewBuilder(keys[0], lc.cfg.ChainID, keys[1:])

	waitLag := func(n uint64) {
		t.Helper()
		require.Eventually(t, func() bool {
			_, last, _ := lc.bc.LagStats()
			return last >= n
		}, 60*time.Second, time.Millisecond, "lag executor never reached %d", n)
	}
	type frameSet struct {
		raws   [][]byte
		hashes []types.Hash
	}
	newFrames := func() frameSet {
		raws, hashes, _ := fb.Frames(t, frames, perFrame)
		for i := range raws {
			require.True(t, st.Put(hashes[i], raws[i]))
		}
		return frameSet{raws, hashes}
	}
	build := func(parent *block.Header, fs frameSet, dt uint64) *block.Block {
		hdr := &block.Header{ParentHash: parent.Hash(), Number: parent.Number.Clone(), GasLimit: parent.GasLimit,
			Time: parent.Time + dt, BaseFee: parent.BaseFee, Difficulty: parentDifficulty(parent),
			Coinbase: types.HexToAddress("0x1111111111111111111111111111111111111111")}
		hdr.Number.AddUint64(hdr.Number, 1)
		if bf := misc.CalcBaseFee(lc.cfg, parent); bf != nil {
			hdr.BaseFee.SetFromBig(bf)
		}
		rtx, err := lc.db.BeginRo(lc.bc.ctx)
		require.NoError(t, err)
		res, _, err := lc.bc.LaggedExecutedResult(rtx, hdr, nil)
		rtx.Rollback()
		require.NoError(t, err)
		hdr.Root, hdr.ReceiptHash, hdr.Bloom, hdr.GasUsed = res.Root, res.ReceiptHash, res.Bloom, res.GasUsed
		hdr.SetFrameTxRoot(block.FrameTxRoot(fs.hashes))
		return overWire(t, block.NewLaggedBlock(hdr, fs.hashes, fs.raws))
	}
	check := func(b *block.Block) {
		t.Helper()
		checked, retry, err := lc.bc.CheckDeferredBlock(b)
		require.True(t, checked)
		require.False(t, retry)
		require.NoError(t, err, "availability check of block %d", b.Number64().Uint64())
	}

	genesis := lc.bc.genesisBlock.Header().(*block.Header)
	b1 := build(genesis, newFrames(), 10)
	check(b1)
	b2 := build(b1.Header().(*block.Header), newFrames(), 10)
	check(b2)
	waitLag(1)

	b3 := build(b2.Header().(*block.Header), newFrames(), 10)
	var hit atomic.Bool
	lagPipeAheadStartedForTest = func(child *block.Block) {
		if child.Hash() == b3.Hash() && hit.CompareAndSwap(false, true) {
			lc.bc.StopInsert() // what Close does first
		}
	}
	defer func() { lagPipeAheadStartedForTest = nil }()
	check(b3)
	require.Eventually(t, hit.Load, 10*time.Second, time.Millisecond)
	lc.bc.lagPipe.mu.Lock()
	held := lc.bc.lagPipe.spec != nil || lc.bc.lagPipe.next != nil
	lc.bc.lagPipe.mu.Unlock()
	require.True(t, held, "no ahead run was waiting at the close")
	require.NoError(t, lc.bc.Close())
	_, _, _, open := lc.bc.LagPipelineStats()
	require.Zero(t, open, "Close left an ahead run's read transaction open: the store's close waits for it")
}
