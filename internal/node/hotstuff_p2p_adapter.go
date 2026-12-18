// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Bridges the native p2p.P2P interface to hotstuff.P2PDirectSender, the
// direct libp2p stream send/receive capability HotStuff's Rotor needs for
// leader-direct votes and single-hop proposal relay. Without this adapter,
// hotstuff.Service's type assertion to P2PDirectSender always fails (no
// concrete type in the codebase implements SendRawBytes), so Rotor silently
// falls back to full gossip broadcast for every message, regardless of
// whether its peer registry (see learnValidatorPeer in hotstuff/service.go)
// is populated.

package node

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/params"
)

// Compile-time check: *hotstuffP2PAdapter must satisfy hotstuff.P2PDirectSender,
// the whole point of this file. Catches signature drift in either package.
var _ hotstuff.P2PDirectSender = (*hotstuffP2PAdapter)(nil)

// The AM42 start announcement waits for a consensus-topic peer through it.
var _ hotstuff.TopicPeerCounter = (*hotstuffP2PAdapter)(nil)

// rotorStreamDeadline bounds how long a single relay/direct-send stream may
// block on read or write, so a slow or unresponsive peer cannot leak a
// goroutine per stream.
const rotorStreamDeadline = 10 * time.Second

// hotstuffP2PAdapter wraps p2p.P2P and adds the three methods
// hotstuff.P2PDirectSender needs beyond P2PPublisher. p2p.P2P already has its
// own SetStreamHandler(topic string, handler network.StreamHandler) — used by
// the sync and messaging layers for their own wire protocols — so this type
// defines its own SetStreamHandler with hotstuff's (data []byte, from peer.ID)
// signature directly on the adapter, which shadows the embedded interface's
// method for callers holding a *hotstuffP2PAdapter (the embedded one remains
// reachable via .P2P.SetStreamHandler for any other caller).
type hotstuffP2PAdapter struct {
	p2p.P2P

	// streamLimit bounds one direct consensus stream body; zero means the
	// shared gossip cap (encoder.MaxGossipSize).
	streamLimit int64
}

// newHotstuffP2PAdapter wraps a p2p.P2P so it satisfies hotstuff.P2PDirectSender.
func newHotstuffP2PAdapter(svc p2p.P2P) *hotstuffP2PAdapter {
	return &hotstuffP2PAdapter{P2P: svc}
}

// newHotstuffP2PAdapterFor is newHotstuffP2PAdapter for a given chain. On a
// Profile-1 chain the gossip cap is maxBlockBytes (B15), so a direct
// consensus stream is bounded by the consensus message cap instead (G5:
// hotstuff.MaxConsensusMsg decoded, its snappy maximum on the wire).
func newHotstuffP2PAdapterFor(svc p2p.P2P, cfg *params.ChainConfig) *hotstuffP2PAdapter {
	a := newHotstuffP2PAdapter(svc)
	if cfg.IsProfile1() {
		a.streamLimit = int64(hotstuff.MaxConsensusWireMsg)
	}
	return a
}

// DenyPeerFor forwards the consensus member gate's local deny to the P2P
// service when it supports one (p2p.Service does).
func (a *hotstuffP2PAdapter) DenyPeerFor(pid peer.ID, d time.Duration) {
	if dn, ok := a.P2P.(interface {
		DenyPeerFor(peer.ID, time.Duration)
	}); ok {
		dn.DenyPeerFor(pid, d)
	}
}

// ConsensusGossipGuardEnabled forwards the PROTOTYPE consensus gossip guard
// switch of the P2P service (false when it has none), so the hotstuff
// consensus topic validator is registered inline with BLS verification.
func (a *hotstuffP2PAdapter) ConsensusGossipGuardEnabled() bool {
	if g, ok := a.P2P.(interface{ ConsensusGossipGuardEnabled() bool }); ok {
		return g.ConsensusGossipGuardEnabled()
	}
	return false
}

// SetConsensusSignerLane forwards the PROTOTYPE guard's own-signed lane
// setup to the P2P service (false when it has no guard).
func (a *hotstuffP2PAdapter) SetConsensusSignerLane(decode func(topic string, data []byte) (int, bool), peerIndex map[peer.ID]int) bool {
	if g, ok := a.P2P.(interface {
		SetConsensusSignerLane(func(string, []byte) (int, bool), map[peer.ID]int) bool
	}); ok {
		return g.SetConsensusSignerLane(decode, peerIndex)
	}
	return false
}

// TopicPeerCount returns how many peers are subscribed to topic (zero when
// the topic cannot be joined).
func (a *hotstuffP2PAdapter) TopicPeerCount(topic string) int {
	t, err := a.JoinTopic(topic)
	if err != nil || t == nil {
		return 0
	}
	return len(t.ListPeers())
}

// SendRawBytes opens a new libp2p stream to pid on the given protocol
// (topic), writes data, and closes the write side so the remote handler's
// io.ReadAll sees EOF.
func (a *hotstuffP2PAdapter) SendRawBytes(ctx context.Context, data []byte, topic string, pid peer.ID) error {
	h := a.Host()
	if h == nil {
		return fmt.Errorf("hotstuff p2p adapter: host unavailable")
	}
	stream, err := h.NewStream(ctx, pid, protocol.ID(topic))
	if err != nil {
		return err
	}
	defer stream.Close()

	deadline := time.Now().Add(rotorStreamDeadline)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = stream.SetWriteDeadline(deadline)

	if _, err := stream.Write(data); err != nil {
		_ = stream.Reset()
		return err
	}
	return stream.CloseWrite()
}

// SetStreamHandler registers a protocol handler on the p2p host that reads a
// full stream body and hands (bytes, sender peer.ID) to handler — the shape
// Rotor's relay/direct-send path expects.
func (a *hotstuffP2PAdapter) SetStreamHandler(topic string, handler func(data []byte, from peer.ID)) {
	h := a.Host()
	if h == nil {
		return
	}
	h.SetStreamHandler(protocol.ID(topic), func(stream network.Stream) {
		defer stream.Close()
		_ = stream.SetReadDeadline(time.Now().Add(rotorStreamDeadline))
		data, err := readRotorStreamLimit(stream, a.streamLimit)
		if err != nil {
			// Log rather than drop silently: an oversized payload here is the
			// same class of failure as an unpropagatable block, and without a
			// message the symptom is an unexplained consensus stall.
			log.Debug("hotstuff rotor stream read failed", "topic", topic,
				"peer", stream.Conn().RemotePeer().String(), "err", err)
			_ = stream.Reset()
			return
		}
		handler(data, stream.Conn().RemotePeer())
	})
}

func readRotorStream(r io.Reader) ([]byte, error) {
	return readRotorStreamLimit(r, 0)
}

// readRotorStreamLimit reads one direct stream body of at most limit bytes
// (zero: the shared gossip cap).
func readRotorStreamLimit(r io.Reader, limit int64) ([]byte, error) {
	// Direct streams bypass GossipSub's WithMaxMessageSize gate but carry the
	// same snappy gossip envelope. Apply the same 1 MiB bound before allocating
	// the full body so a peer cannot hold many handlers on unbounded io.ReadAll.
	if limit <= 0 {
		limit = int64(encoder.MaxGossipSize)
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("hotstuff p2p adapter: stream exceeds %d bytes", limit)
	}
	return data, nil
}

// ConnectedPeers returns the peer IDs of all currently connected peers, read
// directly from the libp2p host — Rotor uses this only for diagnostics today,
// but it's part of the P2PDirectSender contract.
func (a *hotstuffP2PAdapter) ConnectedPeers() []peer.ID {
	h := a.Host()
	if h == nil {
		return nil
	}
	return h.Network().Peers()
}

// The p2p service and this adapter both provide HotStuff's subscriber-gated
// timeout publish.
var (
	_ hotstuff.SubscribedPublisher = (*p2p.Service)(nil)
	_ hotstuff.SubscribedPublisher = (*hotstuffP2PAdapter)(nil)
)

// PublishToTopicWhenSubscribed forwards to the wrapped service's subscriber-
// gated publish (HotStuff timeouts use it; see p2p.Service). A wrapped P2P
// without it publishes immediately.
func (a *hotstuffP2PAdapter) PublishToTopicWhenSubscribed(ctx context.Context, topic string, data []byte, minSubscribers int, maxWait time.Duration) error {
	if sp, ok := a.P2P.(hotstuff.SubscribedPublisher); ok {
		return sp.PublishToTopicWhenSubscribed(ctx, topic, data, minSubscribers, maxWait)
	}
	return a.PublishToTopic(ctx, topic, data)
}
