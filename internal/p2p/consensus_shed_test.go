// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package p2p

import (
	"context"
	"fmt"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
)

// Three nodes over a real gossipsub: member, relay and node, all connected.
// The node refuses everything the member delivers. What the member AUTHORED
// must still arrive, through the relay, and every other topic as well. The
// second case shows why the refusal has its place before the router's record.
func TestPausedMemberArrivesThroughOthers(t *testing.T) {
	const consensus, other = "/n42/test/consensus", "/n42/test/other"
	const count = 40
	for _, early := range []bool{true, false} {
		t.Run(fmt.Sprintf("refused before seen=%v", early), func(t *testing.T) {
			mn, err := mocknet.FullMeshConnected(3)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mn.Close() })
			hosts := mn.Hosts()
			member, relay := hosts[0], hosts[1]
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			shed := &Service{}
			if early {
				shed.SetConsensusShed(consensus, func(from peer.ID, _ []byte) bool { return from == member.ID() })
			}
			var ps [3]*pubsub.PubSub
			for i, h := range hosts {
				opts := []pubsub.Option{pubsub.WithPeerOutboundQueueSize(1024), pubsub.WithValidateQueueSize(1024)}
				if i == 2 {
					opts = append(opts, pubsub.WithAppSpecificRpcInspector(shed.inspectRPC))
				}
				if ps[i], err = pubsub.NewGossipSub(ctx, h, opts...); err != nil {
					t.Fatal(err)
				}
			}
			if !early {
				if err := ps[2].RegisterTopicValidator(consensus, func(_ context.Context, from peer.ID, _ *pubsub.Message) pubsub.ValidationResult {
					if from == member.ID() {
						return pubsub.ValidationIgnore
					}
					return pubsub.ValidationAccept
				}); err != nil {
					t.Fatal(err)
				}
			}
			topics := map[string]*pubsub.Topic{}
			subs := map[string]*pubsub.Subscription{}
			for i := range ps {
				for _, name := range []string{consensus, other} {
					th, err := ps[i].Join(name)
					if err != nil {
						t.Fatal(err)
					}
					sub, err := th.Subscribe(pubsub.WithBufferSize(1024))
					if err != nil {
						t.Fatal(err)
					}
					if i == 0 {
						topics[name] = th
					}
					if i == 2 {
						subs[name] = sub
					}
				}
			}
			for _, th := range topics {
				for len(th.ListPeers()) < 2 {
					if ctx.Err() != nil {
						t.Fatal("no mesh")
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
			time.Sleep(1500 * time.Millisecond) // one heartbeat: the mesh is grafted

			for i := range count {
				for name, th := range topics {
					if err := th.Publish(ctx, []byte(fmt.Sprintf("%s %d", name, i))); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(2 * time.Millisecond)
			}
			got := func(sub *pubsub.Subscription, want int) (n, direct int) {
				wait, stop := context.WithTimeout(ctx, 4*time.Second)
				defer stop()
				for n < want {
					m, err := sub.Next(wait)
					if err != nil {
						return n, direct
					}
					n++
					if m.ReceivedFrom == member.ID() {
						direct++
					} else if m.ReceivedFrom != relay.ID() {
						t.Errorf("a message from %s", m.ReceivedFrom)
					}
				}
				return n, direct
			}
			if n, _ := got(subs[other], count); n != count {
				t.Errorf("another topic: %d of %d arrived", n, count)
			}
			n, direct := got(subs[consensus], count)
			if direct != 0 {
				t.Errorf("%d came from the refused member itself", direct)
			}
			if early && n != count {
				t.Errorf("%d of %d arrived through the relay", n, count)
			}
			if !early && n == count {
				t.Error("nothing was lost: this case no longer shows why the refusal must come first")
			}
		})
	}
}
