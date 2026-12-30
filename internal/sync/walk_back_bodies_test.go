// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"runtime"
	"slices"
	gosync "sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/n42blockchain/N42/common/block"
	comtypes "github.com/n42blockchain/N42/common/types"
)

// countedBody is a block as read from disk: every read is a copy of its own.
type countedBody struct {
	block.IBlock
	_ [1 << 10]byte
}

// diskChain reads every block anew and executes slowly.
type diskChain struct {
	*harnessChain
	reads atomic.Int64
	mu    gosync.Mutex
	out   []weak.Pointer[countedBody]
}

// held counts the bodies read so far that somebody still holds.
func (c *diskChain) held() (n int) {
	c.mu.Lock()
	out := slices.Clone(c.out)
	c.mu.Unlock()
	runtime.GC()
	for _, w := range out {
		if w.Value() != nil {
			n++
		}
	}
	return n
}

func (c *diskChain) GetBlockByHash(h comtypes.Hash) (block.IBlock, error) {
	b, err := c.harnessChain.GetBlockByHash(h)
	if b == nil || err != nil {
		return b, err
	}
	c.reads.Add(1)
	r := &countedBody{IBlock: b}
	c.mu.Lock()
	c.out = append(c.out, weak.Make(r))
	c.mu.Unlock()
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
	return strictHarnessChain{c.harnessChain}.InsertChainAuthorized(plain)
}

// Walks back over stored blocks hold headers and few bodies.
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
	most := 0
	for end := time.Now().Add(20 * time.Second); c.appliedNumber() < 1+behind; {
		if time.Now().After(end) {
			t.Fatalf("applied up to %d of %d", c.appliedNumber(), 1+behind)
		}
		most = max(most, c.held())
	}
	t.Logf("held at once %d bodies, read %d for %d blocks", most, c.reads.Load(), behind)
	if most > 6 { // three of the walk that runs, one of the request
		t.Fatalf("held %d bodies at once", most)
	}
}

// importedNotices keeps what the engine was told of.
type importedNotices struct {
	*fakeAnchorVerifier
	mu  gosync.Mutex
	got []comtypes.Hash
}

func (r *importedNotices) NotifyBlockImported(h, _ comtypes.Hash) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, h)
}

func (r *importedNotices) has(h comtypes.Hash) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.got, h)
}

// Two stored branches of two blocks, each block asked for once: the last proposal
// gets applied.
func TestWalksOnTwoBranchesReachTheProposal(t *testing.T) {
	for range 10 {
		base := harnessBlock(comtypes.Hash{0x01}, 1, 1)
		c := &diskChain{harnessChain: newHarnessChain(base)}
		old, now := harnessExtend(base, 3, 3), harnessExtend(base, 3, 7)
		for _, b := range slices.Concat(old, now) {
			c.store(b)
		}
		n := newHarnessNet(t, c.harnessChain)
		n.svc.cfg.chain = c
		told := &importedNotices{fakeAnchorVerifier: &fakeAnchorVerifier{}}
		n.svc.cfg.blockImportNotifier = told
		for _, b := range append(slices.Clone(old), now[1]) {
			n.svc.FetchBlockByHash(b.Hash())
		}
		for end := time.Now().Add(5 * time.Second); !told.has(now[1].Hash()); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the proposal was not applied")
			}
		}
	}
}
