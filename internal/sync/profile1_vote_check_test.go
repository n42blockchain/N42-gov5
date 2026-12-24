// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"errors"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

// p1TestChain is deferredTestChain on a chain config of choice, with every
// block applied.
type p1TestChain struct {
	*deferredTestChain
	cfg *params.ChainConfig
}

func (c *p1TestChain) Config() *params.ChainConfig             { return c.cfg }
func (c *p1TestChain) HasAppliedBlock(types.Hash, uint64) bool { return true }

// GetBlockByHash is asked by the timer of a block that came too early.
func (c *p1TestChain) GetBlockByHash(types.Hash) (block.IBlock, error) { return nil, nil }

func newP1CheckService(cfg *params.ChainConfig, results []deferredResult, notifier *recordingNotifier) (*Service, *p1TestChain) {
	chain := &p1TestChain{deferredTestChain: &deferredTestChain{results: results}, cfg: cfg}
	return &Service{cfg: &config{chain: chain, blockImportNotifier: notifier}}, chain
}

var p1Config = &params.ChainConfig{N42Profile: params.N42Profile1}

// On profile 1 a block that arrived only by an import path is checked after
// it applies, so the engine can vote it (A13, AM23).
func TestProfile1ImportedBlockIsChecked(t *testing.T) {
	notifier := &recordingNotifier{}
	svc, chain := newP1CheckService(p1Config, []deferredResult{{checked: true}}, notifier)
	blk := testBlock(21, types.Hash{0xA1})

	svc.profile1CheckImported(blk)
	if chain.callCount() != 1 || notifier.checkedCount() != 1 {
		t.Fatalf("calls=%d checked=%d, want 1 and 1", chain.callCount(), notifier.checkedCount())
	}
	// A passed block is not verified twice.
	svc.profile1CheckImported(blk)
	if chain.callCount() != 1 {
		t.Fatalf("a passed block was checked again: %d calls", chain.callCount())
	}
}

// A block refused by the check for what it is stays refused: a later import
// path does not re-run the check.
func TestProfile1RefusedBlockStaysRefused(t *testing.T) {
	notifier := &recordingNotifier{}
	svc, chain := newP1CheckService(p1Config, []deferredResult{
		{checked: true, err: errors.New("deferred execution: block 22 exceeds its gas limit at tx 2")},
		{checked: true},
	}, notifier)
	blk := testBlock(22, types.Hash{0xA2})

	svc.deferredCheck(blk)
	svc.profile1CheckImported(blk)
	if chain.callCount() != 1 || notifier.checkedCount() != 0 {
		t.Fatalf("calls=%d checked=%d, want 1 and 0", chain.callCount(), notifier.checkedCount())
	}
}

// Other chains are unchanged: no check after an import.
func TestNonProfileImportedBlockIsNotChecked(t *testing.T) {
	notifier := &recordingNotifier{}
	svc, chain := newP1CheckService(&params.ChainConfig{}, []deferredResult{{checked: true}}, notifier)
	svc.profile1CheckImported(testBlock(23, types.Hash{0xA3}))
	if chain.callCount() != 0 || notifier.checkedCount() != 0 {
		t.Fatalf("calls=%d checked=%d on a non-profile chain", chain.callCount(), notifier.checkedCount())
	}
}

// The refused-verdict memory is a FIFO of maxProfile1Verdicts hashes with no
// TTL. Once a refused block is evicted, an import path checks it again; the
// check of an applied block recomputes the transaction verdict against the
// senders' pre-block state, so it refuses again and the engine is not told
// the block is checked.
func TestProfile1EvictedRefusalIsRefusedAgain(t *testing.T) {
	notifier := &recordingNotifier{}
	refusal := errors.New("deferred execution: block 24 exceeds its gas limit at tx 2")
	svc, chain := newP1CheckService(p1Config, []deferredResult{
		{checked: true, err: refusal},
		{checked: true, err: refusal},
	}, notifier)
	blk := testBlock(24, types.Hash{0xA4})

	svc.deferredCheck(blk)
	for i := 0; i < maxProfile1Verdicts; i++ {
		svc.p1Verdicts.put(types.Hash{0xEE, byte(i), byte(i >> 8)}, true)
	}
	if _, known := svc.p1Verdicts.get(blk.Hash()); known {
		t.Fatal("the refusal was not evicted")
	}
	svc.profile1CheckImported(blk)
	if chain.callCount() != 2 || notifier.checkedCount() != 0 {
		t.Fatalf("calls=%d checked=%d, want 2 and 0", chain.callCount(), notifier.checkedCount())
	}
	if passed, known := svc.p1Verdicts.get(blk.Hash()); !known || passed {
		t.Fatalf("verdict after the re-check: passed=%v known=%v, want a stored refusal", passed, known)
	}
}

// An applied block this node cannot re-check (no changeset kept, e.g. a
// snapshot join's pivot, or pruned) comes back not checked: no verdict is
// stored and the engine is not told the block is checked, so there is no
// pre-import vote. A later import path may try again.
func TestProfile1UncheckedAppliedBlockGetsNoVerdict(t *testing.T) {
	notifier := &recordingNotifier{}
	unchecked := errors.New("deferred execution: applied block cannot be re-checked: no changeset kept for block 24")
	svc, chain := newP1CheckService(p1Config, []deferredResult{
		{checked: false, err: unchecked},
		{checked: false, err: unchecked},
	}, notifier)
	blk := testBlock(24, types.Hash{0xA5})

	svc.profile1CheckImported(blk)
	if _, known := svc.p1Verdicts.get(blk.Hash()); known {
		t.Fatal("an unchecked block left a verdict")
	}
	svc.profile1CheckImported(blk)
	if chain.callCount() != 2 || notifier.checkedCount() != 0 {
		t.Fatalf("calls=%d checked=%d, want 2 and 0", chain.callCount(), notifier.checkedCount())
	}
}

// passedAgainNotifier also hears of blocks that passed earlier.
type passedAgainNotifier struct {
	recordingNotifier
	again []types.Hash
}

func (n *passedAgainNotifier) NotifyBlockPassedEarlier(h block.IHeader) {
	n.again = append(n.again, h.Hash())
}

// A block that passed and arrives again is not checked again, but the engine,
// whose record of the check is bounded, is told once per arrival. A refused
// block is never reported.
func TestProfile1PassedBlockIsReportedAgain(t *testing.T) {
	notifier := &passedAgainNotifier{}
	chain := &p1TestChain{deferredTestChain: &deferredTestChain{results: []deferredResult{
		{checked: true},
		{checked: true, err: errors.New("deferred execution: refused")},
	}}, cfg: p1Config}
	svc := &Service{cfg: &config{chain: chain, blockImportNotifier: notifier}}

	passed, refused := testBlock(25, types.Hash{0xA6}), testBlock(25, types.Hash{0xA7})
	svc.profile1CheckImported(passed)
	svc.profile1CheckImported(refused)
	if len(notifier.again) != 0 {
		t.Fatalf("%d reports on the first arrival, want 0", len(notifier.again))
	}
	svc.profile1CheckImported(passed)
	svc.profile1CheckImported(refused)
	if chain.callCount() != 2 || len(notifier.again) != 1 || notifier.again[0] != passed.Hash() {
		t.Fatalf("calls=%d reports=%x, want 2 calls and one report of %x", chain.callCount(), notifier.again, passed.Hash())
	}
}

// notAppliedP1Chain holds no block as applied (unwound since the check).
type notAppliedP1Chain struct{ *p1TestChain }

func (c *notAppliedP1Chain) HasAppliedBlock(types.Hash, uint64) bool { return false }

// A block that passed but is no longer applied is not reported again.
func TestProfile1PassedBlockNotAppliedIsNotReported(t *testing.T) {
	notifier := &passedAgainNotifier{}
	chain := &notAppliedP1Chain{&p1TestChain{deferredTestChain: &deferredTestChain{results: []deferredResult{{checked: true}}}, cfg: p1Config}}
	svc := &Service{cfg: &config{chain: chain, blockImportNotifier: notifier}}
	blk := testBlock(25, types.Hash{0xA8})
	svc.p1Verdicts.put(blk.Hash(), true)
	svc.profile1CheckImported(blk)
	if len(notifier.again) != 0 || chain.callCount() != 0 {
		t.Fatalf("%d reports, %d checks of a block that is not applied, want none", len(notifier.again), chain.callCount())
	}
}
