// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"fmt"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// ExecutedBlockCommitter is a BlockNamer that commits blocks a catch-up
// executed. Every such block is named by a verified commit certificate or is an
// ancestor of one that is. An error means that the commit conflicts with the
// committed chain and ends the catch-up; the committer has reported it.
type ExecutedBlockCommitter interface {
	CommitExecuted(hash types.Hash) error
}

// rangeCommitEvery is the most blocks a catch-up executes between two commits.
// The chain can go back, and knows a block as executed, over 256 blocks only.
const rangeCommitEvery = 64

// While commits fail the executed head must stay less than appliedWindow above
// the last commit, so that the next commit that works takes all of it in. The
// catch-up ends when another rangeCommitEvery blocks could pass that.
const (
	appliedWindow    = 256
	maxUncommittable = appliedWindow - rangeCommitEvery
)

// rangeCommits commits the blocks of an authenticated range as they are
// executed, on a node without a consensus service. With one it is nil and does
// nothing: there the service commits by the certificates in the headers. It
// must not be used under the chain lock.
type rangeCommits struct {
	s    *Service
	to   ExecutedBlockCommitter
	open []block.IBlock // inserted since the last commit
	err  error
}

func (s *Service) newRangeCommits(anchored bool) *rangeCommits {
	to, ok := s.cfg.blockNamer.(ExecutedBlockCommitter)
	if !ok || !anchored {
		return nil
	}
	return &rangeCommits{s: s, to: to}
}

// below commits the parent of the range if it is executed and not committed: an
// earlier catch-up may have ended before its commit.
func (r *rangeCommits) below(blocks []block.IBlock) {
	if r == nil || len(blocks) == 0 {
		return
	}
	h, n := blocks[0].ParentHash(), blocks[0].Number64().Uint64()
	if n > currentBlockNumberOrZero(r.s.cfg.chain)+1 && r.s.blockApplied(h, n-1) {
		r.commitOne(h, n-1)
	}
}

func (r *rangeCommits) commitOne(h types.Hash, n uint64) {
	if r.err = r.to.CommitExecuted(h); r.err != nil {
		return
	}
	if head := currentBlockNumberOrZero(r.s.cfg.chain); n >= head+maxUncommittable {
		r.err = fmt.Errorf("the commits fail: block %d is executed and the last commit is %d", n, head)
		log.Warn("sync: catch-up ends until commits work again", "applied", n, "committed", head)
	}
}

// room is the most blocks, up to most, that one call may insert from block next
// on. The commits of a pipelined call run after it.
func (r *rangeCommits) room(next uint64, most int) int {
	if r == nil {
		return most
	}
	if above := next - 1 - min(next-1, currentBlockNumberOrZero(r.s.cfg.chain)); above+uint64(most) >= appliedWindow {
		return max(1, appliedWindow-1-int(min(above, appliedWindow)))
	}
	return most
}

func (r *rangeCommits) executed(blk block.IBlock) {
	if r == nil {
		return
	}
	if r.open = append(r.open, blk); len(r.open) >= rangeCommitEvery {
		r.commit()
	}
}

// commit commits the highest open block that is applied: an insert also counts
// a block that the chain only queued.
func (r *rangeCommits) commit() {
	if r == nil || r.err != nil {
		return
	}
	for i := len(r.open) - 1; i >= 0; i-- {
		if h, n := r.open[i].Hash(), r.open[i].Number64().Uint64(); r.s.blockApplied(h, n) {
			r.commitOne(h, n)
			break
		}
	}
	r.open = nil
}

func (r *rangeCommits) failed() error {
	if r == nil {
		return nil
	}
	return r.err
}
