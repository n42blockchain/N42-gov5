// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// View certificate by direct request: the asker's receipt (TC gap rule R4).
// A certificate received by view_cert is verified and processed by the
// functions that handle the same certificate arriving by gossip without a
// signed carrier: a TC as a SyncInfo TC (verifySyncInfoTC, syncInfoTCJump,
// as processEmbeddedTC), a QC as a QC view jump (verifyJumpQC in the domain
// of its kind, qcViewJump, as tryQCViewJump). It may advance the view and
// raise the highest TC and the lock; it signs nothing those paths would
// not.

package hotstuff

import (
	"errors"
	"fmt"
)

var (
	// ErrViewCertVerify: the certificate failed the gossip verification.
	// It counts as one misbehaviour of the peer that sent it.
	ErrViewCertVerify = errors.New("view cert: certificate does not verify")
	// ErrViewCertLow: enter(cert) is at or below the asked view or the
	// current view (the server moved on only that far, or the reply is
	// late). Ignored without a penalty.
	ErrViewCertLow = errors.New("view cert: enter(cert) not above the view")
)

// ViewCertPenalizes reports whether a refused reply counts against the peer
// that sent it: a body that does not decode, or a certificate that does not
// verify.
func ViewCertPenalizes(err error) bool {
	return errors.Is(err, ErrViewCertDecode) || errors.Is(err, ErrViewCertVerify)
}

// ViewCertReceipt is what an accepted reply did.
type ViewCertReceipt struct {
	Kind     byte
	CertView ViewNumber
	Enter    ViewNumber
	From, To ViewNumber // the view before and after
}

// viewCertCarrier is the gossip carrier whose QC domain a kind names: kind 1
// verifies as a PrepareQC message's QC (vote domain), kind 2 as a Decide's
// CommitQC (commit domain).
func viewCertCarrier(kind byte) ConsensusMsgType {
	if kind == ViewReportKindQCCommit {
		return MsgDecide
	}
	return MsgPrepareQC
}

// takeLowViewCert takes the CommitQC of a reply that is too low to move the view,
// while the member waits for one: an old one may end the wait. Caller must hold
// e.mu.
func (e *ConsensusEngine) takeLowViewCert(c *ViewCert, qc *QuorumCertificate, tc *TimeoutCertificate) error {
	if !e.ch.src.waitsForCommit {
		return nil
	}
	if tc != nil {
		// Its HighQC may be a Round-1 QC as well, so a failure is no fault.
		if e.verifiedCommitQC(&tc.HighQC) {
			return e.takeCommitQCLocked(&tc.HighQC, "view-cert")
		}
		return nil
	}
	if c.Kind != ViewReportKindQCCommit || qc.View == 0 {
		return nil
	}
	if err := CheckH2V4CarriedChanges(c.Changes); err != nil {
		return fmt.Errorf("%w: %w: kind %d: %v", ErrViewCertVerify, ErrViewReportChangesHash, c.Kind, err)
	}
	if err := e.checkCommitQCLocked(qc); err != nil {
		return fmt.Errorf("%w: QC %d kind %d: %v", ErrViewCertVerify, qc.View, c.Kind, err)
	}
	return e.takeCommitQCLocked(qc, "view-cert")
}

// AcceptViewCert takes a view_cert reply body received for a request for
// asked. A reply whose enter(cert) is not above both asked and the current
// view is ignored (ErrViewCertLow, no penalty, nothing verified or kept) unless
// the member waits for a CommitQC (takeLowViewCert).
// Otherwise the certificate is verified and processed as gossip does it;
// a decode or verification failure is returned for the penalty
// (ViewCertPenalizes). On success the view has advanced to enter(cert), with
// two exceptions: a TC whose VAT is not above the current view moves no view by
// itself, and its HighQC of just that view is only raised in place (AM48 1.3);
// a Round-1 QC of a view whose second round is open here (secondRoundOpen).
// Then To == From.
func (e *ConsensusEngine) AcceptViewCert(body []byte, asked ViewNumber) (ViewCertReceipt, error) {
	c, err := DecodeViewCert(body)
	if err != nil {
		return ViewCertReceipt{}, err
	}
	qc, tc, err := c.Certificate()
	if err != nil {
		return ViewCertReceipt{}, err
	}
	// No fault of the peer: it may not know the void views.
	if err := e.voids.Load().cert("a peer asked for its view", qc, tc); err != nil {
		return ViewCertReceipt{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.eventsStarted = true
	if !e.viewCertReadyLocked() {
		return ViewCertReceipt{}, ErrViewCertUnavailable
	}
	r := ViewCertReceipt{Kind: c.Kind, From: e.roundState.CurrentView()}
	if tc != nil {
		r.CertView = tc.View
	} else {
		r.CertView = qc.View
	}
	rule := e.enterRuleLocked()
	r.Enter = rule.Enter(c.Kind, r.CertView)
	if tc != nil {
		r.Enter = rule.EnterTC(tc.View, tc.HighQC.View)
	}
	if r.CertView == 0 || !certViewValid(r.CertView) || r.Enter <= asked || r.Enter <= r.From {
		r.To = r.From
		if err := e.takeLowViewCert(c, qc, tc); err != nil {
			return r, err
		}
		return r, fmt.Errorf("%w: kind %d view %d enters %d, asked %d, current %d", ErrViewCertLow, c.Kind, r.CertView, r.Enter, asked, r.From)
	}
	// The H2-v4 profile signs the Commit domain over the zero changes_hash,
	// and gossip verifies a Commit QC (or a TC's Commit-domain HighQC) over
	// zero only: a reply carrying another changes_hash is refused as a
	// certificate that does not verify (kind 1 already failed decoding).
	if err := CheckH2V4CarriedChanges(c.Changes); err != nil {
		return r, fmt.Errorf("%w: %w: kind %d: %v", ErrViewCertVerify, ErrViewReportChangesHash, c.Kind, err)
	}
	if tc != nil {
		if err := e.verifySyncInfoTC(tc); err != nil {
			return r, fmt.Errorf("%w: TC %d: %v", ErrViewCertVerify, tc.View, err)
		}
		e.noteShownLocked(max(r.Enter, tc.View))
		err = e.syncInfoTCJump(tc)
	} else {
		if err := e.verifyJumpQC(qc, viewCertCarrier(c.Kind)); err != nil {
			return r, fmt.Errorf("%w: QC %d kind %d: %v", ErrViewCertVerify, qc.View, c.Kind, err)
		}
		e.noteShownLocked(r.Enter)
		_, err = e.qcViewJump(qc, adoptSrc{name: "view-cert", quorum: true})
	}
	r.To = e.roundState.CurrentView()
	return r, err
}
