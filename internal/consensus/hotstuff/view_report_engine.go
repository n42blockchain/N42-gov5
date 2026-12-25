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

// ErrViewReportWithheld: this member answers no view request, because its
// key may have signed in a view its best certificate does not cover. Either
// it abstains (no record, no floor: nobody knows what the key signed), or it
// holds no certificate with enter() >= S, S = max(vote record, vote floor).
var ErrViewReportWithheld = errors.New("view report: withheld, no certificate covers every view this key may have signed")

// JournalEnter is E of the V14-1 start rule: the maximal enter() over the
// certificates a journal record holds (lock, committed QC, entry TC, entry
// JC, entry QC) under rule.
func JournalEnter(st *ConsensusState, rule EnterRule) ViewNumber {
	if st == nil {
		return rule.Enter(ViewReportKindQCVote, 0)
	}
	e := max(rule.Enter(ViewReportKindQCVote, st.LockedQC.View), rule.Enter(ViewReportKindQCVote, st.LastCommittedQC.View))
	if st.EntryTC != nil {
		e = max(e, rule.EnterTC(st.EntryTC.View, st.EntryTC.HighQC.View))
	}
	if st.EntryJC != nil {
		e = max(e, rule.Enter(ViewReportKindJC, st.EntryJC.View()))
	}
	if st.EntryQC != nil {
		e = max(e, rule.Enter(ViewReportKindQCVote, st.EntryQC.View))
	}
	return e
}

// JournalSigned is S of the V14-1 start rule: the highest view this key may
// have signed in according to the record (Round-1 vote, commit vote,
// Timeout, and the vote floor, which stands for a record that was lost).
func JournalSigned(st *ConsensusState) ViewNumber {
	if st == nil {
		return 0
	}
	return max(st.LastVotedView, st.LastCommitVotedView, st.HighestTimeoutView, st.VoteFloor)
}

// WithholdViewReportsBelow makes the responder answer no view request
// until it holds a certificate with enter() >= s (the V14-1 start rule for
// a journal with E < S). What the engine itself knows needs no call: every
// answer is checked against it (viewReportSignedLocked). Must only be called before
// the engine starts processing events.
func (e *ConsensusEngine) WithholdViewReportsBelow(s ViewNumber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reportsWithheldBelow = s
}

// ViewReportsWithheld reports whether the responder answers no view request
// now: it abstains, or no certificate it holds reaches S.
func (e *ConsensusEngine) ViewReportsWithheld() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.floorPending {
		return true
	}
	rule := e.enterRuleLocked()
	best := e.bestViewReportCertLocked(rule)
	return best.enter(rule) < e.viewReportSignedLocked()
}

// viewReportSignedLocked is the view a reported certificate must reach by
// enter(): the highest view this key may have signed in, as of now. It is
// the maximum of the votes, the Timeouts and the released block, restored or
// signed since the start; the vote floor in force, whatever set it and
// whenever (operator, journal, signed view reports); and the S the start
// rule found; and the view a withheld certificate enters (ruling 52 (f)). A running member normally holds a certificate for its current
// view, so nothing is withheld. The restored view can lie above every
// certificate held (a v1.3 record, a dropped certificate); then a Timeout in
// it raises S. Caller must hold e.mu.
func (e *ConsensusEngine) viewReportSignedLocked() ViewNumber {
	voted, _, commitVoted, _ := e.roundState.VoteCommitments()
	return max(e.reportsWithheldBelow, e.voteFloor, voted, commitVoted, e.roundState.HighestTimeoutView(), e.sealReservedView,
		e.withheldEnterLocked(e.enterRuleLocked()))
}

// startRule returns E and S of the V14-1 start rule: enter() of the best
// certificate this engine holds after the restore (one that failed or was
// not verified is not held), and the highest view the key may have signed.
func (e *ConsensusEngine) startRule(state *ConsensusState) (enter, signed ViewNumber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	rule := e.enterRuleLocked()
	signed = max(JournalSigned(state), e.viewReportSignedLocked())
	if !e.viewReportReadyLocked() {
		return JournalEnter(state, rule), signed // it sends no reports: the log line only
	}
	best := e.bestViewReportCertLocked(rule)
	return best.enter(rule), signed
}

// bestViewReportCertLocked is the held certificate with the maximal enter().
// Every held certificate competes by enter(): a TC that entered a later
// tenure window beats a QC of a higher view. The held certificates only
// rise in view (lock, committed QC, EntryQC, highest TC, JC). The HighQC of a
// TC adopted since the start is behind the lock or the EntryQC as well. That
// of a restored TC may not be; a later TC can then lower the reported enter(),
// never below a view this key signed in. A node that holds none reports
// genesis. Caller must hold e.mu.
func (e *ConsensusEngine) bestViewReportCertLocked(rule EnterRule) viewReportCert {
	best, ok := maximalViewReportCert(rule, e.heldViewReportCertsLocked(true))
	if !ok {
		best, _ = e.viewReportQCLocked(&QuorumCertificate{})
	}
	return best
}

// maximalViewReportCert is the best of held (betterViewReportCert), the
// first one on a full tie, and false when held is empty.
func maximalViewReportCert(rule EnterRule, held []viewReportCert) (best viewReportCert, ok bool) {
	for i, c := range held {
		if i == 0 || betterViewReportCert(rule, c, best) {
			best = c
		}
	}
	return best, len(held) > 0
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
	high ViewNumber // a TC's HighQC view
	cert []byte
}

// enter is enter(cert) under rule.
func (c viewReportCert) enter(rule EnterRule) ViewNumber {
	if c.kind == ViewReportKindTC {
		return rule.EnterTC(c.view, c.high)
	}
	return rule.Enter(c.kind, c.view)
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
	ea, eb := a.enter(rule), b.enter(rule)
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
// its HighQC, of whatever view (ruling 57), verify (a genesis HighQC is sent
// in its canonical form; the TC signature covers only base(4, view)). Caller
// must hold e.mu.
func (e *ConsensusEngine) viewReportTCLocked(tc *TimeoutCertificate) (viewReportCert, bool) {
	if tc == nil || tc.View == 0 {
		return viewReportCert{}, false
	}
	c := tc.Clone()
	if c.HighQC.View == 0 {
		c.HighQC = GenesisQC()
	}
	if e.verifyTCWithSet(&c, e.p1Set) != nil {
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
	return viewReportCert{kind: ViewReportKindTC, view: c.View, high: c.HighQC.View, cert: b}, true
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
	if tc, ok := e.viewReportTCLocked(e.sendableTC()); ok {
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
		// AM50: a QC kept unverified at restore is never offered as held.
		if e.lockMark.names(qc) || e.commitMark.names(qc) {
			continue
		}
		// Ruling 52: nor is a restored QC whose block is not here.
		if qc != nil && qc == e.withheldQCLocked() {
			continue
		}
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
// holds only the genesis QC reports it.
//
// Invariant: a report covers every view the reporter's key may have signed.
// So a member that abstains (no record, no floor) sends none, and a member
// with a floor sends none until it holds a certificate with enter() at or
// above it. Otherwise two keys that lose their records one after the other,
// plus one liar, can give a second Round-1 vote in one view.
func (e *ConsensusEngine) BuildViewReport(nonce types.Hash) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.eventsStarted = true
	if !e.viewReportReadyLocked() {
		return nil, ErrViewReportUnavailable
	}
	if e.floorPending {
		return nil, ErrViewReportWithheld
	}
	rule := e.enterRuleLocked()
	best := e.bestViewReportCertLocked(rule)
	enter, s := best.enter(rule), e.viewReportSignedLocked()
	if enter < s {
		if enter != e.reportsWithheldLoggedE {
			e.reportsWithheldLoggedE = enter
			log.Warn("hotstuff: view report refused: E<S", "E", enter, "S", s, "floor", e.voteFloor, "view", e.roundState.CurrentView())
		}
		return nil, ErrViewReportWithheld
	}
	if e.reportsWithheldBelow > 0 || e.reportsWithheldLoggedE > 0 {
		log.Warn("hotstuff: view reports resumed: E>=S", "E", enter, "S", s, "view", e.roundState.CurrentView())
		e.reportsWithheldBelow, e.reportsWithheldLoggedE = 0, 0
	}
	vm := min(e.roundState.CurrentView(), enter)
	var zero types.Hash
	sig, err := e.signLocked(ViewReportPreimage(*e.h2V4Identity, nonce, vm, best.kind, zero, best.cert))
	if err != nil {
		return nil, err
	}
	r := &ViewReport{
		Version: ViewReportVersion, Member: uint32(e.myIndex), VM: vm, Kind: best.kind, Cert: best.cert,
		Sig: sig.Marshal(),
	}
	return r.Encode(), nil
}

// AdoptViewReport takes the certificate of a reply that passed checks 1-5
// (verified, AM44 item 2) through the normal certificate paths (AM38 item
// 1): a QC above the current view is a QC view jump -- lock on it, request
// sync, move to qc.view + 1; a QC at or below the view only raises the lock;
// a TC enters max(VAT(tc.view), high_qc.view + 1) when its VAT is above the
// current view, else its HighQC is taken as a QC by itself (AM48 1.3); a JC is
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
	e.eventsStarted = true
	if !e.profile1() {
		return nil
	}
	defer e.tryEndAbstentionLocked()
	e.noteShownLocked(max(rep.CertView, rep.Enter)) // also if the adoption fails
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
// tryQCViewJump after its verification), through adoptQC; a view report
// is a quorum-derived carrier (AM48 1.2). Caller must hold e.mu.
func (e *ConsensusEngine) adoptViewReportQCLocked(qc *QuorumCertificate) error {
	if qc.View == 0 || !certViewValid(qc.View) {
		return nil
	}
	_, err := e.adoptQC(qc, adoptSrc{name: "view-report", quorum: true, qcEntry: true, syncRequired: true})
	return err
}

// adoptViewReportTCLocked: the TC view-jump path for a verified TC (as
// processEmbeddedTC after its verification), through adoptQC. Caller must
// hold e.mu.
func (e *ConsensusEngine) adoptViewReportTCLocked(tc *TimeoutCertificate) error {
	if tc.View == 0 || !certViewValid(tc.View) {
		return nil
	}
	_, err := e.adoptQC(&tc.HighQC, adoptSrc{name: "view-report-tc", tc: tc, syncRequired: true})
	return err
}

// SetViewReportFloor notes the V14-1 floor VAT(N0) under this engine's rule
// (never below minFloor, CP1's VAT(q + 1), nor below the view this member is in)
// as collected. It ends the abstention only if a commit above it is held already
// (abstain.go). The record keeps the floor as the least value of an operator
// floor; if that cannot be written, nothing is noted and the error is returned.
// It does nothing when the node is not abstaining. It returns the floor in force
// or collected, and whether this call noted one.
func (e *ConsensusEngine) SetViewReportFloor(n0, minFloor ViewNumber) (ViewNumber, bool, error) {
	return e.SetViewReportFloorFrom(n0, minFloor, nil)
}

// SetViewReportFloorFrom is SetViewReportFloor naming the members whose
// counted reports gave n0 (logged with the floor: reports=<k>
// senders=[...]).
func (e *ConsensusEngine) SetViewReportFloorFrom(n0, minFloor ViewNumber, senders []uint32) (ViewNumber, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.setViewReportFloorLocked(n0, minFloor, senders)
}

// setRoundFloor is SetViewReportFloorFrom for a round begun at from
// (beginReportRound). It notes nothing if a message was lost since.
func (e *ConsensusEngine) setRoundFloor(from uint64, n0, minFloor ViewNumber, senders []uint32) (ViewNumber, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.floorPending && from != e.reportsFrom {
		return 0, false, nil
	}
	return e.setViewReportFloorLocked(n0, minFloor, senders)
}

func (e *ConsensusEngine) setViewReportFloorLocked(n0, minFloor ViewNumber, senders []uint32) (ViewNumber, bool, error) {
	e.eventsStarted = true
	if !e.floorPending {
		return e.voteFloor, false, nil
	}
	if e.restoreHalt != nil {
		return 0, false, e.restoreHalt
	}
	if e.voteJournal == nil {
		return 0, false, errors.New("view report floor: no vote journal; the floor cannot be persisted")
	}
	// Never below the own view either: a certificate can bring this member to
	// a view that the round's reports do not reach yet, and its key may have
	// signed there before the record was lost. The record can name a later view
	// still, whose entry was journalled and then failed. Nor below the view that a held certificate
	// leads to: the PrepareQC of the own view leads to the next one, where the
	// key may have voted too (rule 5e). Certificates that came while abstaining
	// are in the record (noteCertWhileAbstaining).
	rule := e.enterRuleLocked()
	floor := max(ViewReportFloor(n0, minFloor, rule), e.roundState.CurrentView(), e.journalledEntryView,
		JournalEnter(e.snapshotState(), rule))
	prev := e.collectedFloor
	e.collectedFloor = max(floor, prev)
	if err := e.writeRecord(e.snapshotState()); err != nil {
		e.collectedFloor = prev
		return 0, false, fmt.Errorf("journal the view-report floor %d: %w", floor, err)
	}
	if len(senders) > 0 {
		e.reportersSeen = len(senders)
	}
	log.Warn("hotstuff: vote floor from signed view reports (V14-1); the member abstains until a commit above it",
		"floor", e.collectedFloor, "n0", n0, "minFloor", minFloor, "source", "view-report", "view", e.roundState.CurrentView(),
		"reports", len(senders), "senders", fmt.Sprint(senders))
	e.tryEndAbstentionLocked()
	return e.collectedFloor, true, nil
}
