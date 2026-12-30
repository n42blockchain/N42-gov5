// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	comtypes "github.com/n42blockchain/N42/common/types"
)

// countedBody is a block as read from disk: every read is a copy of its own,
// counted until the garbage collector takes it.
type countedBody struct {
	block.IBlock
	_ [1 << 10]byte
}

// diskChain reads every block anew and executes slowly.
type diskChain struct {
	*harnessChain
	reads, held atomic.Int64
}

func (c *diskChain) GetBlockByHash(h comtypes.Hash) (block.IBlock, error) {
	b, err := c.harnessChain.GetBlockByHash(h)
	if b == nil || err != nil {
		return b, err
	}
	c.reads.Add(1)
	c.held.Add(1)
	r := &countedBody{IBlock: b}
	runtime.SetFinalizer(r, func(*countedBody) { c.held.Add(-1) })
	return r, nil
}

func (c *diskChain) InsertChainAuthorized(blocks []block.IBlock) (int, error) {
	time.Sleep(2 * time.Millisecond)
	plain := make([]block.IBlock, len(blocks))
	for i, b := range blocks {
		plain[i] = b
		if r, ok := b.(*countedBody); ok {
			plain[i] = r.IBlock
		}
	}
	for i, b := range plain { // only on an applied parent, like the chain
		if !c.HasAppliedBlock(b.ParentHash(), 0) && !c.HasAppliedBlock(b.Hash(), 0) {
			return i, errors.New("parent not applied")
		}
	}
	return c.harnessChain.InsertChainAuthorized(plain)
}

// Blocks that are stored and not applied yet are asked for one after another when
// a node falls behind. The walks back must not hold the bodies of the whole way.
func TestWalksBackHoldFewBodies(t *testing.T) {
	const behind = 30
	base := harnessBlock(comtypes.Hash{0x01}, 1, 1)
	c := &diskChain{harnessChain: newHarnessChain(base)}
	win := harnessExtend(base, 1+behind, 3)
	for _, b := range win {
		c.store(b)
	}
	n := newHarnessNet(t, c.harnessChain)
	n.svc.cfg.chain = c
	n.svc.cfg.blockImportNotifier = &fakeAnchorVerifier{}
	for _, b := range win[behind/2:] {
		n.svc.FetchBlockByHash(b.Hash())
	}
	most := int64(0)
	for end := time.Now().Add(20 * time.Second); c.appliedNumber() < 1+behind; {
		if time.Now().After(end) {
			t.Fatalf("applied up to %d of %d", c.appliedNumber(), 1+behind)
		}
		runtime.GC()
		time.Sleep(time.Millisecond)
		most = max(most, c.held.Load())
	}
	t.Logf("held at once %d bodies, read %d for %d blocks", most, c.reads.Load(), behind)
	if most > behind/2 { // three of the walk, the rest is not collected yet
		t.Fatalf("held %d bodies at once", most)
	}
}
