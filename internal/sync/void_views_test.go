// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
)

// voidViewChain refuses the blocks from a number on.
type voidViewChain struct {
	common.IBlockChain
	from uint64
}

func (c voidViewChain) RefusesHeader(h block.IHeader) error {
	if h.(*block.Header).Number.Uint64() >= c.from {
		return consensus.ErrVoidView
	}
	return nil
}

// A range answer ends before the first refused block, without an error; one that
// begins with it is an empty answer.
func TestRangeAnswerEndsAtRefusedBlock(t *testing.T) {
	for from, want := range map[uint64]int{3: 2, 1: 0, 9: 2} {
		fp, server := syncTNewSendRequestFixture(t)
		go serveThenError(server, fp, syncTSmallBlock(1), syncTSmallBlock(2))
		if from == 1 {
			want = 0
		}
		got, err := SendBodiesByRangeRequest(context.Background(), voidViewChain{from: from}, fp, fp.self, rangeReq(1, 5, 1), nil)
		server.Close()
		if err != nil || len(got) != want {
			t.Errorf("refused from %d: %d blocks, %v", from, len(got), err)
		}
	}
	s := &Service{cfg: &config{chain: voidViewChain{from: 2}}}
	for _, limit := range []uint64{anyView, unaskedView} {
		if _, _, ok := s.headerViewWithin(syncTSmallBlock(2).Header(), limit); ok {
			t.Error("a refused block was taken")
		}
	}
}

// branchChain refuses the blocks of one branch.
type branchChain struct {
	*harnessChain
	refused map[types.Hash]bool
}

func (c branchChain) RefusesHeader(h block.IHeader) error {
	if c.refused[h.Hash()] {
		return consensus.ErrVoidView
	}
	return nil
}

// A peer on a refused branch announces the highest height. It neither holds up the
// catch-up from the others nor stays its aim, and it gets no strike.
func TestCatchUpPastPeerOfRefusedBranch(t *testing.T) {
	history := harnessExtend(harnessBlock(types.Hash{}, 1, 0), 7, 0)
	head := history[len(history)-1]
	old, real := harnessExtend(head, 19, 1), harnessExtend(head, 15, 2)
	for _, withHead := range []bool{false, true} {
		chain := newHarnessChain(history...)
		net := newHarnessNet(t, chain)
		refused := map[types.Hash]bool{}
		for _, b := range old {
			refused[b.Hash()] = true
		}
		net.svc.cfg.chain = branchChain{chain, refused}
		served := old
		if withHead {
			served = append([]block.IBlock{head}, old...)
		}
		bad := net.addPeer(19, harnessHonest, served...)
		net.addPeer(15, harnessHonest, append([]block.IBlock{head}, real...)...)
		net.drain(6)
		if got := chain.headNumber(); got != 15 {
			t.Errorf("head %d, want 15", got)
		}
		if h, ok := net.svc.catchUpHighestClaim(chain.CurrentBlock().Number64()); ok {
			t.Errorf("the height %d of the peer is still an aim", h)
		}
		if n := net.badResponses(bad); n != 0 {
			t.Errorf("%d strikes", n)
		}
	}
}
