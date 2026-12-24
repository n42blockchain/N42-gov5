// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"testing"

	"github.com/n42blockchain/N42/common/block"
)

// Blocks of a pipelined insert are committed on another goroutine while the
// insert runs, as a follower does from the notice of their execution.
func TestCommitsBesideAPipelinedInsert(t *testing.T) {
	const blocks, call, every = 200, 100, 16
	c := buildCupChain(t, blocks)
	n := cupOpen(t, cupScratch(t, "n"), c)
	for start := 0; start < blocks; start += call {
		var seg []block.IBlock
		for _, b := range c.blocks[start : start+call] {
			seg = append(seg, b)
		}
		durable, done := make(chan int, call), make(chan struct{})
		go func() {
			defer close(done)
			for i := range durable {
				if i%every != every-1 && i != call-1 {
					continue
				}
				b := seg[i]
				if !n.bc.HasAppliedBlock(b.Hash(), b.Number64().Uint64()) {
					t.Errorf("block %d is noticed but not applied", b.Number64().Uint64())
				}
				if err := n.bc.CommitToCanonical(b.Hash()); err != nil {
					t.Error(err)
				}
			}
		}()
		_, err := n.bc.InsertChainCatchUpPipelined(seg, false, nil, func(i int) { durable <- i })
		close(durable)
		<-done
		if err != nil {
			t.Fatal(err)
		}
		last := seg[call-1]
		if n.bc.CurrentBlock().Hash() != last.Hash() {
			t.Fatalf("committed %d, want %d", n.bc.CurrentBlock().Number64().Uint64(), last.Number64().Uint64())
		}
		if applied, h := cupApplied(t, n); applied != last.Number64().Uint64() || h != last.Hash() {
			t.Fatalf("applied %d, want %d", applied, last.Number64().Uint64())
		}
	}
}
