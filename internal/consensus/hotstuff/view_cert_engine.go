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

	"github.com/n42blockchain/N42/log"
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

// ViewCertServer answers view_cert requests for an engine from any
// connected peer (draft 5: a server never refuses a peer only because it
// cannot map it to a member yet), at most one reply per peer per interval
// and G = 2(n-1)+8 per interval in total to peers not mapped to a member
// (draft 6: a mapped member is limited only per peer). The limiter is its
// own, not view_report's. A refused request gets no reply.
type ViewCertServer struct {
	engine  *ConsensusEngine
	limiter *viewCertLimiter
	logf    func(msg string, ctx ...interface{}) // serve lines; log.Debug, tests replace it
}

// NewViewCertServer serves e's certificates to any connected peer, one
// reply per peer per interval (zero: ViewCertServeInterval) and at most
// ViewCertGlobalRate(n) per interval for the current set of n validators.
func NewViewCertServer(e *ConsensusEngine, interval time.Duration) *ViewCertServer {
	if interval <= 0 {
		interval = ViewCertServeInterval
	}
	global := func() int {
		if vs := e.CurrentValidatorSet(); vs != nil {
			return ViewCertGlobalRate(int(vs.Len()))
		}
		return ViewCertGlobalRate(1)
	}
	return &ViewCertServer{engine: e, limiter: newViewCertLimiter(interval, global), logf: log.Debug}
}

// SetMemberMap tells the server which peers are mapped to a member; those
// bypass the global limit G (draft 6). Call it before serving.
func (s *ViewCertServer) SetMemberMap(isMember func(peer.ID) bool) {
	s.limiter.isMember = isMember
}

// Serve is the handler for ViewCertNetwork.ServeViewCerts. It returns the
// body to send (nil: RESOURCE_UNAVAILABLE), or false for no reply (over a
// rate limit, or not a profile-1 engine). Every refusal is logged at debug,
// rate-limited.
func (s *ViewCertServer) Serve(view uint64, from peer.ID) ([]byte, bool) {
	if ok, reason := s.limiter.allow(from); !ok {
		s.limiter.noteRefusal(from, view, reason)
		return nil, false
	}
	body, err := s.engine.BuildViewCert(ViewNumber(view))
	if err != nil {
		s.limiter.noteRefusal(from, view, err.Error())
		return nil, false
	}
	if body == nil {
		s.logf("hotstuff: view_cert served", "peer", from, "view", view, "kind", "unavailable")
		return nil, true
	}
	if c, derr := DecodeViewCert(body); derr == nil {
		var certView ViewNumber
		if qc, tc, cerr := c.Certificate(); cerr == nil {
			if tc != nil {
				certView = tc.View
			} else if qc != nil {
				certView = qc.View
			}
		}
		s.logf("hotstuff: view_cert served", "peer", from, "view", view, "kind", c.Kind, "certView", certView)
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
