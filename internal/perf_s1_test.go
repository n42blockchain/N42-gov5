// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

// TestPerfS1AvailabilityWithoutFrames: with S1 on a light node votes on a
// block whose frames it does not hold; every other check still refuses.
func TestPerfS1AvailabilityWithoutFrames(t *testing.T) {
	defer block.SetDeferredDepthForTest(2, 0)()
	defer block.SetVoteOnAvailabilityForTest(true)()
	c := newAvailChain(t)
	absent := []types.Hash{{0x91}, {0x92}}

	// S1 off: a missing frame still asks for a retry (behaviour unchanged).
	c.bc.SetE1SourceForTest("http://127.0.0.1:1")
	off := c.child(gResult(c.g), absent)
	if _, retry, err := c.bc.CheckDeferredBlock(off); !retry || !errors.Is(err, ErrFramesUnavailable) {
		t.Fatalf("S1 off: retry=%v err=%v", retry, err)
	}

	defer SetPerfS1ForTest(true)()
	blk := c.child(gResult(c.g), absent)
	if checked, retry, err := c.bc.CheckDeferredBlock(blk); !checked || retry || err != nil {
		t.Fatalf("S1 on: checked=%v retry=%v err=%v", checked, retry, err)
	}
	if c.bc.AvailableBlock(blk.Hash()) == nil || !c.bc.LagImportQueued(blk.Hash()) {
		t.Fatal("block must be available and queued")
	}

	// A frame list that is not the header's TxHash root.
	bad := c.child(gResult(c.g), absent)
	bad.Body().(*block.Body).FrameHashes = []types.Hash{absent[1], absent[0]}
	if _, retry, err := c.bc.CheckDeferredBlock(bad); err == nil || retry {
		t.Fatalf("wrong TxHash root: retry=%v err=%v", retry, err)
	}

	// A wrong lagged result.
	wrong := gResult(c.g)
	wrong.Root = types.Hash{0xEE}
	if _, retry, err := c.bc.CheckDeferredBlock(c.child(wrong, absent)); err == nil || retry {
		t.Fatalf("wrong lagged result: retry=%v err=%v", retry, err)
	}

	// An unknown parent waits.
	res := gResult(c.g)
	oh := &block.Header{Number: uint256.NewInt(12), Time: 1001, ParentHash: types.Hash{0x77}, GasLimit: 1 << 30,
		Difficulty: uint256.NewInt(0), Root: res.Root, ReceiptHash: res.ReceiptHash, Bloom: res.Bloom, GasUsed: res.GasUsed}
	orphan := block.NewFrameBlockFromReceipt(oh, absent, nil, nil, nil).(*block.Block)
	if _, retry, err := c.bc.CheckDeferredBlock(orphan); !retry || err == nil {
		t.Fatalf("unknown parent: retry=%v err=%v", retry, err)
	}
}

// TestPerfS1NotOnFullNode: the env alone changes nothing on a node that is
// not light.
func TestPerfS1NotOnFullNode(t *testing.T) {
	defer block.SetDeferredDepthForTest(2, 0)()
	defer block.SetVoteOnAvailabilityForTest(true)()
	defer SetPerfS1ForTest(true)()
	c := newAvailChain(t)
	blk := c.child(gResult(c.g), []types.Hash{{0x91}})
	if _, retry, err := c.bc.CheckDeferredBlock(blk); !retry || !errors.Is(err, ErrFramesUnavailable) {
		t.Fatalf("full node: retry=%v err=%v", retry, err)
	}
}

func TestPerfS1RefusesProfile1AndChain94(t *testing.T) {
	cfg := func(id int64, profile uint64) *params.ChainConfig {
		return &params.ChainConfig{ChainID: big.NewInt(id), N42Profile: profile}
	}
	func() {
		defer SetPerfS1ForTest(false)()
		if err := checkPerfS1Config(cfg(94, 1)); err != nil {
			t.Fatalf("env unset must not refuse: %v", err)
		}
	}()
	defer SetPerfS1ForTest(true)()
	if err := checkPerfS1Config(cfg(5, 1)); err == nil {
		t.Fatal("Profile-1 genesis must be refused")
	}
	if err := checkPerfS1Config(cfg(94, 0)); err == nil {
		t.Fatal("chain 94 must be refused")
	}
	if err := checkPerfS1Config(cfg(5, 0)); err != nil {
		t.Fatalf("other chain: %v", err)
	}
}
