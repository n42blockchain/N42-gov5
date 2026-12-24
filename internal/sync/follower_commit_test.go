// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	comtypes "github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
)

// p1PipelinedChain is a p1HarnessChain that imports anchored ranges in
// pipelined calls. As on a real one a commit waits for the end of the call.
type p1PipelinedChain struct{ p1HarnessChain }

func (p1PipelinedChain) CatchUpPipelineEnabled() bool { return true }

func (p1PipelinedChain) GetHeaderByHash(comtypes.Hash) (block.IHeader, error) {
	return nil, errors.New("not used here")
}

func (c p1PipelinedChain) InsertChainCatchUpPipelined(blocks []block.IBlock, authorized bool, before func(int) error, onDurable func(int)) (int, error) {
	c.commits.mu.Lock()
	defer c.commits.mu.Unlock()
	for i := range blocks {
		if before != nil {
			if err := before(i); err != nil {
				return i, err
			}
		}
		if _, err := c.harnessChain.insert(blocks[i:i+1], authorized); err != nil {
			return i, err
		}
		onDurable(i)
	}
	return len(blocks), nil
}

// onAllRoads is onBothRoads with a chain that inserts one by one and with one
// that inserts in pipelined calls.
func onAllRoads(t *testing.T, test func(t *testing.T, connect func(*followerTipFixture))) {
	onBothRoads(t, func(t *testing.T) {
		for _, pipelined := range []bool{false, true} {
			t.Run(fmt.Sprintf("pipelined %v", pipelined), func(t *testing.T) {
				test(t, func(fx *followerTipFixture) {
					fx.connect(t)
					if pipelined {
						fx.net.svc.cfg.chain = p1PipelinedChain{p1HarnessChain{fx.net.chain, fx.commits}}
					}
				})
			})
		}
	})
}

// heights are the numbers of the commits, the first being the start at 100.
func (fx *followerTipFixture) heights() (out []uint64) {
	fx.commits.mu.Lock()
	defer fx.commits.mu.Unlock()
	for _, h := range fx.commits.committed {
		out = append(out, uint64(slices.IndexFunc(fx.all, func(b block.IBlock) bool { return b.Hash() == h })))
	}
	return out
}

// A catch-up commits what it executed at least every 64 blocks and at its end,
// and nothing above the blocks that a certificate reaches.
func TestFollowerRangeIsCommitted(t *testing.T) {
	onAllRoads(t, func(t *testing.T, connect func(*followerTipFixture)) {
		fx := newFollowerRangeFixture(t, 1500, every(10, certCommit))
		connect(fx)
		fx.serveTip(fx.tipQC(t, fx.com, 1500), 1500)
		fx.serveAll(fx.all[:705])
		fx.follower.PollTipNow(context.Background())
		fx.settled(t)
		at := fx.heights()
		if top := at[len(at)-1]; top != 698 || fx.net.chain.appliedNumber() != 698 {
			t.Fatalf("committed %d and applied %d, want 698", top, fx.net.chain.appliedNumber())
		}
		fx.serveAll(fx.all)
		fx.reachTip(t)
		at = fx.heights()
		for i := 1; i < len(at); i++ {
			if at[i] < at[i-1] || at[i]-at[i-1] > rangeCommitEvery {
				t.Fatalf("commits at %v", at)
			}
		}
	})
}

// A new process, which knows of no certificate it checked before, goes on from
// the last commit.
func TestFollowerRangeGoesOnAfterRestart(t *testing.T) {
	onAllRoads(t, func(t *testing.T, connect func(*followerTipFixture)) {
		for _, stop := range []int{301, 701, 1301} {
			fx := newFollowerRangeFixture(t, 1500, every(10, certCommit))
			connect(fx)
			fx.serveTip(fx.tipQC(t, fx.com, 1500), 1500)
			fx.serveAll(fx.all[:stop])
			fx.follower.PollTipNow(context.Background())
			fx.settled(t)
			b := &fx.net.svc.anchors
			b.mu.Lock()
			b.auth, b.links, b.authOrder, b.linkOrder, b.tail, b.tailBytes, b.skelTop = nil, nil, nil, nil, nil, 0, 0
			b.mu.Unlock()
			fx.serveAll(fx.all)
			fx.reachTip(t)
		}
	})
}

// A commit that conflicts with the committed chain ends the catch-up, and later
// ones do not go on above it.
func TestFollowerRangeEndsAtAConflict(t *testing.T) {
	onAllRoads(t, func(t *testing.T, connect func(*followerTipFixture)) {
		fx := newFollowerRangeFixture(t, 1500, every(10, certCommit))
		connect(fx)
		fx.commits.conflictAbove = 400
		fx.serveTip(fx.tipQC(t, fx.com, 1500), 1500)
		fx.follower.PollTipNow(context.Background())
		fx.settled(t)
		at := fx.heights()
		top := at[len(at)-1]
		// A pipelined call of 128 blocks ends before its commits do.
		if n := fx.net.chain.appliedNumber(); top > 400 || n > top+2*rangeCommitEvery || n <= 400 {
			t.Fatalf("applied %d, committed %d", n, top)
		}
		// Another one executes nothing on top.
		before := fx.net.chain.appliedNumber()
		for range 3 {
			fx.follower.PollTipNow(context.Background())
			fx.settled(t)
		}
		if n := fx.net.chain.appliedNumber(); n != before || fx.commits.last() != fx.all[top].Hash() {
			t.Fatalf("applied %d, %d before", n, before)
		}
		// A later one goes on when its commits don't conflict.
		fx.commits.mu.Lock()
		fx.commits.conflictAbove = 0
		fx.commits.mu.Unlock()
		fx.reachTip(t)
	})
}

// While every commit fails, a catch-up ends before the executed head is 256
// blocks above the last commit. It goes on once commits work again.
func TestFollowerRangeEndsWhileCommitsFail(t *testing.T) {
	onAllRoads(t, func(t *testing.T, connect func(*followerTipFixture)) {
		fx := newFollowerRangeFixture(t, 1500, every(10, certCommit))
		connect(fx)
		fail := func(on bool) {
			fx.commits.mu.Lock()
			fx.commits.failing = on
			fx.commits.mu.Unlock()
		}
		fail(true)
		fx.serveTip(fx.tipQC(t, fx.com, 1500), 1500)
		for range 4 {
			fx.follower.PollTipNow(context.Background())
			fx.settled(t)
			if n := fx.net.chain.appliedNumber(); n < 100+maxUncommittable || n >= 100+appliedWindow {
				t.Fatalf("applied %d, committed 100", n)
			}
		}
		fail(false)
		fx.reachTip(t)
	})
}

// The same holds for one long range that is executed in pipelined calls, whose
// commits run after the call.
func TestFollowerLongRangeEndsWhileCommitsFail(t *testing.T) {
	for _, pipelined := range []bool{false, true} {
		fx := newFollowerRangeFixture(t, 600, every(10, certCommit))
		fx.connect(t)
		if pipelined {
			fx.net.svc.cfg.chain = p1PipelinedChain{p1HarnessChain{fx.net.chain, fx.commits}}
		}
		fx.commits.failing = true
		_, _, err := fx.net.svc.insertCatchUpBlocksMode(context.Background(), fx.all[101:], true, true)
		if n := fx.net.chain.appliedNumber(); err == nil || n < 100+maxUncommittable || n >= 100+appliedWindow {
			t.Fatalf("pipelined %v: applied %d, committed 100, error %v", pipelined, n, err)
		}
	}
}

// Which of the inserted blocks are committed.
func TestFollowerCommitsOfOneInsert(t *testing.T) {
	for _, pipelined := range []bool{false, true} {
		for name, c := range map[string]struct {
			prepare  func(fx *followerTipFixture)
			anchored bool
			want     []uint64
		}{
			"all executed": {func(*followerTipFixture) {}, true, []uint64{100, 164, 220}},
			// Executed, and named by no certificate that the range leads to.
			"not authenticated": {func(*followerTipFixture) {}, false, []uint64{100}},
			"stops at a block":  {func(fx *followerTipFixture) { fx.net.chain.refuse = fx.all[180].Hash() }, true, []uint64{100, 164, 179}},
			"with a consensus service": {func(fx *followerTipFixture) {
				fx.net.svc.SetBlockImportNotifier(&pipeTestNotifier{})
			}, true, []uint64{100}},
		} {
			t.Run(fmt.Sprintf("%s pipelined %v", name, pipelined), func(t *testing.T) {
				fx := newFollowerRangeFixture(t, 220, nil)
				fx.connect(t)
				if pipelined {
					fx.net.svc.cfg.chain = p1PipelinedChain{p1HarnessChain{fx.net.chain, fx.commits}}
				}
				c.prepare(fx)
				_, _, _ = fx.net.svc.insertCatchUpBlocksMode(context.Background(), fx.all[101:], false, c.anchored)
				if at := fx.heights(); !slices.Equal(at, c.want) {
					t.Fatalf("commits at %v, want %v", at, c.want)
				}
			})
		}
	}
}

// queueingChain takes blocks and does not execute them.
type queueingChain struct{ p1HarnessChain }

func (queueingChain) InsertChain(b []block.IBlock) (int, error) { return len(b), nil }

// Blocks that the chain only queued are not committed.
func TestFollowerDoesNotCommitQueuedBlocks(t *testing.T) {
	fx := newFollowerRangeFixture(t, 180, nil)
	fx.connect(t)
	tried := &triedCommits{BlockNamer: fx.follower}
	fx.net.svc.cfg.blockNamer = tried
	fx.net.svc.cfg.chain = queueingChain{p1HarnessChain{fx.net.chain, fx.commits}}
	if _, n, err := fx.net.svc.insertCatchUpBlocksMode(context.Background(), fx.all[101:], false, true); err != nil || n != 80 {
		t.Fatalf("%d taken, %v", n, err)
	}
	if tried.n != 0 {
		t.Fatalf("%d commits", tried.n)
	}
	// Nor is the parent of a range that starts higher.
	if _, _, err := fx.net.svc.insertCatchUpBlocksMode(context.Background(), fx.all[150:], false, true); err != nil || tried.n != 0 {
		t.Fatalf("%d commits, %v", tried.n, err)
	}
}

type triedCommits struct {
	BlockNamer
	n int
}

func (c *triedCommits) CommitExecuted(comtypes.Hash) error { c.n++; return nil }

// CommitExecuted returns only an error that ends the catch-up.
func TestFollowerCommitExecutedErrors(t *testing.T) {
	fx := newFollowerRangeFixture(t, 130, nil)
	fx.connect(t)
	if err := fx.follower.CommitExecuted(fx.all[120].Hash()); err != nil {
		t.Fatalf("a block that is not executed: %v", err)
	}
	if _, err := fx.net.chain.insert(fx.all[101:], false); err != nil {
		t.Fatal(err)
	}
	fx.commits.conflictAbove = 110
	var ce *consensus.ConflictingCommitError
	if err := fx.follower.CommitExecuted(fx.all[120].Hash()); !errors.As(err, &ce) {
		t.Fatalf("a conflict: %v", err)
	}
}
