// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package peers

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/n42blockchain/N42/common/utils"
	"github.com/n42blockchain/N42/proto/sync_pb"
)

// Peers connect, announce heights, are scored and pruned while others ask for
// them. Run it with -race. It ends only if no call takes the read lock twice
// while a writer waits.
func TestStatusConcurrentUse(t *testing.T) {
	p := newTestStatus(t, 8)
	addr, err := ma.NewMultiaddr("/ip4/10.0.0.1/tcp/61016")
	if err != nil {
		t.Fatal(err)
	}
	id := func(i int) peer.ID { return peer.ID(fmt.Sprint("peer-", i%64)) }
	height := func(i int) *sync_pb.Status {
		return &sync_pb.Status{CurrentHeight: utils.ConvertUint256IntToH256(uint256.NewInt(uint64(i)))}
	}
	bad, blocks := p.Scorers().BadResponsesScorer(), p.Scorers().BlockProviderScorer()
	all := []peer.ID{id(1), id(2), id(3)}
	calls := []func(i int){
		func(i int) { p.Add(nil, id(i), addr, network.DirInbound); p.SetConnectionState(id(i), PeerConnected) },
		func(i int) { p.SetConnectionState(id(i*7), PeerDisconnected); p.Prune() },
		func(i int) { p.SetChainState(id(i), height(i)); p.ForgetHeight(id(i * 3)) },
		func(i int) { p.SetPing(id(i), &sync_pb.Ping{}); p.RandomizeBackOff(id(i)) },
		func(i int) {
			bad.Increment(id(i))
			bad.Decay()
			blocks.IncrementProcessedBlocks(id(i), 1)
			blocks.Decay()
		},
		func(i int) { p.Scorers().GossipScorer().SetGossipData(id(i), 1, 1, nil) },
		func(i int) { p.Scorers().PeerStatusScorer().SetCurrentHeight(uint256.NewInt(uint64(i))) },
		func(int) { p.BestPeers(5, uint256.NewInt(0)) },
		func(i int) { p.QuorumHeight(2, uint256.NewInt(0)); p.PeerHeight(id(i)); p.HighestBlockNumber() },
		func(int) { p.PeersToPrune(); p.IsAboveInboundLimit(); p.All() },
		func(i int) { p.IsBad(id(i)); p.Bad(); p.Scorers().BadPeers(); p.Scorers().Score(id(i)) },
		func(i int) { _ = p.Scorers().ValidationError(id(i)); _, _ = p.GetPing(id(i)); p.IsReadyToDial(id(i)) },
		func(i int) { blocks.Sorted(all, nil); blocks.FormatScorePretty(id(i)) },
	}
	var wg sync.WaitGroup
	for _, call := range calls {
		wg.Go(func() {
			for i := range 2000 {
				call(i)
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the calls block each other")
	}
}
