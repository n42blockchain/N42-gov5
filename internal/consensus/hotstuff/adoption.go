// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM48 1.2 / 1.3: the one adoption step every verified QC that may move
// the lock or the view goes through.

package hotstuff

import (
	"fmt"

	"github.com/n42blockchain/N42/log"
)

// adoptSrc names where a verified QC handed to adoptQC came from and what
// its path does when the QC moves the view (AM48 1.2).
type adoptSrc struct {
	// name labels the log line.
	name string
	// carrierView is the view of the message that carried the QC: a
	// Timeout's, a Proposal's, a PrepareQC message's, a NewView's. Zero
	// for this node's own certificates and the held PrepareQC.
	carrierView ViewNumber
	// quorum marks a quorum-derived carrier (the view_cert reply, a view
	// report result): a QC of the current view moves the node (AM48 1.2).
	quorum bool
	// decide marks a Decide's CommitQC: the block commits on entry, and a
	// CommitQC of the current view moves the node without a CommitVote.
	decide bool
	// carrierVerified marks a carrier whose own signature verified (and,
	// for a PrepareQC message, whose QC view is the message's view). Only
	// such a carrier for a view > V moves the node on a QC of V (n42-52's
	// ruling); any other leaves that QC in place. A QC above V moves the
	// node whatever the carrier: the QC authenticates itself.
	carrierVerified bool
	// qcEntry marks a QC-based entry: the QC becomes the V14-1 entry
	// certificate and the consecutive-timeout count c resets (AM33).
	qcEntry bool
	// tc is set when the QC is a TC's HighQC (AM48 1.3).
	tc *TimeoutCertificate
	// countTC bumps n42_tc_formed_total on a TC entry.
	countTC bool
	// syncRequired emits OutputSyncRequired before the entry.
	syncRequired bool
	// quiet logs an in-place raise at Debug (the normal in-view paths).
	quiet bool
	// onEntered runs once the entry is decided, before advanceToView.
	onEntered func() error
	// afterAdvance runs after advanceToView, before OutputViewChanged.
	afterAdvance func() error
}

// adoptQC is the AM48 1.2 adoption step for a QC its caller has VERIFIED.
// With V the current view:
//   - qc.view < V: the lock is raised in place;
//   - qc.view == V: in place when the carrier is for a view <= V,
//     otherwise as entersOnEqual says (then V + 1);
//   - qc.view > V: the node enters qc.view + 1.
//
// A TC (src.tc, qc its HighQC) is AM48 1.3: with VAT = viewAfterTC(tc.view)
// it enters T = max(VAT, qc.view + 1), but only when VAT > V; the entry is
// a QC entry (entry QC kept, c reset) only when qc.view + 1 > VAT strictly,
// otherwise the TC is the entry certificate and c is kept. A stale TC
// (VAT <= V) moves no view by itself: its HighQC is a 1.2 source carried
// at VAT. It reports whether the view moved. Caller must hold e.mu.
func (e *ConsensusEngine) adoptQC(qc *QuorumCertificate, src adoptSrc) (bool, error) {
	if qc == nil {
		return false, nil
	}
	e.nameByCert(qc)
	v := e.roundState.CurrentView()
	if src.tc != nil {
		vat := e.viewAfterTC(src.tc.View)
		if vat > v {
			target := vat
			if qc.View+1 > vat { // the TC is won by its HighQC (strictly)
				target = qc.View + 1
				src.qcEntry, src.syncRequired = true, true
			}
			return e.enterAdopted(qc, target, src)
		}
		e.roundState.UpdateHighestTC(src.tc)
		src.tc, src.countTC, src.carrierView = nil, false, vat
	}
	// A 1.2 entry is a QC entry (c resets, AM48 1.6) unless the QC is a
	// Decide's, whose commit resets c itself.
	if !src.decide {
		src.qcEntry, src.syncRequired = true, true
	}
	switch {
	case qc.View > v:
		return e.enterAdopted(qc, qc.View+1, src)
	case qc.View == v && e.entersOnEqual(qc, src):
		return e.enterAdopted(qc, v+1, src)
	default:
		e.raiseLockInPlace(qc, src)
		return false, nil
	}
}

// entersOnEqual decides AM48 1.2's qc.view == V case: a QC carried by a
// message for a view <= V is raised in place; a Decide's CommitQC and a
// quorum-derived carrier enter V + 1; a single-sender carrier for a view
// > V enters V + 1 on a commit-domain QC only when its own signature
// verified (src.carrierVerified, n42-52's ruling: an unauthenticated or
// mismatched carrier never moves the view on QC(V)); a prepare-domain
// QC(V) stays in place until B+. Caller must hold e.mu.
func (e *ConsensusEngine) entersOnEqual(qc *QuorumCertificate, src adoptSrc) bool {
	v := e.roundState.CurrentView()
	switch {
	case src.decide, src.quorum:
		return true
	case src.carrierView <= v, !src.carrierVerified:
		// An honest carrier whose signature cannot be checked yet also
		// stays here: one for a view whose validator set this node does not
		// hold exactly (across an epoch boundary, a set not yet staged)
		// fails the sender check, and its QC(V) is raised in place without
		// moving the view until the set arrives (n42-52 note on step 2).
		// Liveness only: a higher QC, the TC or the Decide still move it.
		// TODO(AM48): add TestAM48_EpochBoundaryCarrierQCOfViewLiveness,
		// a node in V at an epoch boundary receiving honest Timeout(V+1)
		// carriers signed by the next set with QC(V), showing it still
		// leaves V (on the TC or Decide) once the set is known.
		return false
	case e.qcInCommitDomain(qc):
		// CommitQC(V) exists: no CommitVote, enter V + 1.
		return true
	default:
		// TODO(AM48 B+): the B+ hold, or the CommitVote-first step, for a
		// prepare-domain QC(V); until B+ lands the QC stays in place.
		return false
	}
}

// qcInCommitDomain reports whether qc, already verified in some domain,
// is a CommitQC: it verifies in the commit domain and not in the vote
// domain (both checks go through the certificate cache, failures
// included). Caller must hold
// e.mu.
func (e *ConsensusEngine) qcInCommitDomain(qc *QuorumCertificate) bool {
	if qc.View == 0 {
		return false
	}
	vs := e.resolveQCValidatorSet(qc.View, len(qc.Signers))
	return e.verifyCommitQCWithSet(qc, vs) == nil && e.verifyQCWithSet(qc, vs) != nil
}

// raiseLockInPlace raises the lock to qc when above it; the view does not
// move and c is kept (AM38 item 1). Caller must hold e.mu.
func (e *ConsensusEngine) raiseLockInPlace(qc *QuorumCertificate, src adoptSrc) {
	if qc.View <= e.roundState.LockedQC().View {
		return
	}
	logf := log.Info
	if src.quiet {
		logf = log.Debug
	}
	logf("hotstuff: lock raised from a verified QC (AM38)", "source", src.name,
		"oldLockView", e.roundState.LockedQC().View, "newLockView", qc.View, "blockHash", qc.BlockHash)
	e.roundState.UpdateLockedQC(qc)
	e.noteCertWhileAbstaining(qc)
}

// enterAdopted enters target on qc (and src.tc): the lock is raised, the
// Decide's block committed, the entry certificate kept, and the entry of
// target journalled (journalEntryAhead) BEFORE anything else happens:
// before advanceToView, the Decide's OutputBlockCommitted and the NewView.
// If that write fails nothing is adopted (AM48 1.2, F8): the round state,
// entry QC and persisted-lock mark return to their prior values in the
// same step (nothing was signed or read in between), the node stays in its
// view with its lock, and the error is returned. Caller must hold e.mu.
func (e *ConsensusEngine) enterAdopted(qc *QuorumCertificate, target ViewNumber, src adoptSrc) (bool, error) {
	from := e.roundState.CurrentView()
	tcView := ViewNumber(0)
	if src.tc != nil {
		tcView = src.tc.View
	}
	log.Info("hotstuff: entering a view on an adopted certificate (AM48 1.2/1.3)", "source", src.name,
		"currentView", from, "targetView", target, "qcView", qc.View, "tcView", tcView)
	savedRound, savedEntryQC, savedPersisted, savedCommitted := *e.roundState, e.entryQC, e.persistedLock, e.persistedCommitted
	if src.tc != nil {
		e.roundState.UpdateHighestTC(src.tc)
	}
	e.roundState.UpdateLockedQC(qc)
	if src.decide {
		e.roundState.Commit(qc.Clone())
	}
	if src.qcEntry {
		// V14-1: the view is entered by this QC; journalEntryAhead writes it
		// with the view entry (the lock written there may be AM35-clamped).
		e.keepEntryQCLocked(qc)
		e.roundState.ResetConsecutiveTimeouts()
	}
	if err := e.journalEntryAhead(target); err != nil {
		// Known limit of rule 5e: an abstaining member forgets qc here. A floor
		// that comes before qc (or a higher certificate) comes again does not
		// cover target.
		*e.roundState, e.entryQC, e.persistedLock, e.persistedCommitted = savedRound, savedEntryQC, savedPersisted, savedCommitted
		return false, fmt.Errorf("hotstuff: view %d not entered, its entry could not be journalled; staying in %d (AM48 F8): %w",
			target, from, err)
	}
	if src.countTC {
		e.countTCAdvance(src.tc.View)
	}
	// After the entry write, a step that fails before the view moved must
	// not leave the raised lock above the view (AM48 1.1): the in-memory
	// view-entry state returns to its prior values (5a' rollback exception:
	// nothing was signed at the raised lock and no path read it). The
	// durable record keeps the entry of target; a restart takes it (load
	// takes the max). A commit already reported (Decide: onEntered emitted
	// OutputBlockCommitted, which a consumer may have read) is kept: the
	// committed QC stays monotone and only the lock, view-entry and c roll
	// back. A Decide retried after this unwind emits OutputBlockCommitted
	// again for the same commit (review of 1299863b, finding 4), so the
	// consumer must accept duplicates: service.go's handler is idempotent
	// per hash (observe, anchor, canonical head and state persist rewrite
	// the same values, MarkCommitted is guarded by HasPendingChanges); only
	// the blocks-committed counter metric counts it twice.
	committed := false
	unwind := func(err error) (bool, error) {
		if e.roundState.CurrentView() == from {
			*e.roundState, e.entryQC, e.persistedLock, e.persistedCommitted = savedRound, savedEntryQC, savedPersisted, savedCommitted
			if committed && qc.View >= e.roundState.lastCommittedQC.View {
				e.roundState.lastCommittedQC = qc.Clone()
			}
			log.Error("hotstuff: adopted entry not completed, in-memory adoption rolled back (AM48 1.1)",
				"source", src.name, "view", from, "target", target, "err", err)
		}
		return false, err
	}
	if src.onEntered != nil {
		if err := src.onEntered(); err != nil {
			return unwind(err)
		}
		committed = src.decide
	}
	if src.syncRequired {
		// A hint to the sync layer: a dropped one is logged by emit and is
		// not a reason to stay behind.
		_ = e.emit(EngineOutput{Type: OutputSyncRequired, LocalView: from, TargetView: target})
	}
	if err := e.advanceToView(target); err != nil {
		return unwind(err)
	}
	if src.afterAdvance != nil {
		if err := src.afterAdvance(); err != nil {
			return false, err
		}
	}
	if err := e.emit(EngineOutput{Type: OutputViewChanged, View: e.roundState.CurrentView()}); err != nil {
		return false, err
	}
	return true, nil
}

// journalEntryAhead writes the entry of target (AM38 item 9) before the
// node moves there: the record is the current snapshot with View = target,
// so it carries the raised lock (AM35-clamped), the entry certificate and
// c of the entry. advanceToView's own entry journal is then a no-op.
// Applies where journalViewEntry does (profile 1, a journal, a member).
// Caller must hold e.mu.
func (e *ConsensusEngine) journalEntryAhead(target ViewNumber) error {
	if !e.profile1() || e.voteJournal == nil || !e.isMember() || e.journalledEntryView >= target {
		return nil
	}
	st := e.snapshotState()
	st.View = target
	if err := e.voteJournal.JournalVote(st); err != nil {
		metricViewEntryJournalFailed.Inc()
		log.Error("hotstuff: could not journal the view entry, not entering it (AM38 item 9, AM48 F8)",
			"view", e.roundState.CurrentView(), "target", target, "err", err)
		return err
	}
	e.journalledEntryView = target
	return nil
}
