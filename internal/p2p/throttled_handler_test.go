// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package p2p

import (
	"bytes"
	"testing"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pubsubpb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
)

// A message pubsub throttles reaches the topic's handler with its bytes and
// the delivering peer; other rejections, other topics and a removed handler
// do not.
func TestThrottledHandler(t *testing.T) {
	s := newTestService(t)
	g := gossipTracer{host: s.host, throttled: &s.throttledHandlers}
	topic, other := "/n42/hotstuff/consensus/ssz_snappy", "/n42/other"
	var got []byte
	var from peer.ID
	calls := 0
	s.SetThrottledHandler(topic, func(p peer.ID, data []byte) { calls++; from, got = p, data })
	msg := func(tp string) *pubsub.Message {
		return &pubsub.Message{Message: &pubsubpb.Message{Topic: &tp, Data: []byte{1, 2, 3}}, ReceivedFrom: "relay"}
	}
	g.RejectMessage(msg(topic), pubsub.RejectValidationThrottled)
	if calls != 1 || from != "relay" || !bytes.Equal(got, []byte{1, 2, 3}) {
		t.Fatalf("calls %d from %q data %x", calls, from, got)
	}
	g.RejectMessage(msg(topic), pubsub.RejectValidationIgnored)
	g.RejectMessage(msg(topic), pubsub.RejectValidationQueueFull) // before the seen mark
	g.RejectMessage(msg(other), pubsub.RejectValidationThrottled)
	s.SetThrottledHandler(topic, nil)
	g.RejectMessage(msg(topic), pubsub.RejectValidationThrottled)
	if calls != 1 {
		t.Fatalf("%d calls, want 1", calls)
	}
}
