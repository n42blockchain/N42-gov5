// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// /rpc/commit_qc/1/ssz_snappy (N42 sync standard §5.2): the anchor for an
// unanchored range tail, for observers that receive no Decide, and for
// state-sync pivots. The payload is the commit_qc/1 layout the offline
// snapshot bundle already uses (snapshotjoin.EncodeAnchor):
//
//	qc_len u32 ‖ QC wire ‖ header_count u16 ‖ header_count × (u32 len ‖ RLP header)

package sync

import (
	"context"
	"errors"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/sync/syncwire"
	"github.com/n42blockchain/N42/internal/sync/v11"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
)

func (s *Service) commitQCHandler(ctx context.Context, pid peer.ID, raw []byte, stream network.Stream) {
	req, err := syncwire.DecodeCommitQCRequest(raw)
	if err != nil {
		writeV11(stream, syncwire.AppendError(nil, syncwire.CodeInvalidRequest, err.Error()))
		return
	}
	var (
		payload []byte
		code    byte
		msg     string
	)
	head := currentBlockNumberOrZero(s.cfg.chain)
	if ceil, ok := s.committedServeCeiling(); ok {
		head = ceil
	}
	if err := s.cfg.chain.DB().View(ctx, func(tx kv.Tx) error {
		payload, code, msg = v11.ServeCommitQC(v11.TxCommitQCSource{Tx: tx, Head: head}, req)
		return nil
	}); err != nil {
		code, msg = syncwire.CodeServerError, "database"
	}
	if code != syncwire.CodeSuccess {
		writeV11(stream, syncwire.AppendError(nil, code, msg))
		return
	}
	writeV11(stream, syncwire.AppendChunk(nil, syncwire.CodeSuccess, nil, payload))
	log.Info("commit_qc: served", "peer", shortPeer(pid), "number", req.Number, "bytes", len(payload))
}

// RequestCommitQC asks pid for the commit QC anchoring (number, hash).
func RequestCommitQC(ctx context.Context, h host.Host, pid peer.ID, req syncwire.CommitQCRequest) (*v11.CommitQCReply, error) {
	stream, err := openV11(ctx, h, pid, syncwire.ProtocolCommitQC, req.Encode())
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = stream.Reset() })
	defer stop()
	return v11.ReadCommitQC(stream, req)
}

// VerifyCommitQCWith verifies a reply's QC strictly (commit domain, the set
// of its own epoch, no fallback) through the consensus-side header-QC
// verifier.
func VerifyCommitQCWith(v syncanchor.Verifier, qc *hotstuff.QuorumCertificate) syncanchor.Result {
	extra, err := hotstuff.BuildHeaderExtra(qc.View+1, qc)
	if err != nil {
		return syncanchor.Result{Verdict: syncanchor.BadExtra, Err: err}
	}
	return v.VerifyHeaderQC(extra)
}

// anchorTailViaCommitQC asks peers speaking commit_qc/1 for a QC anchoring
// the top of the held tail, and releases the tail it authenticates. It
// returns the number of blocks imported.
func (s *Service) anchorTailViaCommitQC(peers []peer.ID, authorized bool) int {
	ask := s.commitQCAnchorer()
	if ask == nil {
		return 0
	}
	s.anchors.mu.Lock()
	if len(s.anchors.tail) == 0 {
		s.anchors.mu.Unlock()
		return 0
	}
	top := s.anchors.tail[len(s.anchors.tail)-1]
	s.anchors.mu.Unlock()
	req := syncwire.CommitQCRequest{Number: top.Number64().Uint64(), Hash: top.Hash()}
	for _, pid := range peers {
		headers, anchor, ok := ask(pid, req)
		if !ok || len(headers) == 0 {
			continue
		}
		s.anchors.recordHeaderLinks(headers)
		s.anchors.noteAnchor(anchor)
		log.Info("commit_qc: anchored the held tail", "peer", shortPeer(pid), "tailTop", req.Number,
			"qcBlock", headers[0].Number.Uint64())
		return s.releaseAnchoredTail(authorized)
	}
	return 0
}

// commitQCAnchorFn asks one peer for the commit QC anchoring req. ok means
// the QC verified strictly; headers run from the QC's block down to req and
// anchor is the hash the QC names.
type commitQCAnchorFn func(pid peer.ID, req syncwire.CommitQCRequest) (headers []*block.Header, anchor types.Hash, ok bool)

// commitQCAnchorer returns the commit_qc/1 exchange, or nil when this node
// has no QC verifier or no libp2p host.
func (s *Service) commitQCAnchorer() commitQCAnchorFn { return s.commitQCAnchorerIn(s.ctx, new(int)) }

// commitQCAnchorerIn is commitQCAnchorer whose requests end with within. It counts
// in answers the peers that sent a certificate or said that they have none.
func (s *Service) commitQCAnchorerIn(within context.Context, answers *int) commitQCAnchorFn {
	if override := s.commitQCAnchorOverride; override != nil {
		return func(pid peer.ID, req syncwire.CommitQCRequest) ([]*block.Header, types.Hash, bool) {
			*answers++
			return override(pid, req)
		}
	}
	v := s.anchorVerifier()
	h := hostOf(s.cfg.p2p)
	if v == nil || h == nil {
		return nil
	}
	return func(pid peer.ID, req syncwire.CommitQCRequest) ([]*block.Header, types.Hash, bool) {
		if !peerSpeaks(h, pid, syncwire.ProtocolCommitQC) {
			return nil, types.Hash{}, false
		}
		ctx, cancel := context.WithTimeout(within, ttfbTimeout)
		rep, err := RequestCommitQC(ctx, h, pid, req)
		cancel()
		if err != nil {
			if errors.Is(err, v11.ErrCommitQCFault) {
				s.noteCatchUpInvalid(pid)
			}
			if ce := (*syncwire.CodeError)(nil); errors.As(err, &ce) && ce.Code == syncwire.CodeResourceUnavailable {
				*answers++
			}
			log.Debug("commit_qc: request failed", "peer", shortPeer(pid), "number", req.Number, "err", err)
			return nil, types.Hash{}, false
		}
		if len(rep.Headers) == 0 {
			*answers++
			return nil, types.Hash{}, false // the anchor is further than 256 headers away
		}
		switch VerifyCommitQCWith(v, rep.QC).Verdict {
		case syncanchor.Verified:
		case syncanchor.BadQC:
			s.noteCatchUpInvalid(pid)
			return nil, types.Hash{}, false
		default:
			return nil, types.Hash{}, false
		}
		*answers++
		log.Debug("commit_qc: verified", "peer", shortPeer(pid), "number", req.Number, "qcView", rep.QC.View)
		return rep.Headers, rep.QC.BlockHash, true
	}
}

// tipCommitQCMaxPeers bounds the peers one RequestTipCommitQCs call asks.
const tipCommitQCMaxPeers = 3

// RequestTipCommitQCs asks up to tipCommitQCMaxPeers connected peers that
// speak commit_qc/1 for their highest commit QC (Number 0, Hash 0) and
// returns the shape-checked replies that carry the QC's own header. The QC
// signatures are NOT verified here: the caller (the follower, or the consensus
// service of a member that waits for a commit) verifies each against its validator
// set before acting on it. A reply that contradicts itself backs its peer off.
func (s *Service) RequestTipCommitQCs(ctx context.Context) []hotstuff.TipCommitQC {
	ask := s.tipCommitQCOverride
	if ask == nil {
		h := hostOf(s.cfg.p2p)
		if h == nil {
			return nil
		}
		ask = func(ctx context.Context, pid peer.ID) (*v11.CommitQCReply, error) {
			if !peerSpeaks(h, pid, syncwire.ProtocolCommitQC) {
				return nil, errTipCommitQCUnsupported
			}
			ctx, cancel := context.WithTimeout(ctx, ttfbTimeout)
			defer cancel()
			return RequestCommitQC(ctx, h, pid, syncwire.CommitQCRequest{})
		}
	}
	now := time.Now()
	var out []hotstuff.TipCommitQC
	asked := 0
	for _, pid := range s.catchUpPeerSet() {
		if asked >= tipCommitQCMaxPeers || ctx.Err() != nil {
			break
		}
		if now.Before(s.catchUpBook.snapshot(pid).until) {
			continue // in catch-up back-off
		}
		rep, err := ask(ctx, pid)
		if errors.Is(err, errTipCommitQCUnsupported) {
			continue // not asked: does not count against the bound
		}
		asked++
		if err != nil {
			if errors.Is(err, v11.ErrCommitQCFault) {
				s.noteCatchUpInvalid(pid)
			}
			log.Debug("commit_qc: tip request failed", "peer", shortPeer(pid), "err", err)
			continue
		}
		if rep == nil || rep.QC == nil || len(rep.Headers) == 0 || rep.Headers[0].Number == nil ||
			rep.Headers[0].Hash() != rep.QC.BlockHash {
			continue // the number must come from the QC block's own header
		}
		out = append(out, hotstuff.TipCommitQC{QC: rep.QC, Number: rep.Headers[0].Number.Uint64(), Peer: shortPeer(pid)})
	}
	return out
}

// CertifiedByPeers asks up to tipCommitQCMaxPeers connected peers for a commit
// QC of the block or of a descendant and reports how many answered and whether one
// verified.
func (s *Service) CertifiedByPeers(ctx context.Context, number uint64, hash types.Hash) (answers int, certified bool) {
	ask := s.commitQCAnchorerIn(ctx, &answers)
	if ask == nil {
		return 0, false
	}
	h, asked := hostOf(s.cfg.p2p), 0
	for _, pid := range s.catchUpPeerSet() {
		if s.commitQCAnchorOverride == nil && !peerSpeaks(h, pid, syncwire.ProtocolCommitQC) {
			continue // does not count against the bound
		}
		if asked++; asked > tipCommitQCMaxPeers || ctx.Err() != nil {
			return answers, false
		}
		if _, _, ok := ask(pid, syncwire.CommitQCRequest{Number: number, Hash: hash}); ok {
			return answers, true
		}
	}
	return answers, false
}

var errTipCommitQCUnsupported = errors.New("commit_qc/1 not supported by peer")
