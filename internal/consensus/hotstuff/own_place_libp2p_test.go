//go:build !race

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	"google.golang.org/protobuf/proto"

	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

// Over the real p2p service: a peer fills its bound with false messages, brings the true
// one, and more false ones push that out. An honest peer brings the same bytes later. The
// router has not noted them, so they count. This holds with the line of a peer in debt alone;
// the places of the own key are the subject of own_place_test.go.
func TestDroppedOwnMessageFromAnotherPeerRealLibp2p(t *testing.T) {
	alSkipShort(t)
	member, flooder, honest := alNewP2P(t), alNewP2P(t), alNewP2P(t)
	topic := fmt.Sprintf(p2p.HotStuffConsensusTopicFormat, p1TestIdentity.GenesisHash[:4])
	enc := &encoder.SszNetworkEncoder{}
	r := newGivenRig(t, flooder.Host().ID(), honest.Host().ID())
	full := topic + enc.ProtocolSuffix()
	for _, s := range []*p2p.Service{member, flooder, honest} {
		s.Start()
	}
	// As Service.registerConsensusTopicValidator does.
	if err := member.PubSub().RegisterTopicValidator(full, pubsub.ValidatorEx(r.n.s.consensusTopicValidator(enc, r.late)),
		pubsub.WithValidatorConcurrency(consensusValidatorConcurrency)); err != nil {
		t.Fatal(err)
	}
	came := map[peer.ID]chan struct{}{flooder.Host().ID(): make(chan struct{}, 4096), honest.Host().ID(): make(chan struct{}, 4096)}
	member.SetConsensusShed(full, func(from peer.ID, data []byte) bool {
		defer func() { came[from] <- struct{}{} }()
		return r.n.s.takeConsensusMessage(from, data)
	})
	r.n.s.startHeldLoops(full, enc)
	for _, s := range []*p2p.Service{member, flooder, honest} {
		if _, err := s.SubscribeToTopic(full); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []*p2p.Service{flooder, honest} {
		alConnect(s, member)
		alSettle(t, s, member, true)
	}
	time.Sleep(2 * time.Second) // subscriptions propagate, gossipsub heartbeats graft
	send := func(s *p2p.Service, data []byte) {
		t.Helper()
		if s == flooder {
			r.owes(s.Host().ID())
		}
		if err := s.PublishToTopic(context.Background(), full, data); err != nil {
			t.Fatal(err)
		}
		select {
		case <-came[s.Host().ID()]:
		case <-time.After(10 * time.Second):
			t.Fatal("the message does not arrive")
		}
	}
	const n = ownListed + waitConfigured
	for i := range n {
		send(flooder, r.falseVote(arrivedSelf, i))
	}
	own := vtfGossip(t, r.ownVote(MsgCommitVote, ownAbove))
	send(flooder, own)
	for i := range n {
		send(flooder, r.falseVote(arrivedSelf, n+i))
	}
	for _, m := range r.n.s.arrivedByNow() {
		if string(m.data) == string(own) {
			t.Fatal("the flooder's copy still waits, it was to be dropped")
		}
	}
	send(honest, own)
	r.waitsAbove(ownAbove)
}

// The same as TestGivenFloorAndAFloodThatTheRouterDrops over the real p2p service: raw
// RPCs whose messages carry a sequence number, which the router refuses before any
// validator.
func TestGivenFloorAndAFloodThatTheRouterDropsRealLibp2p(t *testing.T) {
	alSkipShort(t)
	for _, voter := range []uint32{1, arrivedSelf} {
		member := alNewP2P(t)
		flooder, err := libp2p.New(libp2p.NoListenAddrs)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = flooder.Close() })
		enc := &encoder.SszNetworkEncoder{}
		full := fmt.Sprintf(p2p.HotStuffConsensusTopicFormat, p1TestIdentity.GenesisHash[:4]) + enc.ProtocolSuffix()
		r := newGivenRig(t, flooder.ID())
		member.Start()
		if err := member.PubSub().RegisterTopicValidator(full, pubsub.ValidatorEx(r.n.s.consensusTopicValidator(enc, r.late)),
			pubsub.WithValidatorConcurrency(consensusValidatorConcurrency)); err != nil {
			t.Fatal(err)
		}
		came := make(chan struct{}, 2*routedFlood)
		member.SetConsensusShed(full, func(from peer.ID, data []byte) bool {
			defer func() { came <- struct{}{} }()
			return r.n.s.takeConsensusMessage(from, data)
		})
		r.n.s.startHeldLoops(full, enc)
		if _, err := member.SubscribeToTopic(full); err != nil {
			t.Fatal(err)
		}
		if err := flooder.Connect(context.Background(), peer.AddrInfo{ID: member.Host().ID(), Addrs: member.Host().Addrs()}); err != nil {
			t.Fatal(err)
		}
		st, err := flooder.NewStream(context.Background(), member.Host().ID(), pubsub.GossipSubID_v11)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < routedFlood; {
			rpc := &pb.RPC{}
			for range 120 {
				rpc.Publish = append(rpc.Publish, &pb.Message{Data: r.falseVote(voter, i), Topic: &full, Seqno: []byte{1}})
				i++
			}
			b, err := proto.Marshal(rpc)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.Write(append(binary.AppendUvarint(nil, uint64(len(b))), b...)); err != nil {
				t.Fatal(err)
			}
			for range 120 {
				select {
				case <-came:
				case <-time.After(10 * time.Second):
					t.Fatal("does not arrive")
				}
			}
			time.Sleep(passWindow + 5*time.Millisecond)
		}
		r.afterRoutedFlood()
	}
}
