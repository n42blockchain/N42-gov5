// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-1 on the consensus engine: the responder's signed report, the
// requester's adoption of reported certificates (AM38 item 1), and the
// floor VAT(N0), journalled before the AM43 abstention ends. Profile 1 only.

package hotstuff

import (
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// ErrViewReportUnavailable: this engine neither serves nor requests view
// reports (not profile 1, no H2-v4 identity, or not a member).
var ErrViewReportUnavailable = errors.New("view report: not a profile-1 member with an H2-v4 identity")

// ErrViewReportWithheld: the V14-1 start rule found E < S in the journal
// and this node holds no certificate with enter() >= S yet; it answers no
// view request (WithholdViewReportsBelow).
var ErrViewReportWithheld = errors.New("view report: withheld, E < S since the start")

// JournalEnter is E of the V14-1 start rule: the maximal enter() over the
// certificates a journal record holds (lock, committed QC, entry TC, entry
// JC, entry QC) under rule.
func JournalEnter(st *ConsensusState, rule EnterRule) ViewNumber {
	if st == nil {
		return rule.Enter(ViewReportKindQCVote, 0)
	}
	e := max(rule.Enter(ViewReportKindQCVote, st.LockedQC.View), rule.Enter(ViewReportKindQCVote, st.LastCommittedQC.View))
	if st.EntryTC != nil {
		e = max(e, rule.Enter(ViewReportKindTC, st.EntryTC.View))
	}
	if st.EntryJC != nil {
		e = max(e, rule.Enter(ViewReportKindJC, st.EntryJC.View()))
	}
	if st.EntryQC != nil {
		e = max(e, rule.Enter(ViewReportKindQCVote, st.EntryQC.View))
	}
	return e
}

// JournalSigned is S of the V14-1 start rule: the highest view the record
// says this node signed in (Round-1 vote, commit vote, Timeout).
func JournalSigned(st *ConsensusState) ViewNumber {
	if st == nil {
		return 0
	}
	return max(st.LastVotedView, st.LastCommitVotedView, st.HighestTimeoutView)
}

// WithholdViewReportsBelow makes the responder answer no view request
// until it holds a certificate with enter() >= s (the V14-1 start rule for
// a journal with E < S). Must only be called before the engine starts
// processing events.
func (e *ConsensusEngine) WithholdViewReportsBelow(s ViewNumber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reportsWithheldBelow = s
}

// ViewReportsWithheld reports whether the responder still withholds
// (E < S since the start).
func (e *ConsensusEngine) ViewReportsWithheld() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reportsWithheldBelow > 0
}

// viewReportReadyLocked reports whether V14-1 applies to this engine.
// Caller must hold e.mu.
func (e *ConsensusEngine) viewReportReadyLocked() bool {
	return e.profile1() && e.h2V4Identity != nil && e.isMember() && e.secretKey != nil
}

// ViewReportParams returns what a requester checks replies against: the
// chain identity, the validator set (profile 1: the genesis set), this
// node's own index and the chain's view-entry rule (check 5, N0).
func (e *ConsensusEngine) ViewReportParams() (H2V4ChainIdentity, *ValidatorSet, ValidatorIndex, EnterRule, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.viewReportReadyLocked() {
		return H2V4ChainIdentity{}, nil, 0, EnterRule{}, ErrViewReportUnavailable
	}
	return *e.h2V4Identity, e.p1Set, e.myIndex, e.enterRuleLocked(), nil
}

// viewReportCert is a certificate the responder may report.
type viewReportCert struct {
	kind byte
	view ViewNumber
	cert []byte
}

// viewReportKindRank orders kinds on an enter() and view tie: QC, then TC,
// then JC (fewest pairings first).
func viewReportKindRank(kind byte) int {
	switch kind {
	case ViewReportKindQCVote, ViewReportKindQCCommit:
		return 0
	case ViewReportKindTC:
		return 1
	default:
		return 2
	}
}

// betterViewReportCert reports whether a beats b for the responder: the
// higher enter(), then the higher view, then QC, TC, JC (tenure amendment).
func betterViewReportCert(rule EnterRule, a, b viewReportCert) bool {
	ea, eb := rule.Enter(a.kind, a.view), rule.Enter(b.kind, b.view)
	if ea != eb {
		return ea > eb
	}
	if a.view != b.view {
		return a.view > b.view
	}
	return viewReportKindRank(a.kind) < viewReportKindRank(b.kind)
}

// viewReportQCLocked classifies a QC this node holds for a report: the
// genesis QC (kind 1, canonical bytes), or a QC that verifies in the Vote
// domain (kind 1) or the Commit domain with a zero changes_hash (kind 2,
// profile 1). It returns false for a QC that verifies in neither: the
// responder reports only certificates it verified. Caller must hold e.mu.
func (e *ConsensusEngine) viewReportQCLocked(qc *QuorumCertificate) (viewReportCert, bool) {
	if qc == nil {
		return viewReportCert{}, false
	}
	if qc.View == 0 {
		g := GenesisQC()
		b, err := EncodeQC(&g)
		return viewReportCert{kind: ViewReportKindQCVote, cert: b}, err == nil
	}
	b, err := EncodeQC(qc)
	if err != nil {
		return viewReportCert{}, false
	}
	if _, err := decodeCanonicalQC(b); err != nil {
		return viewReportCert{}, false
	}
	if e.verifyQCWithSet(qc, e.p1Set) == nil {
		return viewReportCert{kind: ViewReportKindQCVote, view: qc.View, cert: b}, true
	}
	if e.verifyCommitQCWithSet(qc, e.p1Set) == nil {
		return viewReportCert{kind: ViewReportKindQCCommit, view: qc.View, cert: b}, true
	}
	return viewReportCert{}, false
}

// viewReportTCLocked is viewReportQCLocked for the highest TC: the TC and
// its HighQC verify (a genesis HighQC is sent in its canonical form; the TC
// signature covers only base(4, view)). Caller must hold e.mu.
func (e *ConsensusEngine) viewReportTCLocked(tc *TimeoutCertificate) (viewReportCert, bool) {
	if tc == nil || tc.View == 0 {
		return viewReportCert{}, false
	}
	c := tc.Clone()
	if c.HighQC.View == 0 {
		c.HighQC = GenesisQC()
	}
	if c.HighQC.View >= c.View || e.verifyTCWithSet(&c, e.p1Set) != nil {
		return viewReportCert{}, false
	}
	if c.HighQC.View > 0 && e.verifyQCAnyDomainWithSet(&c.HighQC, e.p1Set) != nil {
		return viewReportCert{}, false
	}
	b, err := encodeTC(&c)
	if err != nil {
		return viewReportCert{}, false
	}
	if _, err := decodeCanonicalTC(b); err != nil {
		return viewReportCert{}, false
	}
	return viewReportCert{kind: ViewReportKindTC, view: c.View, cert: b}, true
}

// viewReportJCLocked is the held join certificate as a kind-4 candidate,
// re-checked against the genesis set as a requester checks it (DecodeJC,
// VerifyJC). Caller must hold e.mu.
func (e *ConsensusEngine) viewReportJCLocked(jc *JoinCertificate) (viewReportCert, bool) {
	if jc == nil {
		return viewReportCert{}, false
	}
	b, err := EncodeJC(jc)
	if err != nil {
		return viewReportCert{}, false
	}
	dec, err := DecodeJC(b, int(e.p1Set.Len()))
	if err != nil || VerifyJC(*e.h2V4Identity, e.p1Set, dec) != nil {
		return viewReportCert{}, false
	}
	return viewReportCert{kind: ViewReportKindJC, view: dec.View(), cert: b}, true
}

// viewReportCandidatesLocked lists the non-QC certificates this node may
// report, each verified, in tie order: the highest TC, then (withJC) the
// join certificate. Caller must hold e.mu.
func (e *ConsensusEngine) viewReportCandidatesLocked(withJC bool) []viewReportCert {
	var out []viewReportCert
	if tc, ok := e.viewReportTCLocked(e.roundState.HighestTC()); ok {
		out = append(out, tc)
	}
	if !withJC {
		return out
	}
	if jc, ok := e.viewReportJCLocked(e.joinCert); ok {
		out = append(out, jc)
	}
	return out
}

// heldViewReportCertsLocked lists every certificate this node holds and
// verified, in the responder's tie order: the higher of the lock and the
// last committed QC, the other one, the QC its view was entered by
// (EntryQC: above a lock clamped on disk after a restart, AM35), the
// highest TC, then (withJC) the join certificate. The view_report and
// view_cert servers both pick from it. Caller must hold e.mu.
func (e *ConsensusEngine) heldViewReportCertsLocked(withJC bool) []viewReportCert {
	lock, committed := e.roundState.LockedQC(), e.roundState.LastCommittedQC()
	first, second := lock, committed
	if committed != nil && (lock == nil || committed.View > lock.View) {
		first, second = committed, lock
	}
	var out []viewReportCert
	for _, qc := range []*QuorumCertificate{first, second, e.entryQC} {
		if c, ok := e.viewReportQCLocked(qc); ok {
			out = append(out, c)
		}
	}
	return append(out, e.viewReportCandidatesLocked(withJC)...)
}

// BuildViewReport is the responder (V14-1): this member's verified
// certificate, QC, TC or JC, with the maximal enter() (ties: the higher
// view, then QC, TC, JC; tenure amendment), with
// v_m = min(current view, enter(cert)), signed over nonce. A node that
// holds only the genesis QC reports it. A journal-less node answers too: it
// reports only certificates it verified.
func (e *ConsensusEngine) BuildViewReport(nonce types.Hash) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.viewReportReadyLocked() {
		return nil, ErrViewReportUnavailable
	}
	// Every held certificate competes by enter(): a TC that entered a later
	// tenure window beats a QC of a higher view. The held certificates only
	// rise (lock, committed QC, EntryQC, highest TC, JC), so the reported
	// enter() never goes down. A node that holds none reports genesis.
	rule := e.enterRuleLocked()
	best, _ := e.viewReportQCLocked(&QuorumCertificate{})
	for i, c := range e.heldViewReportCertsLocked(true) {
		if i == 0 || betterViewReportCert(rule, c, best) {
			best = c
		}
	}
	if s := e.reportsWithheldBelow; s > 0 {
		enter := rule.Enter(best.kind, best.view)
		if enter < s {
			if enter != e.reportsWithheldLoggedE {
				e.reportsWithheldLoggedE = enter
				log.Warn("hotstuff: view report refused: E<S", "E", enter, "S", s, "view", e.roundState.CurrentView())
			}
			return nil, ErrViewReportWithheld
		}
		log.Warn("hotstuff: view reports resumed: E>=S", "E", enter, "S", s, "view", e.roundState.CurrentView())
		e.reportsWithheldBelow = 0
	}
	vm := min(e.roundState.CurrentView(), rule.Enter(best.kind, best.view))
	var zero types.Hash
	r := &ViewReport{
		Version: ViewReportVersion, Member: uint32(e.myIndex), VM: vm, Kind: best.kind, Cert: best.cert,
		Sig: e.secretKey.Sign(ViewReportPreimage(*e.h2V4Identity, nonce, vm, best.kind, zero, best.cert)).Marshal(),
	}
	return r.Encode(), nil
}

// AdoptViewReport takes the certificate of a reply that passed checks 1-5
// (verified, AM44 item 2) through the normal certificate paths (AM38 item
// 1): a QC above the current view is a QC view jump -- lock on it, request
// sync, move to qc.view + 1; a QC at or below the view only raises the lock;
// a TC moves the node past tc.view and its HighQC raises the lock; a JC is
// used for N0 only (v1.4 adds no way to enter a view on a received JC). None of
// this casts a vote: an abstaining node keeps abstaining until its floor is
// journalled. Only call with a VerifiedViewReport from VerifyViewReport
// against this engine's ViewReportParams.
func (e *ConsensusEngine) AdoptViewReport(rep *VerifiedViewReport) error {
	if rep == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() {
		return nil
	}
	switch rep.Kind {
	case ViewReportKindQCVote, ViewReportKindQCCommit:
		if rep.QC != nil {
			return e.adoptViewReportQCLocked(rep.QC)
		}
	case ViewReportKindTC:
		if rep.TC != nil {
			return e.adoptViewReportTCLocked(rep.TC)
		}
	case ViewReportKindJC:
		// N0 only: a received JC enters no view and raises no lock.
	}
	return nil
}

// adoptViewReportQCLocked: the QC view-jump path for a verified QC (as
// tryQCViewJump after its verification). Caller must hold e.mu.
func (e *ConsensusEngine) adoptViewReportQCLocked(qc *QuorumCertificate) error {
	if qc.View == 0 || !certViewValid(qc.View) {
		return nil
	}
	currentView := e.roundState.CurrentView()
	targetView := qc.View + 1
	if targetView <= currentView {
		e.adoptVerifiedQC(qc, "view-report")
		return nil
	}
	log.Info("hotstuff: QC view jump from a view report (V14-1, AM38 item 1)",
		"currentView", currentView, "targetView", targetView, "qcView", qc.View)
	e.roundState.UpdateLockedQC(qc)
	// V14-1: entered by this QC, journalled with the view entry (EntryQC).
	e.keepEntryQCLocked(qc)
	e.roundState.ResetConsecutiveTimeouts()
	if err := e.emit(EngineOutput{Type: OutputSyncRequired, LocalView: currentView, TargetView: targetView}); err != nil {
		return err
	}
	if err := e.advanceToView(targetView); err != nil {
		return err
	}
	return e.emit(EngineOutput{Type: OutputViewChanged, View: e.roundState.CurrentView()})
}

// adoptViewReportTCLocked: the TC view-jump path for a verified TC (as
// processEmbeddedTC after its verification). Caller must hold e.mu.
func (e *ConsensusEngine) adoptViewReportTCLocked(tc *TimeoutCertificate) error {
	if tc.View == 0 || !certViewValid(tc.View) {
		return nil
	}
	e.roundState.UpdateHighestTC(tc)
	if tc.HighQC.View > 0 {
		e.adoptVerifiedQC(&tc.HighQC, "view-report-tc")
	}
	currentView := e.roundState.CurrentView()
	targetView := e.viewAfterTC(tc.View)
	if targetView <= currentView {
		return nil
	}
	log.Info("hotstuff: TC view jump from a view report (V14-1)",
		"currentView", currentView, "targetView", targetView, "tcView", tc.View, "highQCView", tc.HighQC.View)
	if err := e.emit(EngineOutput{Type: OutputSyncRequired, LocalView: currentView, TargetView: targetView}); err != nil {
		return err
	}
	if err := e.advanceToView(targetView); err != nil {
		return err
	}
	return e.emit(EngineOutput{Type: OutputViewChanged, View: e.roundState.CurrentView()})
}

// SetViewReportFloor ends the AM43 abstention with the V14-1 floor
// VAT(N0) under this engine's rule (never below minFloor, CP1's
// VAT(q + 1)). The floor is journalled
// BEFORE the abstention ends: on a journal failure the node keeps
// abstaining and the error is returned. It does nothing when the node is
// not abstaining (a journal or the operator already gave the floor, which
// is final). It returns the floor in force and whether this call set it.
func (e *ConsensusEngine) SetViewReportFloor(n0, minFloor ViewNumber) (ViewNumber, bool, error) {
	return e.SetViewReportFloorFrom(n0, minFloor, nil)
}

// SetViewReportFloorFrom is SetViewReportFloor naming the members whose
// counted reports gave n0 (logged with the floor: reports=<k>
// senders=[...]).
func (e *ConsensusEngine) SetViewReportFloorFrom(n0, minFloor ViewNumber, senders []uint32) (ViewNumber, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.floorPending {
		return e.voteFloor, false, nil
	}
	if e.voteJournal == nil {
		return 0, false, errors.New("view report floor: no vote journal; the floor cannot be persisted")
	}
	floor := ViewReportFloor(n0, minFloor, e.enterRuleLocked())
	prevFloor := e.voteFloor
	e.voteFloor, e.floorPending = max(floor, prevFloor), false
	if err := e.voteJournal.JournalVote(e.snapshotState()); err != nil {
		e.voteFloor, e.floorPending = prevFloor, true
		return 0, false, fmt.Errorf("journal the view-report floor %d: %w", floor, err)
	}
	log.Warn("hotstuff: vote floor from signed view reports (V14-1)",
		"floor", e.voteFloor, "n0", n0, "minFloor", minFloor, "source", "view-report", "view", e.roundState.CurrentView(),
		"reports", len(senders), "senders", fmt.Sprint(senders))
	return e.voteFloor, true, nil
}
