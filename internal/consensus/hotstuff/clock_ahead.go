// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile 1: a warning for the operator when a proposed block lies ahead of
// this node's clock beyond the vote-time bound (B4). It changes no vote.

package hotstuff

import (
	"errors"
	"math"
	"time"

	prometheus "github.com/n42blockchain/N42/common/metrics"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

var metricProposalAheadOfClock = prometheus.GetOrCreateCounter("hotstuff_proposals_ahead_of_clock_total")

// maxAheadBlocks bounds the headers kept for the warning.
const maxAheadBlocks = 16

type aheadBlock struct {
	hash types.Hash
	time uint64 // header time, unix seconds
}

// clockAhead holds the last blocks the vote gate refused for their time alone.
// The proposal carries no time, so it is read here. Guarded by e.mu.
type clockAhead struct {
	blocks     []aheadBlock // oldest first
	warnedView ViewNumber
	warnedMs   int64
	now        func() time.Time // nil: time.Now
}

// noteBlockAhead records a block whose header passed every static check and
// whose time lies beyond the bound at now, and warns if it is the present
// view's proposal. The body often arrives before the proposal: then
// warnProposalAhead warns when that comes.
func (e *ConsensusEngine) noteBlockAhead(hash types.Hash, headerTime uint64, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a := &e.ahead
	known := false
	for _, b := range a.blocks {
		known = known || b.hash == hash
	}
	if !known {
		if len(a.blocks) >= maxAheadBlocks {
			a.blocks = a.blocks[1:]
		}
		a.blocks = append(a.blocks, aheadBlock{hash, headerTime})
	}
	e.warnProposalAheadLocked(now)
}

// warnProposalAhead warns if the present view's proposal, just accepted, names
// a block that lies ahead of the clock. Caller must hold e.mu.
func (e *ConsensusEngine) warnProposalAhead() {
	if len(e.ahead.blocks) == 0 {
		return
	}
	clock := e.ahead.now
	if clock == nil {
		clock = time.Now
	}
	e.warnProposalAheadLocked(clock())
}

// warnProposalAheadLocked logs at most one warning a view. Caller must hold
// e.mu.
func (e *ConsensusEngine) warnProposalAheadLocked(now time.Time) {
	view := e.roundState.CurrentView()
	proposed, ok := e.pendingProposals[view]
	if !ok || e.ahead.warnedView == view {
		return
	}
	for _, b := range e.ahead.blocks {
		if b.hash != proposed || !errors.Is(checkProfile1Clock(&block.Header{Time: b.time}, now), ErrProfile1TimeFuture) {
			continue
		}
		ms := int64(min(b.time, math.MaxInt64/2000))*1000 - now.UnixMilli()
		e.ahead.warnedView, e.ahead.warnedMs = view, ms
		metricProposalAheadOfClock.Inc()
		log.Warn("hotstuff: the proposed block lies ahead of this node's clock, not voting for it now; check this host's clock",
			"view", view, "block", proposed.Hex()[:12], "proposer", e.LeaderForView(view, e.validatorSet()),
			"aheadMs", ms, "allowedSec", profile1ClockSkew)
		return
	}
}
