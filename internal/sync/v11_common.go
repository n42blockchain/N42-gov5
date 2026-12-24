// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Shared plumbing of the v1.1 sync protocols (N42 sync standard §5):
// stream registration, request reading, per-peer/global stream quotas
// (§6.3) and capability discovery through the identify protocol list (§5.0).

package sync

import (
	"context"
	"runtime/debug"
	"strings"
	gosync "sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/sync/syncwire"
	"github.com/n42blockchain/N42/internal/testhooks"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/params"
)

// v11StreamQuota bounds concurrent serving streams of one class, per peer
// and in total (§6.3: ranges 2/8, state 2/16). The listed consensus members are
// bounded per peer only, so that the streams of others can't take their places.
type v11StreamQuota struct {
	mu      gosync.Mutex
	perPeer int
	global  int
	total   int
	byPeer  map[peer.ID]int
}

func newV11StreamQuota(perPeer, global int) *v11StreamQuota {
	return &v11StreamQuota{perPeer: perPeer, global: global, byPeer: make(map[peer.ID]int)}
}

// acquire takes a slot for pid; ok false means over quota.
func (q *v11StreamQuota) acquire(pid peer.ID, member bool) (release func(), ok bool) {
	counts := 1
	if member {
		counts = 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if !member && q.total >= q.global || q.byPeer[pid] >= q.perPeer {
		return nil, false
	}
	q.total += counts
	q.byPeer[pid]++
	return func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		q.total -= counts
		if q.byPeer[pid]--; q.byPeer[pid] <= 0 {
			delete(q.byPeer, pid)
		}
	}, true
}

var (
	v11RangeQuota = newV11StreamQuota(2, 8)
	v11StateQuota = newV11StreamQuota(2, 16)
	v11SmallQuota = newV11StreamQuota(4, 64) // commit_qc, qmdb_status
)

// v11RetryAfterMs is the RATE_LIMITED retry hint (decimal milliseconds).
const v11RetryAfterMs = "1000"

// v11ChunkTimeout is the per-chunk write deadline of §6.2:
// 10 s + len / (1 MiB/s).
func v11ChunkTimeout(n int) time.Duration {
	return 10*time.Second + time.Duration(n)*time.Second/(1<<20)
}

// v11Handler serves one request: req is the decoded request payload.
type v11Handler func(ctx context.Context, pid peer.ID, req []byte, stream network.Stream)

// registerV11 registers a raw stream handler for a v1.1 protocol. maxReq
// bounds the request payload (refused before allocation).
func (s *Service) registerV11(proto string, maxReq uint64, quota *v11StreamQuota, h v11Handler) {
	s.cfg.p2p.SetStreamHandler(proto, func(stream network.Stream) {
		defer func() {
			if r := recover(); r != nil {
				log.Error("v1.1 sync handler panic", "protocol", proto, "err", r, "stack", string(debug.Stack()))
			}
			_ = stream.Reset() // no-op after a clean Close
		}()
		pid := stream.Conn().RemotePeer()
		if s.cfg.p2p.Peers().IsBad(pid) {
			return
		}
		_ = stream.SetReadDeadline(time.Now().Add(ttfbTimeout))
		req, err := syncwire.ReadFramed(stream, maxReq)
		if err != nil {
			writeV11(stream, syncwire.AppendError(nil, syncwire.CodeInvalidRequest, err.Error()))
			return
		}
		release, ok := quota.acquire(pid, s.ListedMember(pid))
		if !ok {
			writeV11(stream, syncwire.AppendError(nil, syncwire.CodeRateLimited, v11RetryAfterMs))
			_ = stream.Close()
			return
		}
		defer release()
		ctx, cancel := context.WithTimeout(s.ctx, 60*time.Second)
		defer cancel()
		h(ctx, pid, req, stream)
		_ = stream.Close()
	})
}

// writeV11 writes bytes under the per-chunk deadline.
func writeV11(stream network.Stream, b []byte) bool {
	_ = stream.SetWriteDeadline(time.Now().Add(v11ChunkTimeout(len(b))))
	_, err := stream.Write(b)
	return err == nil
}

// writeV11Until is writeV11 that ends with ctx, for answers of many chunks: the
// deadline of a chunk alone would let a slow reader hold what it is answered from.
func writeV11Until(ctx context.Context, stream network.Stream, b []byte) bool {
	if ctx.Err() != nil {
		return false
	}
	deadline := time.Now().Add(v11ChunkTimeout(len(b)))
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = stream.SetWriteDeadline(deadline)
	_, err := stream.Write(b)
	return err == nil
}

// v11Unsupported remembers peers whose multistream refused a v1.1 protocol
// (marked v1-only for an hour, §5.0).
var v11Unsupported struct {
	mu    gosync.Mutex
	until map[string]time.Time // pid + protocol
}

func v11MarkUnsupported(pid peer.ID, proto string) {
	v11Unsupported.mu.Lock()
	defer v11Unsupported.mu.Unlock()
	if v11Unsupported.until == nil {
		v11Unsupported.until = make(map[string]time.Time)
	}
	if len(v11Unsupported.until) > 4096 {
		v11Unsupported.until = make(map[string]time.Time)
	}
	v11Unsupported.until[string(pid)+proto] = time.Now().Add(time.Hour)
}

// v11Refused reports whether pid's multistream refused proto in the last hour.
func v11Refused(pid peer.ID, proto string) bool {
	v11Unsupported.mu.Lock()
	until, marked := v11Unsupported.until[string(pid)+proto]
	v11Unsupported.mu.Unlock()
	return marked && time.Now().Before(until)
}

// peerSpeaks reports whether pid listed proto in identify and has not
// refused it in the last hour.
func peerSpeaks(h host.Host, pid peer.ID, proto string) bool {
	if h == nil || v11Refused(pid, proto) {
		return false
	}
	got, err := h.Peerstore().SupportsProtocols(pid, protocol.ID(proto))
	return err == nil && len(got) > 0
}

// rangeV1Protocol is the full bodies_by_range/1 protocol id on p's encoding.
func rangeV1Protocol(p p2p.EncodingProvider) string {
	return p2p.RPCBodiesDataTopicV1 + p.Encoding().ProtocolSuffix()
}

// peerRefusesRange reports whether pid cannot serve range requests at all:
// its multistream refused bodies_by_range/1 in the last hour and it does not
// speak /2. Not a fault (§3.5): catch-up only skips it while the mark lasts.
func peerRefusesRange(h host.Host, p p2p.EncodingProvider, pid peer.ID) bool {
	return v11Refused(pid, rangeV1Protocol(p)) && !peerSpeaks(h, pid, syncwire.ProtocolBodiesByRangeV2)
}

// peerListsRange reports whether pid lists bodies_by_range/2 or /1 in
// identify (§5.0 capability discovery); peer selection prefers such peers.
func peerListsRange(h host.Host, p p2p.EncodingProvider, pid peer.ID) bool {
	return peerSpeaks(h, pid, syncwire.ProtocolBodiesByRangeV2) || peerSpeaks(h, pid, rangeV1Protocol(p))
}

// openV11 opens a stream for proto, writes the framed request and closes
// the write side. A multistream refusal marks the peer.
func openV11(ctx context.Context, h host.Host, pid peer.ID, proto string, req []byte) (network.Stream, error) {
	stream, err := h.NewStream(ctx, pid, protocol.ID(proto))
	if err != nil {
		if isProtocolNotSupported(err) {
			v11MarkUnsupported(pid, proto)
		}
		return nil, err
	}
	_ = stream.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := syncwire.WriteFramed(stream, req); err != nil {
		_ = stream.Reset()
		return nil, err
	}
	if err := stream.CloseWrite(); err != nil {
		_ = stream.Reset()
		return nil, err
	}
	_ = stream.SetReadDeadline(time.Now().Add(ttfbTimeout))
	return stream, nil
}

func isProtocolNotSupported(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "protocols not supported") || strings.Contains(msg, "protocol not supported")
}

// hostOf returns the libp2p host of a p2p provider, if it exposes one. A
// provider whose Host panics (a test double embedding a nil interface) has
// none.
func hostOf(p interface{}) (h host.Host) {
	hp, ok := p.(interface{ Host() host.Host })
	if !ok {
		return nil
	}
	defer func() {
		if recover() != nil {
			h = nil
		}
	}()
	return hp.Host()
}

func v11CodeErr(c syncwire.Chunk) error {
	return &syncwire.CodeError{Code: c.Code, Msg: string(c.Payload)}
}

// v11Entry is one v1.1 protocol this node serves.
type v11Entry struct {
	proto  string
	maxReq uint64
	quota  *v11StreamQuota
	h      v11Handler
}

// v11Handlers lists the v1.1 servers (registered next to the v1 ones). Those of
// the state are among them only where the node serves it (WithStateServing).
func (s *Service) v11Handlers() []v11Entry {
	entries := []v11Entry{
		{syncwire.ProtocolBodiesByRangeV2, syncwire.RangeRequestLen, v11RangeQuota, s.bodiesByRangeV2Handler},
		{syncwire.ProtocolCommitQC, syncwire.CommitQCRequestLen, v11SmallQuota, s.commitQCHandler},
	}
	if s.stateSyncServer() == nil {
		return entries
	}
	return append(entries, []v11Entry{
		{syncwire.ProtocolQMDBStatus, 0, v11SmallQuota, s.qmdbStatusHandler},
		{syncwire.ProtocolQMDBManifest, syncwire.ManifestRequestLen, v11StateQuota, s.qmdbManifestHandler},
		{syncwire.ProtocolQMDBTwigs, syncwire.TwigsRequestLen, v11StateQuota, s.qmdbTwigsHandler},
		{syncwire.ProtocolCodeByHash, syncwire.MaxCodeRequest, v11StateQuota, s.codeByHashHandler},
	}...)
}

// rangeServingEnabled reports whether this node serves range sync
// (/rpc/bodies_by_range/1 and /2) and commit_qc/1. N42_SYNC_RANGE_SERVE=off
// leaves those protocols unregistered, so peers must sync from another
// client; it is a fault-injection hook for mixed-client server tests,
// compiled in only with -tags testhooks and never admitted on chain 1144
// (AM41). Serving is on by default.
func (s *Service) rangeServingEnabled() bool {
	return !testhooks.SyncRangeServeOff(s.chainID())
}

// chainID returns the chain id of the configured chain, or 0 when the chain
// or its config cannot be read (a partial stand-in).
func (s *Service) chainID() (id uint64) {
	c, ok := s.cfg.chain.(interface{ Config() *params.ChainConfig })
	if !ok {
		return 0
	}
	defer func() {
		if recover() != nil {
			id = 0
		}
	}()
	if cfg := c.Config(); cfg != nil && cfg.ChainID != nil && cfg.ChainID.IsUint64() {
		return cfg.ChainID.Uint64()
	}
	return 0
}

// rangeServingProtocol reports whether proto is switched off by
// N42_SYNC_RANGE_SERVE.
func rangeServingProtocol(proto string) bool {
	return proto == syncwire.ProtocolBodiesByRangeV2 || proto == syncwire.ProtocolCommitQC
}

func (s *Service) registerV11Handlers() {
	serving := s.rangeServingEnabled()
	if !serving {
		log.Warn("sync: range serving disabled (N42_SYNC_RANGE_SERVE=off): bodies_by_range/1, /2 and commit_qc/1 are not served")
	}
	for _, e := range s.v11Handlers() {
		if !serving && rangeServingProtocol(e.proto) {
			continue
		}
		s.registerV11(e.proto, e.maxReq, e.quota, e.h)
	}
}
