// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"sync"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/state"
)

// The leader's gate, one line a block ("lag gate stamps"): under deferred
// depth k the leader may build N once the view asks for it and this node has
// the result of N-k. The line gives, in Unix microseconds (0: not seen):
//
//	resultTUs  N-k's result was complete in memory
//	askedTUs   the gate was first asked for a child of N's parent (the view)
//	gateTUs    it first said yes
//	buildTUs   the build began, builtTUs it ended
//	sealedTUs  the block was sealed and ready to be sent
//	queuedTUs  it stood in this node's own import queue
//	last       what the build waited for last: "result" (complete only after
//	           the view had asked), "view", or "pace" (the block interval)
//
// On under N42_PREHOOK_CREDIT_INDEX or N42_CONTENTION_DIAG; otherwise there is
// no line, no stamp and no clock read.
type lagGateStamps struct {
	mu      sync.Mutex
	results [lagGateStampSlots]gateResultStamp
	asks    [lagGateStampSlots]gateAskStamp
	nextR   int
	nextA   int
}

// lagGateStampSlots is how many results and parents are remembered, more than
// any depth has under way.
const lagGateStampSlots = 16

type gateResultStamp struct {
	hash types.Hash
	at   time.Time
}

type gateAskStamp struct {
	parent, target types.Hash
	asked, opened  time.Time
}

// GateStampsOn reports whether the "lag gate stamps" line is written.
func GateStampsOn() bool { return contentionDiagEnabled || state.PrehookCreditIndexOn() }

// noteResult stamps hash's result as complete; the first call for a block
// counts.
func (g *lagGateStamps) noteResult(hash types.Hash) {
	if !GateStampsOn() {
		return
	}
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.results {
		if g.results[i].hash == hash {
			return
		}
	}
	g.results[g.nextR] = gateResultStamp{hash: hash, at: now}
	g.nextR = (g.nextR + 1) % lagGateStampSlots
}

// noteAsk stamps one answer of the gate for a child of parent, which needs
// target's result (zero: not known yet).
func (g *lagGateStamps) noteAsk(parent, target types.Hash, ready bool) {
	if !GateStampsOn() {
		return
	}
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	var a *gateAskStamp
	for i := range g.asks {
		if g.asks[i].parent == parent && !g.asks[i].asked.IsZero() {
			a = &g.asks[i]
		}
	}
	if a == nil {
		a = &g.asks[g.nextA]
		g.nextA = (g.nextA + 1) % lagGateStampSlots
		*a = gateAskStamp{parent: parent, asked: now}
	}
	if target != (types.Hash{}) {
		a.target = target
	}
	if ready && a.opened.IsZero() {
		a.opened = now
	}
}

// of returns parent's stamps and its target's result stamp (zero: none).
func (g *lagGateStamps) of(parent types.Hash) (a gateAskStamp, result time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.asks {
		if g.asks[i].parent == parent && !g.asks[i].asked.IsZero() {
			a = g.asks[i]
		}
	}
	if a.target != (types.Hash{}) {
		for i := range g.results {
			if g.results[i].hash == a.target {
				result = g.results[i].at
			}
		}
	}
	return a, result
}

// gatePaceMin is the pacing wait from which the pace counts as the last
// condition.
const gatePaceMin = 100 * time.Microsecond

// lastGateCondition names what the build waited for last.
func lastGateCondition(asked, result time.Time, paced time.Duration) string {
	switch {
	case paced >= gatePaceMin:
		return "pace"
	case !result.IsZero() && result.After(asked):
		return "result"
	}
	return "view"
}

// LogGateStamps writes blk's "lag gate stamps" line; the builder calls it once
// it queued its own block. paced is the build's wait for the block interval.
func (bc *BlockChain) LogGateStamps(blk *block.Block, build, built, sealed, queued time.Time, paced time.Duration) {
	if !GateStampsOn() || blk == nil {
		return
	}
	a, result := bc.lagGate.of(blk.ParentHash())
	us := func(t time.Time) int64 {
		if t.IsZero() {
			return 0
		}
		return t.UnixMicro()
	}
	log.Info("lag gate stamps", "n", blk.Number64().Uint64(), "last", lastGateCondition(a.asked, result, paced),
		"resultTUs", us(result), "askedTUs", us(a.asked), "gateTUs", us(a.opened), "buildTUs", us(build),
		"builtTUs", us(built), "sealedTUs", us(sealed), "queuedTUs", us(queued), "pacedUs", paced.Microseconds())
}
