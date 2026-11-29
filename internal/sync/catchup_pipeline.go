// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/log"
)

// catchUpPipeliner is a chain that imports anchor-gated catch-up ranges with
// block N's write overlapping block N+1's execution
// (internal.BlockChain.InsertChainCatchUpPipelined).
type catchUpPipeliner interface {
	CatchUpPipelineEnabled() bool
	InsertChainCatchUpPipelined(chain []block.IBlock, authorized bool, onDurable func(i int)) (int, error)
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
func (s *Service) insertCatchUpPipelined(pc catchUpPipeliner, blocks []block.IBlock, authorized bool) (int, error) {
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
	var below block.IHeader
	if h, err := s.cfg.chain.GetHeaderByHash(blocks[0].ParentHash()); err == nil {
		below = h
	}
	total := 0
	for start := 0; start < len(blocks); {
		end := start + 1
		for end < len(blocks) && end-start < catchUpPipeMaxRun {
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
		q := newCatchUpNotifyQueue(notifier, seg)
		n, err := pc.InsertChainCatchUpPipelined(seg, authorized, q.push)
		q.drain()
		total += n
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
// anything a notice may take (canonical commits, the engine).
type catchUpNotifyQueue struct {
	ch   chan int
	done chan struct{}
}

func newCatchUpNotifyQueue(n BlockImportNotifier, seg []block.IBlock) *catchUpNotifyQueue {
	q := &catchUpNotifyQueue{ch: make(chan int, len(seg)), done: make(chan struct{})}
	go func() {
		defer close(q.done)
		for i := range q.ch {
			if n != nil {
				n.NotifyBlockImported(seg[i].Hash(), seg[i].TxHash())
			}
		}
	}()
	return q
}

// push queues block i's notice (never blocks: the buffer holds the call).
func (q *catchUpNotifyQueue) push(i int) { q.ch <- i }

// drain waits until every queued notice was delivered.
func (q *catchUpNotifyQueue) drain() {
	close(q.ch)
	<-q.done
}
