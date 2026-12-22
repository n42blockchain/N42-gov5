// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package block

import (
	"os"
	"sync/atomic"
)

// N42_K1_PIPELINE=1 (perf branches only, default off): at deferred depth 1
// the leader builds without executing, as it does at depth k > 1, and the
// ahead execution of block N runs beside the state root of N-1.
//
// At depth 1 header N carries the result of N-1, so N cannot be sealed
// before root(N-1) is known, and the ahead run of a sealed block therefore
// always came after it. With the switch on the leader fixes N's frames and
// every header field execution reads before root(N-1) (a draft), executes the
// draft on N-1's post-state, and seals N once the result is final
// (internal/k1_draft.go). It changes no consensus rule: headers, the vote,
// and every check of the reported result are those of depth 1.

// EnvK1Pipeline names the switch.
const EnvK1Pipeline = "N42_K1_PIPELINE"

var k1Requested atomic.Bool

func init() { k1Requested.Store(os.Getenv(EnvK1Pipeline) == "1") }

// K1PipelineRequested reports N42_K1_PIPELINE=1, whether or not it applies.
func K1PipelineRequested() bool { return k1Requested.Load() }

// K1Pipeline reports whether the depth-1 pipeline acts: the switch is on,
// the deferred depth is 1, and the vote is on availability with frame
// blocks.
func K1Pipeline() bool {
	return k1Requested.Load() && DeferredDepth() == 1 && VoteOnAvailability()
}

// LagBuild reports whether a leader builds without executing its block: a
// deferred depth above 1, or the depth-1 pipeline.
func LagBuild() bool { return LagMode() || K1Pipeline() }

// SetK1PipelineForTest overrides the switch and returns the restore
// function.
func SetK1PipelineForTest(on bool) func() {
	prev := k1Requested.Load()
	k1Requested.Store(on)
	return func() { k1Requested.Store(prev) }
}

// AdoptResolvedFrames gives b, a frame block not resolved yet, the
// transactions and frames resolved for from, which names the same frames in
// the same order. The transactions are shared, not copied: an execution of
// from is then an execution of b's own transactions. It reports false, and
// changes nothing, when the bodies differ, b is resolved already or from is
// not. Neither block may be in use by a resolver.
func (b *Block) AdoptResolvedFrames(from *Block) bool {
	if b == nil || from == nil || b.body == nil || from.body == nil {
		return false
	}
	d, s := b.body, from.body
	if !d.IsFrameBody() || d.Txs != nil || s.Txs == nil || len(d.FrameHashes) != len(s.FrameHashes) {
		return false
	}
	for i := range d.FrameHashes {
		if d.FrameHashes[i] != s.FrameHashes[i] {
			return false
		}
	}
	d.Txs, d.FrameData = s.Txs, s.FrameData
	d.resolvedGas, d.resolvedGasTxs, d.resolvedGasOK = s.resolvedGas, s.resolvedGasTxs, s.resolvedGasOK
	return true
}
