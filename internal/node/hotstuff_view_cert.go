// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// TC gap rule transport: the hotstuff p2p adapter speaks
// /rpc/view_cert/1/ssz_snappy, so hotstuff.Service serves view certificates
// and asks connected peers for them (R3). A peer without the protocol (a
// v1.3 binary) fails stream negotiation: no reply.

package node

import (
	"context"
	"errors"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/log"
)

var _ hotstuff.ViewCertNetwork = (*hotstuffP2PAdapter)(nil)

// viewCertServeDeadline bounds one served request.
const viewCertServeDeadline = 5 * time.Second

func (a *hotstuffP2PAdapter) viewCertProtocol() protocol.ID {
	return protocol.ID(p2p.RPCViewCertTopicV1 + a.Encoding().ProtocolSuffix())
}

// ServeViewCerts registers the server. A malformed request, a refused one
// (not a member, over the rate) or a failed write resets the stream: a
// no-reply. A nil body is answered RESOURCE_UNAVAILABLE.
func (a *hotstuffP2PAdapter) ServeViewCerts(handler func(uint64, peer.ID) ([]byte, bool)) {
	h := a.Host()
	if h == nil {
		return
	}
	h.SetStreamHandler(a.viewCertProtocol(), func(stream network.Stream) {
		_ = stream.SetDeadline(time.Now().Add(viewCertServeDeadline))
		view, err := p2p.ReadViewCertRequest(stream)
		if err != nil {
			log.Debug("view cert: bad request", "peer", stream.Conn().RemotePeer(), "err", err)
			_ = stream.Reset()
			return
		}
		body, ok := handler(view, stream.Conn().RemotePeer())
		if !ok {
			_ = stream.Reset()
			return
		}
		if body == nil {
			err = p2p.WriteViewCertUnavailable(stream)
		} else {
			err = p2p.WriteViewCertResponse(stream, body)
		}
		if err != nil {
			_ = stream.Reset()
			return
		}
		_ = stream.Close()
	})
}

// ViewCertPeers lists the connected peers. The asker cannot tell a member
// from another peer before it learned its validator mapping, so it asks
// every connected peer; servers answer members only.
func (a *hotstuffP2PAdapter) ViewCertPeers() []peer.ID {
	return a.ConnectedPeers()
}

// RequestViewCert asks pid for view on one stream: the body, nil for
// RESOURCE_UNAVAILABLE, or an error for no reply. A frame over its cap
// counts against the peer; any other failure is a no-reply.
func (a *hotstuffP2PAdapter) RequestViewCert(ctx context.Context, pid peer.ID, view uint64, timeout time.Duration) ([]byte, error) {
	h := a.Host()
	if h == nil {
		return nil, errors.New("view cert: no host")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stream, err := h.NewStream(ctx, pid, a.viewCertProtocol())
	if err != nil {
		return nil, err // not negotiated: a v1.3 peer, a no-reply
	}
	defer stream.Close()
	if d, ok := ctx.Deadline(); ok {
		_ = stream.SetDeadline(d)
	}
	if err := p2p.WriteViewCertRequest(stream, view); err != nil {
		_ = stream.Reset()
		return nil, err
	}
	if err := stream.CloseWrite(); err != nil {
		_ = stream.Reset()
		return nil, err
	}
	body, err := p2p.ReadViewCertResponse(stream)
	switch {
	case errors.Is(err, p2p.ErrViewCertUnavailable):
		return nil, nil
	case err != nil:
		_ = stream.Reset()
		if errors.Is(err, p2p.ErrViewReportOversize) {
			a.PenalizeViewCertPeer(pid, err)
		}
		return nil, err
	}
	return body, nil
}

// PenalizeViewCertPeer counts a reply that failed decoding or verification
// like one gossip Reject, through the view_report penalty path.
func (a *hotstuffP2PAdapter) PenalizeViewCertPeer(pid peer.ID, err error) {
	a.PenalizeViewReportPeer(pid, err)
}
