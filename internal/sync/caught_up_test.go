// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

type caughtUpChain struct {
	*p1TestChain
	head    block.IBlock
	retries int
}

func (c *caughtUpChain) CurrentBlock() block.IBlock { return c.head }
func (c *caughtUpChain) RetryFutureBlocks()         { c.retries++ }

type caughtUpNotifier struct {
	recordingNotifier
	caughtUp int
}

func (n *caughtUpNotifier) NotifyCaughtUp() { n.caughtUp++ }

func newCaughtUpService(headNumber uint64) (*Service, *caughtUpChain, *caughtUpNotifier) {
	n := &caughtUpNotifier{}
	chain := &caughtUpChain{
		p1TestChain: &p1TestChain{deferredTestChain: &deferredTestChain{results: []deferredResult{{checked: true}}}, cfg: p1Config},
		head:        testBlock(headNumber, types.Hash{0x01}),
	}
	return &Service{cfg: &config{chain: chain, blockImportNotifier: n}}, chain, n
}

// AM42: at the head (gap <= 2) consensus is told once per call, after the
// future queue ran; further behind it is not told.
func TestNotifyCaughtUpOnlyAtHead(t *testing.T) {
	svc, chain, n := newCaughtUpService(100)
	svc.verifiedCommitTarget.Store(102)
	svc.notifyCaughtUp("test")
	if n.caughtUp != 1 || chain.retries != 1 {
		t.Fatalf("at head: caughtUp=%d retries=%d, want 1 and 1", n.caughtUp, chain.retries)
	}
	svc.verifiedCommitTarget.Store(110)
	svc.notifyCaughtUp("test")
	if n.caughtUp != 1 {
		t.Fatalf("notified with a gap of 10 (%d)", n.caughtUp)
	}
	// A notifier without the method is simply skipped.
	svc.cfg.blockImportNotifier = &recordingNotifier{}
	svc.verifiedCommitTarget.Store(100)
	svc.notifyCaughtUp("test")
}

// AM42: a block the future queue inserts gets the import notice and the
// profile-1 proposal check, as a direct import does.
func TestFutureInsertedBlockIsNotifiedAndChecked(t *testing.T) {
	svc, chain, n := newCaughtUpService(100)
	blk := testBlock(101, types.Hash{0xB1})
	svc.onFutureInserted(blk)
	if n.imported != 1 || chain.callCount() != 1 || n.checkedCount() != 1 {
		t.Fatalf("imported=%d checks=%d notifiedChecked=%d, want 1/1/1", n.imported, chain.callCount(), n.checkedCount())
	}
}
