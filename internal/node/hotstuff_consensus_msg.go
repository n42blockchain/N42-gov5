// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM42 transport: the hotstuff p2p adapter speaks
// /rpc/consensus_msg/1/ssz_snappy, so a Timeout re-broadcast reaches peers
// whose gossip duplicate cache would hold it back. A peer without the
// protocol fails stream negotiation; the sender ignores that.

package node

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/multiformats/go-multistream"

	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/log"
)

var (
	_ hotstuff.ConsensusMsgNetwork        = (*hotstuffP2PAdapter)(nil)
	_ hotstuff.ConsensusMsgPeerLimiter    = (*hotstuffP2PAdapter)(nil)
	_ hotstuff.ConsensusMsgSupportChecker = (*hotstuffP2PAdapter)(nil)
)

// consensusMsgServeDeadline bounds one served request.
const consensusMsgServeDeadline = 5 * time.Second

func (a *hotstuffP2PAdapter) consensusMsgProtocol() protocol.ID {
	return protocol.ID(p2p.RPCConsensusMsgTopicV1 + a.Encoding().ProtocolSuffix())
}

// ServeConsensusMsgs registers the server: one request, one answer byte,
// then the stream closes. A request that does not frame (a length over the
// bound, a bad snappy stream) is answered 1.
func (a *hotstuffP2PAdapter) ServeConsensusMsgs(handler func([]byte, peer.ID) byte) {
	h := a.Host()
	if h == nil {
		return
	}
	h.SetStreamHandler(a.consensusMsgProtocol(), func(stream network.Stream) {
		_ = stream.SetDeadline(time.Now().Add(consensusMsgServeDeadline))
		from := stream.Conn().RemotePeer()
		envelope, err := p2p.ReadConsensusMsgRequest(stream, hotstuff.ConsensusMsgMaxEnvelope)
		res := byte(p2p.ConsensusMsgInvalid)
		if err != nil {
			log.Debug("consensus_msg: bad request", "peer", from, "err", err)
		} else {
			res = handler(envelope, from)
		}
		if err := p2p.WriteConsensusMsgResult(stream, p2p.ConsensusMsgResult(res)); err != nil {
			_ = stream.Reset()
			return
		}
		_ = stream.Close()
	})
}

// ConsensusMsgPeerLimit is the peer store's limit on connected peers,
// inbound and outbound together (zero when unknown).
func (a *hotstuffP2PAdapter) ConsensusMsgPeerLimit() int {
	if st := a.Peers(); st != nil {
		return st.MaxPeerLimit()
	}
	return 0
}

// ConsensusMsgConnected reports whether pid has a live connection.
func (a *hotstuffP2PAdapter) ConsensusMsgConnected(pid peer.ID) bool {
	h := a.Host()
	return h != nil && h.Network().Connectedness(pid) == network.Connected
}

// ConsensusMsgPeers lists the connected peers: a re-broadcast goes to all
// of them (n is small), members or not yet mapped.
func (a *hotstuffP2PAdapter) ConsensusMsgPeers() []peer.ID {
	return a.ConnectedPeers()
}

// classifyConsensusMsgNegotiation marks a stream-negotiation failure that
// means "the peer does not speak the protocol" with
// hotstuff.ErrConsensusMsgUnsupported; a timeout, a cancelled context or a
// dial failure is returned as is.
func classifyConsensusMsgNegotiation(err error) error {
	var ns multistream.ErrNotSupported[protocol.ID]
	if errors.As(err, &ns) || errors.Is(err, multistream.ErrNoProtocols) {
		return fmt.Errorf("%w: %w", hotstuff.ErrConsensusMsgUnsupported, err)
	}
	return err
}

// ConsensusMsgSupported reports whether the peerstore (identify) lists the
// protocol for pid.
func (a *hotstuffP2PAdapter) ConsensusMsgSupported(pid peer.ID) bool {
	h := a.Host()
	if h == nil {
		return false
	}
	got, err := h.Peerstore().SupportsProtocols(pid, a.consensusMsgProtocol())
	return err == nil && len(got) > 0
}

// SendConsensusMsg sends one envelope to pid on its own stream and returns
// the answer byte.
func (a *hotstuffP2PAdapter) SendConsensusMsg(ctx context.Context, pid peer.ID, envelope []byte, timeout time.Duration) (byte, error) {
	h := a.Host()
	if h == nil {
		return 0, errors.New("consensus_msg: no host")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stream, err := h.NewStream(ctx, pid, a.consensusMsgProtocol())
	if err != nil {
		return 0, classifyConsensusMsgNegotiation(err)
	}
	defer stream.Close()
	if d, ok := ctx.Deadline(); ok {
		_ = stream.SetDeadline(d)
	}
	if err := p2p.WriteConsensusMsgRequest(stream, envelope, hotstuff.ConsensusMsgMaxEnvelope); err != nil {
		_ = stream.Reset()
		return 0, err
	}
	if err := stream.CloseWrite(); err != nil {
		_ = stream.Reset()
		return 0, err
	}
	res, err := p2p.ReadConsensusMsgResult(stream)
	if err != nil {
		_ = stream.Reset()
		return 0, err
	}
	return byte(res), nil
}
