// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// View certificate by direct request on the engine: the server's choice
// (TC gap rule R2) and, in view_cert_receipt.go, the asker's receipt (R4).

package hotstuff

import (
	"errors"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// ViewCertServeInterval is the per-member reply interval (R2: the same
// limit as view_report).
const ViewCertServeInterval = time.Second

// ErrViewCertUnavailable: this engine neither serves nor requests view
// certificates (not profile 1, or no H2-v4 identity).
var ErrViewCertUnavailable = errors.New("view cert: not a profile-1 engine with an H2-v4 identity")

// viewCertReadyLocked reports whether the TC gap rule applies to this
// engine. The server signs nothing, so no key is needed. Caller must hold
// e.mu.
func (e *ConsensusEngine) viewCertReadyLocked() bool {
	return e.profile1() && e.h2V4Identity != nil
}

// BuildViewCert is the server (R2) for a request for view: among the
// certificates this node holds and verified (the view_report candidates
// without the JC), the one with the highest enter(); on a tie in enter()
// the QC (betterViewReportCert: the higher view, then QC before TC). It
// returns the response body when enter(cert) > view, and a nil body
// (RESOURCE_UNAVAILABLE) otherwise. A Commit QC carries the changes_hash
// this node holds for it (zero on profile 1). It answers whether or not view
// reports are withheld (E < S): the reply carries no new signature.
func (e *ConsensusEngine) BuildViewCert(view ViewNumber) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.viewCertReadyLocked() {
		return nil, ErrViewCertUnavailable
	}
	best, ok := pickViewCert(e.enterRuleLocked(), e.heldViewReportCertsLocked(false), view)
	if !ok {
		return nil, nil
	}
	return (&ViewCert{Kind: best.kind, Cert: best.cert}).Encode(), nil
}

// pickViewCert is R2's choice among held certificates for a request for
// view: the highest enter(), ties to the QC (betterViewReportCert), and
// only if it enters above view.
func pickViewCert(rule EnterRule, held []viewReportCert, view ViewNumber) (viewReportCert, bool) {
	var (
		best  viewReportCert
		found bool
	)
	for _, c := range held {
		if c.kind == ViewReportKindJC {
			continue
		}
		if !found || betterViewReportCert(rule, c, best) {
			best, found = c, true
		}
	}
	if !found || rule.Enter(best.kind, best.view) <= view {
		return viewReportCert{}, false
	}
	return best, true
}

// ViewCertServer answers view_cert requests for an engine: members only,
// at most one reply per member per interval (a limiter of its own, not
// view_report's). A refused request gets no reply.
type ViewCertServer struct {
	engine   *ConsensusEngine
	isMember func(peer.ID) bool
	limiter  *viewReportLimiter
}

// NewViewCertServer serves e's certificates to the peers isMember names
// (nil: nobody), one reply per member per interval (zero:
// ViewCertServeInterval).
func NewViewCertServer(e *ConsensusEngine, interval time.Duration, isMember func(peer.ID) bool) *ViewCertServer {
	if interval <= 0 {
		interval = ViewCertServeInterval
	}
	return &ViewCertServer{engine: e, isMember: isMember, limiter: newViewReportLimiter(interval, isMember)}
}

// Serve is the handler for ViewCertNetwork.ServeViewCerts. It returns the
// body to send (nil: RESOURCE_UNAVAILABLE), or false for no reply (not a
// member, over the rate, or not a profile-1 engine).
func (s *ViewCertServer) Serve(view uint64, from peer.ID) ([]byte, bool) {
	if s.isMember == nil || !s.isMember(from) {
		return nil, false
	}
	if !s.limiter.allow(from) {
		return nil, false
	}
	body, err := s.engine.BuildViewCert(ViewNumber(view))
	if err != nil {
		return nil, false
	}
	return body, true
}

// viewCertObserver is told, under e.mu, of each Timeout this node sends and
// each view it enters. Implementations must not block or take e.mu.
type viewCertObserver interface {
	// ownTimeout: Timeout(view) was sent (cause: timer, fplus1 for the
	// AM33(b) join, catchup or announce for AM42); armed is how long the
	// view timer runs from now.
	ownTimeout(view ViewNumber, cause string, armed time.Duration)
	// viewEntered: the engine moved to view, by any path.
	viewEntered(view ViewNumber)
}

// setViewCertObserver installs o. Must only be called before the engine
// starts processing events.
func (e *ConsensusEngine) setViewCertObserver(o viewCertObserver) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.viewCertObs = o
}

// noteOwnTimeout tells the observer of a Timeout this node just sent.
// Caller must hold e.mu.
func (e *ConsensusEngine) noteOwnTimeout(view ViewNumber, cause string) {
	if e.viewCertObs != nil {
		e.viewCertObs.ownTimeout(view, cause, e.pacemaker.Remaining())
	}
}
