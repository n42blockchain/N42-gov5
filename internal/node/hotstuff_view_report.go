// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-1 transport: the hotstuff p2p adapter speaks
// /rpc/view_report/1/ssz_snappy, so hotstuff.Service serves view reports
// and, while abstaining (AM43), requests them from every connected peer.

package node

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/log"
)

var _ hotstuff.ViewReportNetwork = (*hotstuffP2PAdapter)(nil)

// viewReportServeDeadline bounds one served request.
const viewReportServeDeadline = 5 * time.Second

func (a *hotstuffP2PAdapter) viewReportProtocol() protocol.ID {
	return protocol.ID(p2p.RPCViewReportTopicV1 + a.Encoding().ProtocolSuffix())
}

// ServeViewReports registers the responder. A malformed request, a refused
// one (rate limit) or a failed write resets the stream: a no-reply.
func (a *hotstuffP2PAdapter) ServeViewReports(handler func(types.Hash, peer.ID) ([]byte, bool)) {
	h := a.Host()
	if h == nil {
		return
	}
	h.SetStreamHandler(a.viewReportProtocol(), func(stream network.Stream) {
		_ = stream.SetDeadline(time.Now().Add(viewReportServeDeadline))
		nonce, err := p2p.ReadViewReportRequest(stream)
		if err != nil {
			log.Debug("view report: bad request", "peer", stream.Conn().RemotePeer(), "err", err)
			_ = stream.Reset()
			return
		}
		body, ok := handler(types.Hash(nonce), stream.Conn().RemotePeer())
		if !ok {
			_ = stream.Reset()
			return
		}
		if err := p2p.WriteViewReportResponse(stream, body); err != nil {
			_ = stream.Reset()
			return
		}
		_ = stream.Close()
	})
}

// RequestViewReports sends nonce to every connected peer, one stream each,
// and delivers every response body read within timeout. A frame over its
// cap counts against the peer (check 1); any other failure is a no-reply.
func (a *hotstuffP2PAdapter) RequestViewReports(ctx context.Context, nonce types.Hash, timeout time.Duration) <-chan hotstuff.ViewReportReply {
	peers := a.ConnectedPeers()
	out := make(chan hotstuff.ViewReportReply, len(peers))
	h := a.Host()
	if h == nil || len(peers) == 0 {
		close(out)
		return out
	}
	proto := a.viewReportProtocol()
	var wg sync.WaitGroup
	for _, pid := range peers {
		wg.Add(1)
		go func(pid peer.ID) {
			defer wg.Done()
			body, err := requestViewReport(ctx, h, pid, proto, nonce, timeout)
			if err != nil {
				if errors.Is(err, p2p.ErrViewReportOversize) {
					a.PenalizeViewReportPeer(pid, err)
				}
				return
			}
			out <- hotstuff.ViewReportReply{From: pid, Body: body}
		}(pid)
	}
	go func() {
		wg.Wait()
		close(out)
	}()
	return out
}

func requestViewReport(ctx context.Context, h interface {
	NewStream(context.Context, peer.ID, ...protocol.ID) (network.Stream, error)
}, pid peer.ID, proto protocol.ID, nonce types.Hash, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stream, err := h.NewStream(ctx, pid, proto)
	if err != nil {
		return nil, err // not negotiated: a v1.3 peer, a no-reply
	}
	defer stream.Close()
	if d, ok := ctx.Deadline(); ok {
		_ = stream.SetDeadline(d)
	}
	if err := p2p.WriteViewReportRequest(stream, nonce); err != nil {
		_ = stream.Reset()
		return nil, err
	}
	if err := stream.CloseWrite(); err != nil {
		_ = stream.Reset()
		return nil, err
	}
	body, err := p2p.ReadViewReportResponse(stream)
	if err != nil {
		_ = stream.Reset()
		return nil, err
	}
	return body, nil
}

// PenalizeViewReportPeer counts a provably bad reply like one gossip Reject:
// one bad response on the peer's score.
func (a *hotstuffP2PAdapter) PenalizeViewReportPeer(pid peer.ID, err error) {
	log.Debug("view report: bad reply", "peer", pid, "err", err)
	if ps := a.Peers(); ps != nil {
		if sc := ps.Scorers(); sc != nil {
			sc.BadResponsesScorer().Increment(pid)
		}
	}
}
