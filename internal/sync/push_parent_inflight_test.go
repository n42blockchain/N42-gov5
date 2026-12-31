// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// parentQueueChain is a chain whose lag executor owns every block and whose
// availability check passes, and queues the block, only once its parent is
// queued (or is the known base); otherwise the check asks for a retry, as
// checkAvailability does for a parent it does not know yet.
type parentQueueChain struct {
	common.IBlockChain
	base types.Hash

	mu       sync.Mutex
	queued   map[types.Hash]bool
	inserted []uint64
}

func newParentQueueChain(base types.Hash) *parentQueueChain {
	return &parentQueueChain{base: base, queued: map[types.Hash]bool{}}
}

func (c *parentQueueChain) LagExecutorOwns(block.IBlock) bool { return true }

func (c *parentQueueChain) CheckDeferredBlock(blk block.IBlock) (bool, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if blk.ParentHash() != c.base && !c.queued[blk.ParentHash()] {
		return true, true, errors.New("parent not known")
	}
	c.queued[blk.Hash()] = true
	return true, false, nil
}

func (c *parentQueueChain) LagImportQueued(h types.Hash) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.queued[h]
}

func (c *parentQueueChain) InsertChain(blks []block.IBlock) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range blks {
		c.inserted = append(c.inserted, b.Number64().Uint64())
	}
	return 0, nil
}

func (c *parentQueueChain) HasAppliedBlock(types.Hash, uint64) bool { return false }

func (c *parentQueueChain) HasBlock(types.Hash, uint64) bool { return false }

func (c *parentQueueChain) insertedCopy() []uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]uint64(nil), c.inserted...)
}

// y18r-2 voter 4 (2026-12-31): block N+1 arrived 11 ms before N was queued
// for the lag executor. N+1 then went to the synchronous InsertChain, and so
// did every next block. A child whose parent is in flight must wait for the
// parent's queueing and then take the queued path, and so must the next one.
func TestPushedChildOfInflightParentWaitsForTheQueue(t *testing.T) {
	base := types.Hash{0x0a}
	chain := newParentQueueChain(base)
	svc := &Service{ctx: context.Background(), cfg: &config{chain: chain, blockImportNotifier: &recordingNotifier{}}}
	n := orderTestBlock(10, base)
	n1 := orderTestBlock(11, n.Hash())
	n2 := orderTestBlock(12, n1.Hash())

	svc.pushInflight.Store(n.Hash(), struct{}{}) // N's own push is still being handled
	svc.handlePushedBlock(n1, false)
	svc.pushInflight.Delete(n.Hash())
	svc.handlePushedBlock(n, false) // N is queued now
	waitFor(t, time.Second, func() bool { return chain.LagImportQueued(n1.Hash()) })
	svc.handlePushedBlock(n2, false)

	if !chain.LagImportQueued(n2.Hash()) {
		t.Fatal("N+2 was not queued for the lag executor")
	}
	time.Sleep(2 * deferredRetryInterval) // a fallback, if any, has fired by now
	if got := chain.insertedCopy(); len(got) != 0 {
		t.Fatalf("the push handler imported blocks %v the lag executor owns", got)
	}
}

// The bound: a parent that is in flight but never gets queued here leaves
// its child to today's synchronous import after the wait.
func TestPushedChildOfInflightParentFallsBackToImport(t *testing.T) {
	base := types.Hash{0x0b}
	chain := newParentQueueChain(base)
	svc := &Service{ctx: context.Background(), cfg: &config{chain: chain, blockImportNotifier: &recordingNotifier{}}}
	n := orderTestBlock(20, base)
	n1 := orderTestBlock(21, n.Hash())

	svc.pushInflight.Store(n.Hash(), struct{}{})
	defer svc.pushInflight.Delete(n.Hash())
	svc.handlePushedBlock(n1, false)

	waitFor(t, 5*deferredRetryInterval, func() bool { return len(chain.insertedCopy()) == 1 })
	if got := chain.insertedCopy(); got[0] != 21 {
		t.Fatalf("fallback imported %v, want [21]", got)
	}
}
