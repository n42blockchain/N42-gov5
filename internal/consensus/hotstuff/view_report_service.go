// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-1 rounds and serving: a profile-1 validator that starts abstaining
// (AM43: no journal floor, no operator floor) asks every peer for a signed
// view report over a fresh nonce, one round every 2 s, until one round has
// 2f+1 valid replies from distinct other members. N0 is the highest
// enter(cert) of that round, and the floor VAT(N0) is journalled before the
// abstention ends. Every member serves reports, one per peer per second.

package hotstuff

import (
	"context"
	"crypto/rand"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// Timing defaults (spec round 3, item C; unmeasured).
const (
	ViewReportRoundInterval = 2 * time.Second
	ViewReportReplyTimeout  = 5 * time.Second
	ViewReportServeInterval = time.Second
)

// ViewReportReply is one response body as it came off the wire.
type ViewReportReply struct {
	From peer.ID
	Body []byte
}

// ViewReportNetwork is the p2p side of V14-1 (/rpc/view_report/1/ssz_snappy).
// A transport that does not implement it neither serves nor requests reports
// (the node keeps the v1.3 behaviour).
type ViewReportNetwork interface {
	// ServeViewReports installs the responder. handler returns the body to
	// send, or false for no reply (rate limit, not a member).
	ServeViewReports(handler func(nonce types.Hash, from peer.ID) ([]byte, bool))
	// RequestViewReports sends nonce to every connected peer and delivers
	// each response body; the channel closes once every peer answered or
	// timeout passed. A no-reply delivers nothing.
	RequestViewReports(ctx context.Context, nonce types.Hash, timeout time.Duration) <-chan ViewReportReply
	// PenalizeViewReportPeer counts a provably bad reply (checks 1, 3, 4)
	// against the peer with the weight of one gossip Reject.
	PenalizeViewReportPeer(pid peer.ID, err error)
}

// ViewReportConfig tunes the requester.
type ViewReportConfig struct {
	RoundInterval time.Duration // a new round while none completed (default 2 s)
	ReplyTimeout  time.Duration // how long a round waits for replies (default 5 s)
	MinFloor      ViewNumber    // CP1: VAT(q + 1) (CP1MinFloor) when the node started from a bundle
	// NonceSource draws a round's nonce; nil = crypto/rand.
	NonceSource func() (types.Hash, error)
}

func (c *ViewReportConfig) defaults() {
	if c.RoundInterval <= 0 {
		c.RoundInterval = ViewReportRoundInterval
	}
	if c.ReplyTimeout <= 0 {
		c.ReplyTimeout = ViewReportReplyTimeout
	}
	if c.NonceSource == nil {
		c.NonceSource = func() (types.Hash, error) {
			var n types.Hash
			_, err := rand.Read(n[:])
			return n, err
		}
	}
}

// runViewReportRound sends one nonce and counts the replies of this round
// only. It returns N0 (the highest enter(cert)) and true when 2f+1
// distinct other members counted.
// Every reply that passes checks 1-5 has its certificate adopted (AM38 item
// 1); a reply refused at check 1, 3 or 4 is penalised.
func runViewReportRound(ctx context.Context, e *ConsensusEngine, net ViewReportNetwork, nonce types.Hash, timeout time.Duration) (viewReportRoundResult, bool) {
	id, vs, self, rule, err := e.ViewReportParams()
	if err != nil {
		return viewReportRoundResult{}, false
	}
	round := NewViewReportRound(nonce, self, id, vs, rule)
	replies := net.RequestViewReports(ctx, nonce, timeout)
	for reply := range replies {
		rep, err := round.Add(reply.Body)
		if err != nil {
			if ViewReportPenalizes(err) {
				net.PenalizeViewReportPeer(reply.From, err)
			}
			log.Debug("hotstuff: view report refused", "peer", reply.From, "err", err)
			continue
		}
		if err := e.AdoptViewReport(rep); err != nil {
			log.Warn("hotstuff: adopting a view report certificate failed", "certView", rep.CertView, "err", err)
		}
		if n0, done := round.N0(); done {
			// Drain the rest in the background so the transport never blocks.
			go func() {
				for range replies {
				}
			}()
			return viewReportRoundResult{n0: n0, senders: round.Senders()}, true
		}
	}
	return viewReportRoundResult{}, false
}

// viewReportRoundResult is a completed round: N0 and the members counted.
type viewReportRoundResult struct {
	n0      ViewNumber
	senders []uint32
}

// RunViewReportCollection runs V14-1 rounds for an abstaining engine until
// one completes and its floor is journalled, the engine stops abstaining by
// another path, or ctx ends. Rounds overlap (a new one every RoundInterval,
// each waiting up to ReplyTimeout), but each counts only its own replies.
func RunViewReportCollection(ctx context.Context, e *ConsensusEngine, net ViewReportNetwork, cfg ViewReportConfig) {
	cfg.defaults()
	var wg sync.WaitGroup
	defer wg.Wait() // after cancel (defers run last-in first-out)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan viewReportRoundResult, 1)
	start := func() {
		nonce, err := cfg.NonceSource()
		if err != nil {
			log.Error("hotstuff: view report nonce", "err", err)
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res, ok := runViewReportRound(ctx, e, net, nonce, cfg.ReplyTimeout); ok {
				select {
				case results <- res:
				case <-ctx.Done():
				}
			}
		}()
	}
	ticker := time.NewTicker(cfg.RoundInterval)
	defer ticker.Stop()
	start()
	for {
		if _, pending := e.VoteFloor(); !pending {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			start()
		case res := <-results:
			n0 := res.n0
			floor, set, err := e.SetViewReportFloorFrom(n0, cfg.MinFloor, res.senders)
			if err != nil {
				log.Error("hotstuff: view report floor not journalled, still abstaining", "n0", n0, "err", err)
				continue
			}
			if set {
				log.Warn("hotstuff: AM43 abstention ended by signed view reports (V14-1)",
					"floor", floor, "n0", n0, "minFloor", cfg.MinFloor)
			}
			return
		}
	}
}

// viewReportLimiter allows one reply per peer per interval.
type viewReportLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	last     map[peer.ID]time.Time
	now      func() time.Time
}

func newViewReportLimiter(interval time.Duration) *viewReportLimiter {
	return &viewReportLimiter{interval: interval, last: make(map[peer.ID]time.Time), now: time.Now}
}

// allow reports whether pid may get a reply now, and records it.
func (l *viewReportLimiter) allow(pid peer.ID) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if t, ok := l.last[pid]; ok && now.Sub(t) < l.interval {
		return false
	}
	if len(l.last) >= 4096 {
		for p, t := range l.last {
			if now.Sub(t) >= l.interval {
				delete(l.last, p)
			}
		}
	}
	l.last[pid] = now
	return true
}

// ViewReportServer answers view-report requests for an engine, rate-limited
// per peer (excess requests get no reply).
type ViewReportServer struct {
	engine  *ConsensusEngine
	limiter *viewReportLimiter
}

// NewViewReportServer serves e's reports, one per peer per interval
// (zero: ViewReportServeInterval).
func NewViewReportServer(e *ConsensusEngine, interval time.Duration) *ViewReportServer {
	if interval <= 0 {
		interval = ViewReportServeInterval
	}
	return &ViewReportServer{engine: e, limiter: newViewReportLimiter(interval)}
}

// Serve is the handler for ViewReportNetwork.ServeViewReports.
func (s *ViewReportServer) Serve(nonce types.Hash, from peer.ID) ([]byte, bool) {
	if !s.limiter.allow(from) {
		return nil, false
	}
	body, err := s.engine.BuildViewReport(nonce)
	if err != nil {
		return nil, false
	}
	return body, true
}
