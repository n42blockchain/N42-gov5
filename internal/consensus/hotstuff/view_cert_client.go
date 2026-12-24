// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// View certificate by direct request: the asker (TC gap rule R3). A
// profile-1 member in view v asks its peers for a certificate entering a
// view above v:
//
//   - (a) at start: while still in its start view, once AM42 announced its
//     Timeout for that view, it asks each peer as soon as that peer's
//     connection is up, once per peer;
//   - (b) after each own Timeout(v) (local timer, AM33(b) f+1 join, AM42),
//     while still in v, it asks every connected peer 1 s, 3 s and 7 s after
//     that Timeout, then every 8 s, never at or past the armed timeout of v.
//     A later own Timeout(v) (a re-broadcast) restarts the schedule from
//     that Timeout and its newly armed timeout.
//
// One request per peer per scheduled ask. Entering any later view, by any
// path, cancels every pending ask, every scheduled retry and every request
// in flight. Replies go through ConsensusEngine.AcceptViewCert.

package hotstuff

import (
	"context"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/log"
)

// Client timing (R3).
const (
	// ViewCertRetryInterval is the ask period after the 1 s, 3 s, 7 s asks.
	ViewCertRetryInterval = 8 * time.Second
	// ViewCertReplyTimeout bounds one request; it is below the 2 s gap
	// between scheduled asks, so a peer has at most one (b) request in flight.
	ViewCertReplyTimeout = time.Second
	// ViewCertConnectPoll is how often (a) looks for newly connected peers.
	ViewCertConnectPoll = 250 * time.Millisecond
	// ViewCertPeerSpacing is the least time between two asks to one peer:
	// the server answers a member at most once per second (R2), so an (a)
	// ask and a (b) ask closer than that would see the second one dropped.
	// A too-early ask is delayed to this spacing, never skipped.
	ViewCertPeerSpacing = 1050 * time.Millisecond
)

// viewCertFirstAsks are the first ask offsets after an own Timeout(v).
var viewCertFirstAsks = [...]time.Duration{time.Second, 3 * time.Second, 7 * time.Second}

// viewCertAskOffset is the offset of the i-th ask (from 0) after an own
// Timeout: 1 s, 3 s, 7 s, 15 s, 23 s, ...
func viewCertAskOffset(i int) time.Duration {
	if i < len(viewCertFirstAsks) {
		return viewCertFirstAsks[i]
	}
	last := viewCertFirstAsks[len(viewCertFirstAsks)-1]
	return last + time.Duration(i-len(viewCertFirstAsks)+1)*ViewCertRetryInterval
}

// ViewCertNetwork is the p2p side of /rpc/view_cert/1/ssz_snappy. A
// transport that does not implement it neither serves nor asks (the v1.3
// behaviour).
type ViewCertNetwork interface {
	// ServeViewCerts installs the server. handler returns the body to send
	// (nil: RESOURCE_UNAVAILABLE), or false for no reply.
	ServeViewCerts(handler func(view uint64, from peer.ID) ([]byte, bool))
	// ViewCertPeers lists the connected peers to ask.
	ViewCertPeers() []peer.ID
	// RequestViewCert asks one peer for view and returns the response body
	// (nil for RESOURCE_UNAVAILABLE), or an error for no reply (a peer
	// without the protocol, a timeout).
	RequestViewCert(ctx context.Context, pid peer.ID, view uint64, timeout time.Duration) ([]byte, error)
	// PenalizeViewCertPeer counts a reply that failed decoding or
	// verification against the peer, as one gossip Reject.
	PenalizeViewCertPeer(pid peer.ID, err error)
}

// viewCertClock schedules the asks; tests replace it.
type viewCertClock interface {
	AfterFunc(d time.Duration, f func()) (stop func() bool)
	Now() time.Duration // monotonic, for the per-peer spacing
}

type realViewCertClock struct{}

var viewCertClockBase = time.Now()

func (realViewCertClock) AfterFunc(d time.Duration, f func()) func() bool {
	return time.AfterFunc(d, f).Stop
}

func (realViewCertClock) Now() time.Duration { return time.Since(viewCertClockBase) }

// ViewCertClient is the R3 asker of one engine.
type ViewCertClient struct {
	engine *ConsensusEngine
	net    ViewCertNetwork
	clock  viewCertClock
	spawn  func(func())                                  // runs one request; tests run it inline
	listed func(from peer.ID, take func()) (done func()) // arrivals.addAnswer
	reply  time.Duration
	poll   time.Duration

	mu         sync.Mutex
	stopped    bool
	startView  ViewNumber
	view       ViewNumber // the view the pending asks are for
	gen        uint64     // bumped on every reset; stale timers check it
	ctx        context.Context
	cancel     context.CancelFunc     // cancels the requests in flight for view
	timers     map[uint64]func() bool // pending timers by id; a timer removes itself when it fires
	timerSeq   uint64
	startAsk   bool                      // (a) active for startView
	startAsked map[peer.ID]bool          // (a): peers asked once
	lastAsk    map[peer.ID]time.Duration // per peer: the time of the last (or reserved) ask
	isMember   func(peer.ID) bool        // peer mapped to a member (nil: none mapped)
	rot        int                       // rotation offset over unmapped peers (R3)
	wg         sync.WaitGroup
}

// NewViewCertClient builds the asker of e. It asks nothing until Start.
func NewViewCertClient(e *ConsensusEngine, net ViewCertNetwork) *ViewCertClient {
	c := &ViewCertClient{
		engine: e, net: net, clock: realViewCertClock{},
		reply: ViewCertReplyTimeout, poll: ViewCertConnectPoll,
		startAsked: make(map[peer.ID]bool),
		lastAsk:    make(map[peer.ID]time.Duration),
		timers:     make(map[uint64]func() bool),
	}
	c.spawn = func(f func()) { go f() }
	c.listed = func(peer.ID, func()) func() { return func() {} }
	return c
}

// SetMemberMap names the peers this node can map to a member. Every ask
// goes to all mapped members and to at most n unmapped connected peers,
// rotating across ask steps (R3, draft 5). Call before Start.
func (c *ViewCertClient) SetMemberMap(isMember func(peer.ID) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.isMember = isMember
}

// committeeSize is n for selectLocked, read from the engine (1 if unknown).
//
// Lock order: e.mu before c.mu. The engine calls viewEntered and ownTimeout
// under e.mu, and those take c.mu, so nothing may take e.mu (any engine
// method that locks) while holding c.mu. Call this without c.mu.
func (c *ViewCertClient) committeeSize() int {
	if vs := c.engine.CurrentValidatorSet(); vs != nil {
		return int(vs.Len())
	}
	return 1
}

// selectLocked picks the peers of one ask step among candidates: every
// mapped member and at most n unmapped peers, starting at the rotation
// offset, which then advances. Caller must hold c.mu; n comes from
// committeeSize, read before c.mu was taken.
func (c *ViewCertClient) selectLocked(candidates []peer.ID, n int) []peer.ID {
	if n < 1 {
		n = 1
	}
	var out, unmapped []peer.ID
	for _, pid := range candidates {
		if c.isMember != nil && c.isMember(pid) {
			out = append(out, pid)
		} else {
			unmapped = append(unmapped, pid)
		}
	}
	if len(unmapped) <= n {
		return append(out, unmapped...)
	}
	start := c.rot % len(unmapped)
	for i := 0; i < n; i++ {
		out = append(out, unmapped[(start+i)%len(unmapped)])
	}
	c.rot = start + n
	return out
}

// viewCertAskerReady: the asker runs on a profile-1 member with an H2-v4
// identity.
func (e *ConsensusEngine) viewCertAskerReady() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.viewCertReadyLocked() && e.isMember()
}

// Start records the start view and hooks the client into the engine. It
// returns false (and does nothing) on an engine that does not ask.
func (c *ViewCertClient) Start() bool {
	if !c.engine.viewCertAskerReady() {
		return false
	}
	start := c.engine.CurrentView() // e.mu, so before c.mu (lock order)
	c.mu.Lock()
	c.startView = start
	c.view = c.startView
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.mu.Unlock()
	c.engine.setViewCertObserver(c)
	return true
}

// Stop cancels every pending ask and request and waits for the requests.
func (c *ViewCertClient) Stop() {
	c.engine.setViewCertObserver(nil)
	c.mu.Lock()
	c.stopped = true
	c.resetLocked()
	c.mu.Unlock()
	c.wg.Wait()
}

// resetLocked cancels the pending asks, the retries and the requests in
// flight, and starts a new generation. Caller must hold c.mu.
func (c *ViewCertClient) resetLocked() {
	c.gen++
	c.stopTimersLocked()
	if c.cancel != nil {
		c.cancel()
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
}

// stopTimersLocked stops every pending timer. Caller must hold c.mu.
func (c *ViewCertClient) stopTimersLocked() {
	for _, stop := range c.timers {
		stop()
	}
	clear(c.timers)
}

// afterLocked schedules f for this generation. The timer drops out of
// c.timers when it fires, so the (a) poll in a long start view does not
// grow the set. Caller must hold c.mu.
func (c *ViewCertClient) afterLocked(d time.Duration, f func()) {
	c.timerSeq++
	id := c.timerSeq
	c.timers[id] = c.clock.AfterFunc(d, func() {
		c.mu.Lock()
		delete(c.timers, id)
		c.mu.Unlock()
		f()
	})
}

// ArmStart arms R3(a) at the start view on a start that sends no AM42
// announce (draft 7: journal-less or CP1): it asks each connected peer once,
// and each peer that connects later, while the start view holds. A view
// advance cancels it like any other ask.
func (c *ViewCertClient) ArmStart() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped || c.ctx == nil || c.view != c.startView || c.startAsk {
		return
	}
	c.startAsk = true
	gen, view := c.gen, c.startView
	c.afterLocked(0, func() { c.startScan(gen, view) })
}

// viewEntered (engine observer, under e.mu): any later view cancels all.
func (c *ViewCertClient) viewEntered(view ViewNumber) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if view <= c.view {
		return
	}
	c.view = view
	c.startAsk = false
	c.resetLocked()
}

// ownTimeout (engine observer, under e.mu): (b), and (a) on an AM42
// Timeout in the start view. It only schedules; nothing is sent under e.mu.
func (c *ViewCertClient) ownTimeout(view ViewNumber, cause string, armed time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped || view < c.view {
		return
	}
	if view > c.view { // not seen entering it; never expected
		c.view = view
		c.startAsk = false
	}
	// (b): restart the schedule from this Timeout. In-flight requests for
	// this view are kept.
	c.gen++
	c.stopTimersLocked()
	gen := c.gen
	if first := viewCertAskOffset(0); first < armed {
		c.afterLocked(first, func() { c.scheduledAsk(gen, view, 0, armed) })
	}
	// (a): AM42 announced its Timeout for the start view.
	if (cause == timeoutCauseCatchup || cause == timeoutCauseAnnounce || cause == timeoutCauseRestart) && view == c.startView {
		c.startAsk = true
	}
	if c.startAsk && view == c.startView {
		c.afterLocked(0, func() { c.startScan(gen, view) })
	}
}

// currentLocked reports whether gen and view still hold (no reset, no
// advance, not stopped). Caller must hold c.mu.
func (c *ViewCertClient) currentLocked(gen uint64, view ViewNumber) bool {
	return !c.stopped && c.gen == gen && c.view == view && ViewNumber(c.engine.viewHint.Load()) == view
}

// scheduledAsk is the i-th (b) ask: every mapped member and at most n
// unmapped connected peers once (selectLocked), then the
// next ask if it falls before the armed timeout.
func (c *ViewCertClient) scheduledAsk(gen uint64, view ViewNumber, i int, armed time.Duration) {
	c.mu.Lock()
	if !c.currentLocked(gen, view) {
		c.mu.Unlock()
		return
	}
	ctx := c.ctx
	if next := viewCertAskOffset(i + 1); next < armed {
		c.afterLocked(next-viewCertAskOffset(i), func() { c.scheduledAsk(gen, view, i+1, armed) })
	}
	c.mu.Unlock()
	peers := c.net.ViewCertPeers()
	n := c.committeeSize()
	c.mu.Lock()
	ask := c.selectLocked(peers, n)
	c.mu.Unlock()
	for _, pid := range ask {
		c.request(ctx, pid, view)
	}
}

// startScan is (a): ask each connected peer not yet asked in the start
// view, then look again after the poll interval while still there.
func (c *ViewCertClient) startScan(gen uint64, view ViewNumber) {
	c.mu.Lock()
	if !c.currentLocked(gen, view) || !c.startAsk {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	peers := c.net.ViewCertPeers()
	n := c.committeeSize()
	c.mu.Lock()
	if !c.currentLocked(gen, view) || !c.startAsk {
		c.mu.Unlock()
		return
	}
	ctx := c.ctx
	var fresh []peer.ID
	for _, pid := range peers {
		if !c.startAsked[pid] {
			fresh = append(fresh, pid)
		}
	}
	ask := c.selectLocked(fresh, n)
	for _, pid := range ask {
		c.startAsked[pid] = true
	}
	c.afterLocked(c.poll, func() { c.startScan(gen, view) })
	c.mu.Unlock()
	for _, pid := range ask {
		c.request(ctx, pid, view)
	}
}

// request sends one request and takes its reply.
func (c *ViewCertClient) request(ctx context.Context, pid peer.ID, view ViewNumber) {
	c.send(ctx, pid, view, false)
}

// send asks pid, at least ViewCertPeerSpacing after the previous ask to it;
// an earlier ask is reserved and sent by a timer (reserved = true then). The
// timer is stopped, and the ask dropped, on any view advance.
func (c *ViewCertClient) send(ctx context.Context, pid peer.ID, view ViewNumber, reserved bool) {
	// wg.Add happens under c.mu with the stopped check, so Stop (which sets
	// stopped under c.mu before wg.Wait) never races a late Add.
	c.mu.Lock()
	if c.stopped || ctx.Err() != nil { // stopped, or the view advanced during this ask
		c.mu.Unlock()
		return
	}
	if !reserved {
		now := c.clock.Now()
		if last, ok := c.lastAsk[pid]; ok && now < last+ViewCertPeerSpacing {
			wait := last + ViewCertPeerSpacing - now
			c.lastAsk[pid] = now + wait
			c.afterLocked(wait, func() { c.send(ctx, pid, view, true) })
			c.mu.Unlock()
			return
		}
		c.lastAsk[pid] = now
	}
	c.wg.Add(1)
	c.mu.Unlock()
	c.spawn(func() {
		defer c.wg.Done()
		body, err := c.net.RequestViewCert(ctx, pid, uint64(view), c.reply)
		if err != nil {
			log.Debug("hotstuff: view_cert no reply", "peer", pid, "view", view, "err", err)
			return
		}
		if body == nil {
			log.Debug("hotstuff: view_cert unavailable", "peer", pid, "view", view)
			return
		}
		done := c.listed(pid, func() { _, _ = c.engine.AcceptViewCert(body, view) })
		r, err := c.engine.AcceptViewCert(body, view)
		done()
		if err != nil {
			if ViewCertPenalizes(err) {
				c.net.PenalizeViewCertPeer(pid, err)
			}
			log.Debug("hotstuff: view_cert reply ignored", "peer", pid, "view", view, "err", err)
			return
		}
		if r.To <= r.From {
			log.Debug("hotstuff: view_cert reply moved no view", "view", r.From, "peer", pid, "kind", r.Kind, "certView", r.CertView)
			return
		}
		log.Info("hotstuff: view advanced by a view_cert reply", "from", r.From, "to", r.To,
			"peer", pid, "kind", r.Kind, "certView", r.CertView)
	})
}
