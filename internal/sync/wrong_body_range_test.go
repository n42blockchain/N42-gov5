// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/utils"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/p2p/peers"
	v11 "github.com/n42blockchain/N42/internal/sync/v11"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/proto/sync_pb"
)

// A peer whose range holds a wrong body is asked last for a while, which is no
// score, and the range is taken from another one.
func TestRangeWithAWrongBodyIsTakenFromAnotherPeer(t *testing.T) {
	stall := pipeStallTimeout
	pipeStallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { pipeStallTimeout = stall })
	for name, run := range map[string]struct {
		net   func(t *testing.T, local []block.IBlock) *harnessNet
		drain func(net *harnessNet)
	}{
		"serial": {
			func(t *testing.T, local []block.IBlock) *harnessNet {
				t.Cleanup(setPipelineForTest(false))
				return newHarnessNet(t, newHarnessChain(local...))
			},
			func(net *harnessNet) { net.drain(5) },
		},
		"pipeline": {
			func(t *testing.T, local []block.IBlock) *harnessNet {
				net, _ := newPipelineNet(t, syncanchor.Off, local)
				return net
			},
			func(net *harnessNet) { runPipeline(net, 160) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			all := harnessBase(160)
			net := run.net(t, all[:101])
			wrong := append([]block.IBlock(nil), all...)
			wrong[120] = wrongBody(t, all[120].(*block.Block))
			bad := net.addPeer(160, harnessHonest, wrong...)
			before := metricValue(syncPipelineFallbacks.WithLabelValues(pipeFallbackInsert))
			run.drain(net)
			if metricValue(syncPipelineFallbacks.WithLabelValues(pipeFallbackInsert)) != before {
				t.Fatal("the parallel catch-up gave up over one copy")
			}
			if n := net.badResponses(bad); n != 0 || net.chain.headNumber() != 119 {
				t.Fatalf("counted %d times, head %d", n, net.chain.headNumber())
			}
			good := net.addPeer(160, harnessHonest, all...)
			// The answers of bad end its back-off, so record one more wrong one.
			net.svc.noteCatchUpWrongCopy(bad.id)
			if order := net.svc.orderCatchUpPeers([]peer.ID{bad.id, good.id}, 120); len(order) != 1 || order[0] != good.id {
				t.Fatalf("asked in the order %v, want only %v", order, good.id)
			}
			run.drain(net)
			if got := net.chain.headNumber(); got != 160 {
				t.Fatalf("head = %d, want 160", got)
			}
			if net.badResponses(good) != 0 {
				t.Fatal("the good peer was counted against")
			}
			if net.svc.hasBadBlock(all[120].Hash()) {
				t.Fatal("the hash was marked bad")
			}
		})
	}
}

// One round asks the next peer at once for the range that ended at a wrong body.
func TestRangeGoesOnWithTheNextPeerInOneRound(t *testing.T) {
	t.Cleanup(setPipelineForTest(false))
	all := harnessBase(160)
	net := newHarnessNet(t, newHarnessChain(all[:101]...))
	wrong := append([]block.IBlock(nil), all...)
	wrong[120] = wrongBody(t, all[120].(*block.Block))
	bad := net.addPeer(160, harnessHonest, wrong...)
	good := net.addPeer(160, harnessHonest, all...)
	req := &sync_pb.BodiesByRangeRequest{
		StartBlockNumber: utils.ConvertUint256IntToH256(uint256.NewInt(101)), Count: 60, Step: 1,
	}
	done, _ := net.svc.catchUpRangeTo(req, []peer.ID{bad.id, good.id}, false, 101, 160, 160)
	if got := net.chain.headNumber(); !done || got != 160 {
		t.Fatalf("done %v, head %d, want 160", done, got)
	}
	if n := net.badResponses(bad); n != 0 {
		t.Fatalf("the first peer was counted %d times", n)
	}
}

// Profile 1 holds the blocks above the last certificate until the next answer. A
// wrong copy among the held ones is not counted against the peer of that answer.
func TestHeldWrongBodyIsNotTheNextPeers(t *testing.T) {
	stall := pipeStallTimeout
	pipeStallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { pipeStallTimeout = stall })
	for _, parallel := range []bool{true, false} {
		all := anchorChain(160, allVerified)
		net, _ := newPipelineNet(t, syncanchor.Enforce, all[:101])
		setPipelineForTest(parallel)
		reach := func(to uint64) {
			if parallel {
				runPipeline(net, to)
				return
			}
			net.drain(5)
		}
		held := append([]block.IBlock(nil), all[:131]...)
		held[129] = wrongBody(t, all[129].(*block.Block))
		first := net.addPeer(130, harnessHonest, held...)
		reach(130)
		if net.chain.headNumber() != 128 || net.svc.anchors.tailLen() == 0 {
			t.Fatalf("parallel %v: head %d, %d held", parallel, net.chain.headNumber(), net.svc.anchors.tailLen())
		}
		net.fp.peerStatus.SetConnectionState(first.id, peers.PeerDisconnected)
		second := net.addPeer(160, harnessHonest, all...)
		if !parallel { // the look-ahead of a round: the range above the held blocks
			req := &sync_pb.BodiesByRangeRequest{
				StartBlockNumber: utils.ConvertUint256IntToH256(uint256.NewInt(131)), Count: 30, Step: 1,
			}
			net.svc.catchUpRangeTo(req, []peer.ID{second.id}, false, 131, 160, 160)
			if second.askedCount() == 0 {
				t.Fatal("the second peer was not asked")
			}
		}
		reach(160)
		if got := net.chain.headNumber(); got != 158 {
			t.Errorf("parallel %v: head %d, want 158", parallel, got)
		}
		if n := net.badResponses(second); n != 0 {
			t.Errorf("parallel %v: the second peer was counted %d times", parallel, n)
		}
	}
}

// wrongBodyPipeChain ends a pipelined insert at the block of number at, whose
// body is wrong.
type wrongBodyPipeChain struct {
	*pipeTestChain
	at uint64
}

func (c *wrongBodyPipeChain) InsertChainCatchUpPipelined(chain []block.IBlock, _ bool, _ func(int) error, onDurable func(int)) (int, error) {
	for i, b := range chain {
		if b.Number64().Uint64() == c.at {
			return i, internal.ErrWrongBody
		}
		onDurable(i)
	}
	return len(chain), nil
}

// A pipelined insert split over several calls names the block that it ended at,
// and no other block of the range.
func TestPipelinedInsertNamesTheWrongBody(t *testing.T) {
	n := &pipeTestNotifier{epochLength: 4}
	c := &wrongBodyPipeChain{&pipeTestChain{enabled: true, n: n, fallbackAt: -1}, 10}
	s := newPipeTestService(t, c.pipeTestChain, n)
	s.cfg.chain = c
	blocks := pipeTestBlocks(14)
	_, imported, err := s.insertCatchUpBlocksMode(context.Background(), blocks, false, true)
	if imported != 9 {
		t.Fatalf("%d imported, want 9: %v", imported, err)
	}
	for i, b := range blocks {
		if got := sentWrongCopy(err, []block.IBlock{b}); got != (i == 9) {
			t.Fatalf("block %d named %v: %v", b.Number64().Uint64(), got, err)
		}
	}
}

// A block in a range answer that doesn't decode here puts a listed member at the
// end of the row and leaves its score alone. Any other peer, any other fault and
// any other chain are scored as before.
func TestRangeBlockOfAMemberNotScored(t *testing.T) {
	x := newBoundNet(t)
	member, other := peer.ID("a member"), peer.ID("another peer")
	x.s.SetMemberPeers([]peer.ID{member}, nil)
	undecodable := fmt.Errorf("%w: %w: %w", ErrInvalidFetchedData, v11.ErrRangeFault, v11.ErrRangeBlock)
	unlinked := fmt.Errorf("%w: %w", ErrInvalidFetchedData, v11.ErrRangeFault)
	addr := x.s.cfg.p2p.(*fakeP2P).realHost.Addrs()[0]
	for _, pid := range []peer.ID{member, other} {
		x.s.cfg.p2p.Peers().Add(nil, pid, addr, network.DirOutbound)
	}
	score := func(pid peer.ID) int {
		n, err := x.s.cfg.p2p.Peers().Scorers().BadResponsesScorer().Count(pid)
		if err != nil {
			return 0
		}
		return n
	}
	x.s.noteCatchUpRequestFailed(member, undecodable, true)
	x.s.noteCatchUpRequestFailed(other, undecodable, true)
	if score(member) != 0 || score(other) != 1 {
		t.Fatalf("scores %d and %d, want 0 and 1", score(member), score(other))
	}
	if x.s.catchUpBook.snapshot(member).failures != 1 {
		t.Fatal("the member keeps its place in the row")
	}
	x.s.noteCatchUpRequestFailed(member, unlinked, true)
	if score(member) != 1 {
		t.Fatalf("score %d after an unlinked range, want 1", score(member))
	}
	x.s.cfg.chain = otherProfileChain{x.c}
	x.s.noteCatchUpRequestFailed(member, undecodable, true)
	if score(member) != 2 {
		t.Fatalf("score %d on another chain, want 2", score(member))
	}
}
