// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// fetchOnMissGrace is how long a follower waits for the direct push of a
// proposed block it does not hold before fetching it: the push grace's
// counterpart. Zero (fetch at once) unless the leader sends the Proposal
// without a push grace.
func fetchOnMissGrace() time.Duration {
	if proposalPushGrace() == 0 {
		return 100 * time.Millisecond
	}
	return 0
}

// scheduleFetchOnMiss fetches hash after d unless, by then, the block has
// arrived (held available or imported) or the view moved on. A block whose
// push is still in the push handler (its availability check and body sync
// under way) is looked at again after another d instead of fetched.
func (s *Service) scheduleFetchOnMiss(hash types.Hash, d time.Duration) {
	time.AfterFunc(d, func() {
		if (s.ctx != nil && s.ctx.Err() != nil) || s.blockFetcher == nil || s.availableHere(hash) {
			return
		}
		s.pendingMu.Lock()
		_, pending := s.pendingExecutions[hash]
		s.pendingMu.Unlock()
		if !pending {
			return
		}
		if s.blockArriving(hash) {
			s.scheduleFetchOnMiss(hash, d)
			return
		}
		s.blockFetcher.FetchBlockByHash(hash)
	})
}

// legacyProposalPushGrace is the pause the leader takes between handing its
// sealed block to the direct push and publishing the Proposal, when the vote
// waits for the block.
const legacyProposalPushGrace = 50 * time.Millisecond

// proposalPushGrace is how long the leader holds a Proposal after the block's
// direct push was dispatched. Under vote on availability it is zero: a
// follower votes on the EventBlockChecked / header-known events whichever of
// the Proposal and the push lands first (processProposal defers the vote,
// onBlockChecked casts it), so the pause only added a fixed 50 ms to every
// view's Round 1 (the r1kth floor of 55 ms measured on empty blocks).
// N42_PROPOSAL_PUSH_GRACE_MS (perf-only) overrides both modes (0 = no pause).
func proposalPushGrace() time.Duration {
	if ms, ok := proposalPushGraceEnv(); ok {
		return time.Duration(ms) * time.Millisecond
	}
	if block.VoteOnAvailability() {
		return 0
	}
	return legacyProposalPushGrace
}

var (
	proposalPushGraceOnce sync.Once
	proposalPushGraceMs   int64
	proposalPushGraceSet  bool
)

func proposalPushGraceEnv() (int64, bool) {
	proposalPushGraceOnce.Do(func() {
		v := os.Getenv("N42_PROPOSAL_PUSH_GRACE_MS")
		if v == "" {
			return
		}
		ms, err := strconv.ParseInt(v, 10, 64)
		if err != nil || ms < 0 {
			log.Warn("ignoring invalid N42_PROPOSAL_PUSH_GRACE_MS", "value", v)
			return
		}
		proposalPushGraceMs, proposalPushGraceSet = ms, true
	})
	return proposalPushGraceMs, proposalPushGraceSet
}
