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
	"container/list"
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
	// StoredView returns the highest view of a header on this member's disk;
	// the floor covers it (rule 5e). nil: no disk to look at.
	StoredView func() (ViewNumber, error)
	// OnFloor is called once when a commit above the collected floor ended the
	// abstention and the vote journal holds that; the service
	// writes it to chaindata too when the vote store is a separate one.
	OnFloor func(ViewNumber)
	// Listed lists an answer as arrived until done is called; take does with it
	// what the round does (arrivals.addAnswer). nil: nobody asks for the list.
	Listed func(from peer.ID, take func()) (done func())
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
	if c.Listed == nil {
		c.Listed = func(peer.ID, func()) func() { return func() {} }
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
// only. done gets N0 (the highest enter(cert)) and the members counted as soon as
// 2f+1 distinct other members counted. The round goes on after that until every
// peer answered or its time is up: a certificate counts by itself, also in a round
// that never completes and after one that did.
// Every reply that passes checks 1-5 has its certificate adopted (AM38 item
// 1); a reply refused at check 1, 3 or 4 is penalised.
func runViewReportRound(ctx context.Context, e *ConsensusEngine, net ViewReportNetwork, nonce types.Hash, cfg ViewReportConfig, done func(viewReportRoundResult)) {
	id, vs, self, rule, err := e.ViewReportParams()
	if err != nil {
		return
	}
	round := NewViewReportRound(nonce, self, id, vs, rule)
	round.voids = e.voids.Load()
	defer func() { e.noteViewReporters(len(round.Senders())) }()
	adopt := func(rep *VerifiedViewReport) {
		if err := e.AdoptViewReport(rep); err != nil {
			log.Warn("hotstuff: adopting a view report certificate failed", "certView", rep.CertView, "err", err)
		}
	}
	complete := false
	// An answer is listed at once, not only when the ones before it are done.
	type listedReply struct {
		ViewReportReply
		taken func()
	}
	replies := make(chan listedReply, viewReportAnswers)
	go func() {
		defer close(replies)
		for reply := range net.RequestViewReports(ctx, nonce, cfg.ReplyTimeout) {
			replies <- listedReply{reply, cfg.Listed(reply.From, func() {
				if rep, err := VerifyViewReport(reply.Body, nonce, self, id, vs, rule); err == nil && round.voids.report(rep) == nil {
					adopt(rep)
				}
			})}
		}
	}()
	for reply := range replies {
		if ctx.Err() != nil {
			reply.taken()
			continue // the member stops, or does not abstain any more
		}
		rep, err := round.Add(reply.Body)
		if err == nil {
			adopt(rep)
		}
		reply.taken()
		if err != nil {
			if ViewReportPenalizes(err) {
				net.PenalizeViewReportPeer(reply.From, err)
			}
			log.Debug("hotstuff: view report refused", "peer", reply.From, "err", err)
			continue
		}
		if n0, ok := round.N0(); ok && !complete {
			complete = true
			done(viewReportRoundResult{n0: n0, senders: round.Senders()})
		}
	}
}

// viewReportAnswers is how many answers of a round are listed ahead.
const viewReportAnswers = 1024

// viewReportRoundResult is a completed round: N0 and the members counted.
type viewReportRoundResult struct {
	from    uint64 // beginReportRound
	n0      ViewNumber
	senders []uint32
}

// RunViewReportCollection runs V14-1 rounds for an abstaining engine until
// one completes and its floor is noted. It then starts no more rounds (each
// would give a higher floor, and no commit would ever be above it), unless a message
// is lost unchecked and the floor with it (dropFloor), and waits for
// the end of the abstention (abstain.go), or for ctx. Rounds overlap (a new one every RoundInterval,
// each waiting up to ReplyTimeout), but each counts only its own replies.
func RunViewReportCollection(ctx context.Context, e *ConsensusEngine, net ViewReportNetwork, cfg ViewReportConfig) {
	cfg.defaults()
	var wg sync.WaitGroup
	defer wg.Wait() // after cancel (defers run last-in first-out)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan viewReportRoundResult, 1)
	start := func() {
		from, needed := e.beginReportRound()
		if !needed {
			return
		}
		nonce, err := cfg.NonceSource()
		if err != nil {
			log.Error("hotstuff: view report nonce", "err", err)
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			runViewReportRound(ctx, e, net, nonce, cfg, func(res viewReportRoundResult) {
				res.from = from
				select {
				case results <- res:
				case <-ctx.Done():
				}
			})
		}()
	}
	ticker := time.NewTicker(cfg.RoundInterval)
	defer ticker.Stop()
	start()
	collected := false
	for {
		if floor, pending := e.VoteFloor(); !pending {
			if collected && cfg.OnFloor != nil {
				cfg.OnFloor(floor)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			start()
		case res := <-results:
			n0, minFloor := res.n0, cfg.MinFloor
			if cfg.StoredView != nil {
				stored, err := cfg.StoredView()
				if err != nil {
					log.Error("hotstuff: no view report floor, the stored headers are not readable, still abstaining; if this goes on, the member needs a new data directory", "n0", n0, "err", err)
					continue
				}
				minFloor = max(minFloor, stored)
			}
			_, set, err := e.setRoundFloor(res.from, n0, minFloor, res.senders)
			if err != nil {
				log.Error("hotstuff: view report floor not journalled, still abstaining", "n0", n0, "err", err)
				continue
			}
			collected = collected || set
		}
	}
}

// viewReportStrangerCap bounds the limiter entries of peers not known to be
// members (V14 spec, view-report serving: any peer is answered, the per-peer
// map is bounded).
const viewReportStrangerCap = 4096

// viewReportMemberPrune is the member-map size above which stale member
// entries are dropped. Members are few (one peer per validator), so this only
// matters if peer IDs churn behind the same validators for a long time.
const viewReportMemberPrune = 1024

// viewReportStranger is one stranger entry in the limiter's age list.
type viewReportStranger struct {
	pid  peer.ID
	last time.Time
}

// viewReportLimiter allows one reply per peer per interval (n42-90 ruling
// 2026-12-03). Any peer is answered and there is no global limit. Known
// members (isMember) are tracked in their own map outside the stranger cap, so
// a flood of fresh peer IDs can neither deny nor evict them. Strangers live in
// a map plus a list ordered by their last reply (oldest at the front): stale
// entries are pruned from the front, and when viewReportStrangerCap entries
// remain the oldest stranger is evicted to make room. An evicted stranger can
// get its next reply sooner than one interval later; the spec accepts that,
// since the cost is one report per evicted entry and members are unaffected.
type viewReportLimiter struct {
	mu           sync.Mutex
	interval     time.Duration
	isMember     func(peer.ID) bool // nil: every peer is a stranger
	members      map[peer.ID]time.Time
	strangers    map[peer.ID]*list.Element // value *viewReportStranger
	order        *list.List                // strangers, oldest last reply first
	maxStrangers int
	now          func() time.Time
}

func newViewReportLimiter(interval time.Duration, isMember func(peer.ID) bool) *viewReportLimiter {
	return &viewReportLimiter{
		interval:     interval,
		isMember:     isMember,
		members:      make(map[peer.ID]time.Time),
		strangers:    make(map[peer.ID]*list.Element),
		order:        list.New(),
		maxStrangers: viewReportStrangerCap,
		now:          time.Now,
	}
}

// allow reports whether pid may get a reply now, and records it.
func (l *viewReportLimiter) allow(pid peer.ID) bool {
	member := l.isMember != nil && l.isMember(pid)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if member {
		if t, ok := l.members[pid]; ok && now.Sub(t) < l.interval {
			return false
		}
		if el, ok := l.strangers[pid]; ok { // learned since its last reply
			l.order.Remove(el)
			delete(l.strangers, pid)
		}
		if len(l.members) >= viewReportMemberPrune {
			for p, t := range l.members {
				if now.Sub(t) >= l.interval {
					delete(l.members, p)
				}
			}
		}
		l.members[pid] = now
		return true
	}
	if el, ok := l.strangers[pid]; ok {
		e := el.Value.(*viewReportStranger)
		if now.Sub(e.last) < l.interval {
			return false
		}
		e.last = now
		l.order.MoveToBack(el)
		return true
	}
	// Prune stale strangers (the list is ordered by last reply).
	for el := l.order.Front(); el != nil; el = l.order.Front() {
		e := el.Value.(*viewReportStranger)
		if now.Sub(e.last) < l.interval {
			break
		}
		l.order.Remove(el)
		delete(l.strangers, e.pid)
	}
	// Still full: evict the oldest stranger, never refuse and never a member.
	for len(l.strangers) >= l.maxStrangers {
		el := l.order.Front()
		l.order.Remove(el)
		delete(l.strangers, el.Value.(*viewReportStranger).pid)
	}
	l.strangers[pid] = l.order.PushBack(&viewReportStranger{pid: pid, last: now})
	return true
}

// size returns the number of tracked strangers and members.
func (l *viewReportLimiter) size() (strangers, members int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.strangers), len(l.members)
}

// ViewReportServer answers view-report requests for an engine, rate-limited
// per peer (excess requests get no reply).
type ViewReportServer struct {
	engine  *ConsensusEngine
	limiter *viewReportLimiter
}

// NewViewReportServer serves e's reports, one per peer per interval
// (zero: ViewReportServeInterval). isMember names the peers known to be
// committee members; they are tracked outside the bounded stranger map and
// never evicted for strangers. nil treats every peer as a stranger.
func NewViewReportServer(e *ConsensusEngine, interval time.Duration, isMember func(peer.ID) bool) *ViewReportServer {
	if interval <= 0 {
		interval = ViewReportServeInterval
	}
	return &ViewReportServer{engine: e, limiter: newViewReportLimiter(interval, isMember)}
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
