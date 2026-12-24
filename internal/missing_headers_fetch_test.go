// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/internal/p2p/peers"
	"github.com/n42blockchain/N42/internal/p2p/peers/scorers"
	"github.com/n42blockchain/N42/internal/sync"
)

// fetchNet is the part of the network that a fetch by hash uses.
type fetchNet struct {
	p2p.P2P
	h  host.Host
	ps *pubsub.PubSub
	st *peers.Status
}

func newFetchHost(t *testing.T) host.Host {
	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func (f *fetchNet) Host() host.Host                   { return f.h }
func (f *fetchNet) PeerID() peer.ID                   { return f.h.ID() }
func (f *fetchNet) Peers() *peers.Status              { return f.st }
func (f *fetchNet) GetConfig() *conf.P2PConfig        { return &conf.P2PConfig{} }
func (f *fetchNet) PubSub() *pubsub.PubSub            { return f.ps }
func (f *fetchNet) Encoding() encoder.NetworkEncoding { return encoder.SszNetworkEncoder{} }
func (f *fetchNet) SetStreamHandler(topic string, fn network.StreamHandler) {
	f.h.SetStreamHandler(protocol.ID(topic), fn)
}
func (f *fetchNet) SubscribeToTopic(topic string, opts ...pubsub.SubOpt) (*pubsub.Subscription, error) {
	th, err := f.ps.Join(topic)
	if err != nil {
		return nil, err
	}
	return th.Subscribe(opts...)
}

// headerTaker is the consensus side: it gets the headers fetched for it.
type headerTaker struct{ got chan block.IHeader }

func (headerTaker) NotifyBlockImported(_, _ types.Hash)              {}
func (headerTaker) NotifyBlockChecked(_, _ types.Hash)               {}
func (headerTaker) NotifyBlockRejected(types.Hash)                   {}
func (headerTaker) NotifyBlockHeaderKnown(_, _ types.Hash, _ uint64) {}
func (h headerTaker) NotifyCommittedHeader(header block.IHeader)     { h.got <- header }

// A member that lost headers at or below its committed head fetches them for the
// committed head rule: the rule gets the header each time, no fork alarm is raised, no
// block is refused as bad, and the applied head stays.
func TestMissingHeadersFetchedForTheCommittedHead(t *testing.T) {
	const top = 420
	blocks, open := internal.MissingHeadersSource(t, top)
	byHash := map[types.Hash]*block.Block{}
	for _, b := range blocks {
		byHash[b.Hash()] = b
	}
	at := func(depths ...uint64) (hs []uint64) {
		for _, d := range depths {
			hs = append(hs, top-d)
		}
		return hs
	}
	for _, m := range []internal.MissingHeaders{
		{Gaps: at(100), Committed: top},
		{Gaps: at(100), NoRow: true, Committed: top},
		{Gaps: at(100), IndexOnly: true, Committed: top},
		{Gaps: at(400), Committed: top},
		{Gaps: at(400), NoRow: true, Committed: top},
		{Gaps: at(400), NoRow: true, IndexOnly: true, Committed: top},
		{Gaps: at(400, 100), Committed: top},
		{Gaps: at(400, 100), NoRow: true, Committed: top},
		{Gaps: at(400, 100), NoRow: true, IndexOnly: true, Committed: top},
		{Gaps: at(400), IndexOnly: true, Committed: top - 270},
		{Gaps: at(400), Committed: top - 270},
	} {
		t.Run(fmt.Sprintf("%+v", m), func(t *testing.T) {
			bc := open(t, m)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			h := newFetchHost(t)
			ps, err := pubsub.NewGossipSub(ctx, h)
			if err != nil {
				t.Fatal(err)
			}
			net := &fetchNet{h: h, ps: ps, st: peers.NewStatus(ctx, &peers.StatusConfig{PeerLimit: 8, ScorerParams: &scorers.Config{}})}
			got := make(chan block.IHeader, 8)
			s, err := sync.NewService(ctx, sync.WithP2P(net), sync.WithChainService(bc), sync.WithBlockImportNotifier(headerTaker{got}))
			if err != nil {
				t.Fatal(err)
			}
			remote := newFetchHost(t)
			remote.SetStreamHandler(protocol.ID(p2p.RPCBlockByHashTopicV1+net.Encoding().ProtocolSuffix()), func(st network.Stream) {
				defer func() { _ = st.Close() }()
				var hash types.Hash
				if _, err := io.ReadFull(st, hash[:]); err == nil && byHash[hash] != nil {
					_ = sync.WriteBlockChunk(st, bc, byHash[hash])
				}
			})
			if err := h.Connect(ctx, peer.AddrInfo{ID: remote.ID(), Addrs: remote.Addrs()}); err != nil {
				t.Fatal(err)
			}
			net.st.Add(nil, remote.ID(), remote.Addrs()[0], network.DirOutbound)
			net.st.SetConnectionState(remote.ID(), peers.PeerConnected)

			alarms := internal.ForkAlarmsForTest()
			for round := range 2 {
				if round > 0 {
					time.Sleep(2100 * time.Millisecond) // the interval of one hash
				}
				for _, g := range m.Gaps {
					want := blocks[g-1].Hash()
					s.FetchForCommittedHead(want)
					select {
					case hdr := <-got:
						if hdr.Hash() != want {
							t.Fatalf("round %d: got %x, want %x", round, hdr.Hash(), want)
						}
					case <-time.After(10 * time.Second):
						t.Fatalf("round %d: no header at %d", round, g)
					}
				}
			}
			if n := internal.ForkAlarmsForTest() - alarms; n != 0 {
				t.Errorf("%d fork alarms", n)
			}
			if num, hash := bc.AppliedHeadForTest(); num != top || hash != blocks[top-1].Hash() {
				t.Errorf("the applied head moved to %d %x", num, hash)
			}
		})
	}
}
