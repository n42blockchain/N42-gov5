// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"context"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/p2p"
	n42sync "github.com/n42blockchain/N42/internal/sync"
	"github.com/n42blockchain/N42/params"
)

// startSyncForTest runs the block sync service of bc on a loopback host.
func startSyncForTest(t *testing.T, bc *internal.BlockChain, genesis types.Hash, opts ...n42sync.Option) (*n42sync.Service, *p2p.Service) {
	t.Helper()
	dir := t.TempDir()
	net, err := p2p.NewService(context.Background(), genesis,
		&conf.P2PConfig{DataDir: dir, LocalIP: "127.0.0.1", MaxPeers: 8, NoDiscovery: true}, conf.NodeConfig{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := n42sync.NewService(context.Background(), append(opts, n42sync.WithP2P(net), n42sync.WithChainService(bc))...)
	if err != nil {
		t.Fatal(err)
	}
	svc.RegisterHandlers()
	net.Start()
	t.Cleanup(func() {
		_ = svc.Stop()
		_ = net.Stop()
		_ = net.Host().Close()
	})
	return svc, net
}

// The node that ran on holds only the header of the block both started from,
// as members of other clients do. It can still bring the other to its own
// head: nothing below the first block above the bundle is needed.
func TestSnapshotNodeCatchesUpFromAnotherSnapshotNode(t *testing.T) {
	f := internal.NewSnapshotJoinForTest(t)
	n42sync.ConfigureProfile1(f.Config) // serve committed blocks only, as a validator does
	t.Cleanup(func() { n42sync.ConfigureProfile1(&params.ChainConfig{}) })
	pivot := f.Blocks[f.Pivot-1]
	if len(pivot.Transactions()) == 0 {
		t.Fatal("setup: the bundle's block has no transaction")
	}
	top := uint64(len(f.Blocks))
	ahead, behind := f.Joiner(t, top), f.Joiner(t, f.Pivot)
	f.DropPivotBody(t, ahead)
	genesis := behind.GenesisBlock().Hash()
	_, serving := startSyncForTest(t, ahead, genesis)
	svc, asking := startSyncForTest(t, behind, genesis)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := asking.Host().Connect(ctx, peer.AddrInfo{ID: serving.Host().ID(), Addrs: serving.Host().Addrs()}); err != nil {
		t.Fatal(err)
	}

	// Block top-1 is committed at the serving node; a target from a verified
	// commit QC is what consensus hands to CatchUpTo.
	target := f.Blocks[top-2]
	for ctx.Err() == nil && !behind.HasAppliedBlock(target.Hash(), top-1) {
		svc.CatchUpTo(top - 1)
		time.Sleep(50 * time.Millisecond)
	}
	if !behind.HasAppliedBlock(target.Hash(), top-1) {
		t.Fatalf("block %d not applied, the node stands at %d", top-1, behind.CurrentBlock().Number64().Uint64())
	}
}
