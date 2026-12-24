// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
)

// rangeNotifier keeps the certified range it was told.
type rangeNotifier struct {
	*pipeTestNotifier
	told []types.Hash
}

func (n *rangeNotifier) NoteCertifiedRange(hashes []types.Hash, _ types.Hash) { n.told = hashes }

// The blocks of an anchored range are announced before the first one is imported. After the
// chain's gate refused one neither that block nor a later one is executed, it is not kept as
// a bad block, and a halt ends the whole catch-up.
func TestPulledBlocksAreAskedAbout(t *testing.T) {
	for _, road := range []struct {
		name                string
		pipelined, anchored bool
	}{{"one by one", false, true}, {"one by one, no anchor", false, false}, {"pipelined", true, true}} {
		for _, refusal := range []error{consensus.ErrMemberHalted, consensus.ErrBesideCommit} {
			t.Run(fmt.Sprintf("%s, %v", road.name, refusal), func(t *testing.T) {
				n := &rangeNotifier{pipeTestNotifier: &pipeTestNotifier{}}
				var asked []uint64
				blocks := pipeTestBlocks(8)
				gate := func(h block.IHeader) error {
					if told := len(n.told); told != map[bool]int{true: 8, false: 0}[road.anchored] {
						t.Fatalf("%d blocks announced", told)
					}
					num := h.Number64().Uint64()
					if num == 5 {
						return fmt.Errorf("block 5: %w", refusal)
					}
					asked = append(asked, num)
					return nil
				}
				chain := &pipeTestChain{enabled: road.pipelined, n: n.pipeTestNotifier, fallbackAt: -1, gate: gate}
				s := newPipeTestService(t, chain, n.pipeTestNotifier)
				s.cfg.blockImportNotifier = n
				_, total, err := s.insertCatchUpBlocksMode(context.Background(), blocks, false, road.anchored)
				if !errors.Is(err, refusal) || total != 4 || len(asked) != 4 {
					t.Fatalf("imported %d, asked about %v, %v", total, asked, err)
				}
				if halted := refusal == consensus.ErrMemberHalted; s.commitsRefused != halted {
					t.Fatalf("the catch-up ends: %v, want %v", s.commitsRefused, halted)
				}
				if s.hasBadBlock(blocks[4].Hash()) {
					t.Fatal("the refused block is kept as a bad one")
				}
				if road.anchored && n.told[7] != blocks[7].Hash() {
					t.Fatalf("the last one announced is %x", n.told[7])
				}
				requireNotices(t, n.pipeTestNotifier, blocks[:4])
			})
		}
	}
}

// namedRange is a source of block names that takes certified ranges, as a node without a
// consensus service has one.
type namedRange struct {
	BlockNamer
	told   []types.Hash
	anchor types.Hash
}

func (n *namedRange) NoteCertifiedRange(hashes []types.Hash, anchor types.Hash) {
	n.told, n.anchor = hashes, anchor
}

// Without a consensus service the source of the block names is told, and only of a range
// that is anchored. It is told the block whose certificate anchors it, also one above the range.
func TestCertifiedRangeIsToldToAFollower(t *testing.T) {
	n, blocks := &namedRange{}, pipeTestBlocks(3)
	s := &Service{cfg: &config{blockNamer: n}}
	s.noteCertifiedRange(blocks, false)
	if n.told != nil {
		t.Fatal("told of a range without an anchor")
	}
	s.noteCertifiedRange(blocks, true)
	if len(n.told) != 3 || n.told[2] != blocks[2].Hash() {
		t.Fatalf("told of %x", n.told)
	}
	s.anchors.mu.Lock()
	s.anchors.recordLinksLocked(blocks)
	s.anchors.mu.Unlock()
	s.anchors.noteAnchor(blocks[2].Hash())
	for _, last := range []int{2, 3} {
		if s.noteCertifiedRange(blocks[:last], true); len(n.told) != last || n.anchor != blocks[2].Hash() {
			t.Fatalf("told of %x, anchor %x", n.told, n.anchor)
		}
	}
}
