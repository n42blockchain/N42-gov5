// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package p2p

import (
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
)

// consensusShed offers every consensus message to the consensus service before
// the router notes it as seen, and takes out those the service keeps for later
// or refuses. What a topic validator refuses is not given to the node again
// for seenMessagesTTL, from whichever peer; what is taken out here still
// counts when another peer brings it.
type consensusShed struct {
	topic string
	take  func(from peer.ID, data []byte) bool
}

// SetConsensusShed sets the topic of the consensus messages and the function
// that says whether the router is not to have a message; it may keep the
// bytes. It is called on the router's only loop, once for each message, and
// must not block. Other topics and all control messages pass.
func (s *Service) SetConsensusShed(topic string, take func(from peer.ID, data []byte) bool) {
	s.consensusShed.Store(&consensusShed{topic: topic, take: take})
}

func (s *Service) inspectRPC(from peer.ID, rpc *pubsub.RPC) error {
	shed := s.consensusShed.Load()
	if shed == nil || rpc == nil {
		return nil
	}
	first := -1
	for i, m := range rpc.Publish {
		if m.GetTopic() == shed.topic && shed.take(from, m.GetData()) {
			first = i
			break
		}
	}
	if first < 0 {
		return nil
	}
	keep := rpc.Publish[:first:first] // the slice of the RPC itself stays as it came
	for _, m := range rpc.Publish[first+1:] {
		if m.GetTopic() != shed.topic || !shed.take(from, m.GetData()) {
			keep = append(keep, m)
		}
	}
	rpc.Publish = keep
	return nil
}
