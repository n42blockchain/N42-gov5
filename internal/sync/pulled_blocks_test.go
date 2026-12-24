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
)

var errPulledTest = errors.New("beside a commit")

// takingNotifier refuses the block at height at.
type takingNotifier struct {
	*pipeTestNotifier
	at     uint64
	halted bool
	taken  []uint64
	top    types.Hash
}

func (n *takingNotifier) TakePulledBlock(h block.IHeader, top types.Hash) (bool, error) {
	num := h.Number64().Uint64()
	if n.top = top; num == n.at {
		return n.halted, errPulledTest
	}
	n.taken = append(n.taken, num)
	return false, nil
}

// Each block of a pulled range is asked about before it is executed. After a refusal
// neither that block nor a later one is executed, and a halt ends the whole catch-up.
func TestPulledBlocksAreAskedAbout(t *testing.T) {
	for _, road := range []struct {
		name                string
		pipelined, anchored bool
	}{{"one by one", false, true}, {"one by one, no anchor", false, false}, {"pipelined", true, true}} {
		for _, halted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, halted %v", road.name, halted), func(t *testing.T) {
				n := &takingNotifier{pipeTestNotifier: &pipeTestNotifier{}, at: 5, halted: halted}
				chain := &pipeTestChain{enabled: road.pipelined, n: n.pipeTestNotifier, fallbackAt: -1}
				s := newPipeTestService(t, chain, n.pipeTestNotifier)
				s.cfg.blockImportNotifier = n
				blocks := pipeTestBlocks(8)
				_, total, err := s.insertCatchUpBlocksMode(context.Background(), blocks, false, road.anchored)
				if !errors.Is(err, errPulledTest) || total != 4 || len(n.taken) != 4 {
					t.Fatalf("imported %d, asked about %v, %v", total, n.taken, err)
				}
				if s.commitsRefused != halted {
					t.Fatalf("the catch-up ends: %v, want %v", s.commitsRefused, halted)
				}
				if last := blocks[7].Hash(); (n.top == last) != road.anchored || !road.anchored && n.top != (types.Hash{}) {
					t.Fatalf("the certified block is %x", n.top)
				}
				requireNotices(t, n.pipeTestNotifier, blocks[:4])
			})
		}
	}
}
