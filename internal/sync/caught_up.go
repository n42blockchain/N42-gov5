// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/log"
)

// CaughtUpNotifier is implemented by a BlockImportNotifier that wants to know
// when this node leaves catch-up for live operation (AM42): consensus then
// resets its view timer to the base timeout, votes on a standing proposal, or
// announces its view with a Timeout.
type CaughtUpNotifier interface {
	NotifyCaughtUp()
}

// caughtUpGap is the largest authenticated gap at which a catch-up exit
// counts as reaching the head.
const caughtUpGap = 2

// notifyCaughtUp tells consensus that catch-up ended, when the authenticated
// gap is at most caughtUpGap. Before that it lets the blocks catch-up left
// waiting -- the chain's future queue and the deferred children of the head
// -- import and run their checks, so a proposal for the current view is
// ready to be voted on. Called once per catch-up worker exit and on the S5
// Range -> Live transition.
func (s *Service) notifyCaughtUp(why string) {
	n, ok := s.cfg.blockImportNotifier.(CaughtUpNotifier)
	if !ok || n == nil {
		return
	}
	if gap, _ := s.authenticatedGap(); gap > caughtUpGap {
		return
	}
	if r, ok := s.cfg.chain.(interface{ RetryFutureBlocks() }); ok {
		r.RetryFutureBlocks()
	}
	if head := s.cfg.chain.CurrentBlock(); head != nil {
		s.retryDeferredChildren(head.Hash())
	}
	log.Info("sync: caught up, notifying consensus (AM42)", "why", why)
	n.NotifyCaughtUp()
}

// onFutureInserted is the chain's future-queue insert hook (AM42): a block
// queued as future (its parent was still importing) and inserted later gets
// the same notices as a direct import -- the consensus import notice when it
// is applied, the profile-1 proposal check, and its deferred children.
func (s *Service) onFutureInserted(blk block.IBlock) {
	if blk == nil {
		return
	}
	if n := s.cfg.blockImportNotifier; n != nil && s.blockApplied(blk.Hash(), blk.Number64().Uint64()) {
		n.NotifyBlockImported(blk.Hash(), blk.TxHash())
	}
	s.profile1CheckImported(blk)
	s.retryDeferredChildren(blk.Hash())
}
