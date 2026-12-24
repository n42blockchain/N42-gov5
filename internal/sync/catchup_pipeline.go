// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// catchUpPipeliner is a chain that imports anchor-gated catch-up ranges with
// block N's write overlapping block N+1's execution
// (internal.BlockChain.InsertChainCatchUpPipelined).
type catchUpPipeliner interface {
	CatchUpPipelineEnabled() bool
	InsertChainCatchUpPipelined(chain []block.IBlock, authorized bool, before func(i int) error, onDurable func(i int)) (int, error)
}

// catchUpPipelineSplitter is the consensus side's barrier rule: Split(a, b)
// reports that b's header must not be verified before a's import notice was
// delivered (an epoch change between them, a pending reconfiguration, or a
// view it cannot read). Implemented by the hotstuff service.
type catchUpPipelineSplitter interface {
	CatchUpPipelineSplit(a, b block.IHeader) bool
}

// catchUpPipeMaxRun bounds one pipelined call. Import notices queue while the
// call holds the chain lock and are delivered by the time it returns; the
// applied-state probe of a notice walks back at most 256 blocks from the
// applied marker, so a notice must never trail the import by that much.
const catchUpPipeMaxRun = 128

// insertCatchUpPipelined imports blocks in pipelined calls, each ending at a
// barrier block (inclusive) or after catchUpPipeMaxRun blocks. Every call's
// import notices are delivered, in block order and only for durable blocks,
// before the next call verifies its first header -- the order the serial
// loop keeps. It returns how many blocks are imported and reported; the
// error is the chain's (internal.ErrCatchUpPipeFallback: continue serially).
func (s *Service) insertCatchUpPipelined(pc catchUpPipeliner, blocks []block.IBlock, authorized bool, commits *rangeCommits, take *pulledBlocks) (int, error) {
	notifier := s.cfg.blockImportNotifier
	splitter, _ := notifier.(catchUpPipelineSplitter)
	split := func(a, b block.IHeader) bool {
		if splitter == nil {
			return false
		}
		if a == nil || b == nil {
			return true
		}
		return splitter.CatchUpPipelineSplit(a, b)
	}
	coalesce := false
	if cc, ok := pc.(catchUpCommitCoalescer); ok {
		coalesce = cc.CatchUpCoalesceCommitEnabled()
	}
	var below block.IHeader
	if h, err := s.cfg.chain.GetHeaderByHash(blocks[0].ParentHash()); err == nil {
		below = h
	}
	total := 0
	for start := 0; start < len(blocks); {
		end := start + 1
		most := commits.room(blocks[start].Number64().Uint64(), catchUpPipeMaxRun)
		for end < len(blocks) && end-start < most {
			k := end - 1 // may blocks[k] end the call?
			prev := below
			if k > 0 {
				prev = blocks[k-1].Header()
			}
			if split(prev, blocks[k].Header()) || split(blocks[k].Header(), blocks[end].Header()) {
				break
			}
			end++
		}
		seg := blocks[start:end]
		q := newCatchUpNotifyQueue(notifier, seg, coalesce, commits)
		n, err := pc.InsertChainCatchUpPipelined(seg, authorized, func(i int) error { return take.block(seg[i]) }, q.push)
		q.drain()
		total += n
		if err == nil {
			err = commits.failed()
		}
		if err != nil {
			return total, err
		}
		log.Debug("sync: pipelined catch-up call", "from", seg[0].Number64().Uint64(), "count", len(seg))
		below = seg[len(seg)-1].Header()
		start = end
	}
	return total, nil
}

// catchUpNotifyQueue delivers a pipelined call's import notices on its own
// goroutine, in order: the call holds the chain lock and must not wait on
// anything a notice may take (canonical commits, the engine). commits, where
// set, is told of each block here for the same reason.
type catchUpNotifyQueue struct {
	ch   chan int
	done chan struct{}
}

// With coalesce (2c) a notice that has a newer one queued behind it -- the
// notices of one batch commit arrive together -- leaves the canonical
// advance to the newest: one canonical commit per run of queued notices
// instead of one per block, with the same canonical rows and lookups.
func newCatchUpNotifyQueue(n BlockImportNotifier, seg []block.IBlock, coalesce bool, commits *rangeCommits) *catchUpNotifyQueue {
	q := &catchUpNotifyQueue{ch: make(chan int, len(seg)), done: make(chan struct{})}
	lc, _ := n.(catchUpLeaveCanonicalNotifier)
	go func() {
		defer close(q.done)
		for i := range q.ch {
			commits.executed(seg[i])
			switch {
			case n == nil:
			case coalesce && lc != nil && len(q.ch) > 0:
				lc.NotifyBlockImportedLeaveCanonical(seg[i].Hash(), seg[i].TxHash())
			default:
				n.NotifyBlockImported(seg[i].Hash(), seg[i].TxHash())
			}
		}
	}()
	return q
}

// catchUpCommitCoalescer is implemented by a chain that can switch the
// coalesced canonical commit of pipelined catch-up (--sync.catchup-coalesce-commit).
type catchUpCommitCoalescer interface {
	CatchUpCoalesceCommitEnabled() bool
}

// catchUpLeaveCanonicalNotifier is implemented by the hotstuff service: an
// import notice that leaves the canonical advance to a newer one.
type catchUpLeaveCanonicalNotifier interface {
	NotifyBlockImportedLeaveCanonical(hash, txHash types.Hash)
}

// push queues block i's notice (never blocks: the buffer holds the call).
func (q *catchUpNotifyQueue) push(i int) { q.ch <- i }

// drain waits until every queued notice was delivered.
func (q *catchUpNotifyQueue) drain() {
	close(q.ch)
	<-q.done
}
