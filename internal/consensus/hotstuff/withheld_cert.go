// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"slices"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// Ruling 52. A PrepareQC does not prove that anybody holds its block. When all
// members lose power between the QC and the durable write of the block, the QC
// can come back from a view-entry record and the block from nowhere; as
// anybody's lock it would make the leader extend a block that does not exist.
// So a restored entry QC, and a restored TC whose HighQC names such a block, is
// withheld until the block is held durably here: it is sent in no message and
// no reply, and the member sends no view report (a lower one would understate
// the views it has been in). It never was the lock. The view it entered stands.
//
// A CommitQC is no such certificate (ruling 49 (b)): f + 1 honest members had
// the block durable before they signed for it. It is never withheld, a restored
// one becomes the lock again (restoreUndecidedCommit), and its block is asked
// for.
//
// Members that come back in a view w below can then get past it only by a TC of
// their own. So every member that can show them no QC or TC leading past w, the
// withholding ones and those that joined these by f + 1 Timeouts, also signs
// Timeout(w) when another member's reaches it (answerLateTimeout).

// lateTimeoutWindow is how far below its own view a member still answers a
// Timeout with its own. Gossip drops a Timeout more than lateVoteWindow views
// below (classifyGossipAge), so one from further down is answered only when the
// other member repeats it, which goes to every peer directly.
const lateTimeoutWindow = 50

// withheldCerts names the restored certificates not to be sent, by view; 0 is
// none. A certificate received since the start is not one of them.
type withheldCerts struct {
	qcView, tcView ViewNumber
	// wanted are the blocks of restored CommitQCs that are not durable here.
	wanted []types.Hash
}

// WithholdRestoredCertificates marks the restored entry QC and TC whose block
// held does not find. Must only be called before the engine starts processing
// events, after every restore.
func (e *ConsensusEngine) WithholdRestoredCertificates(held func(hash types.Hash) (parent types.Hash, ok bool)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() {
		return
	}
	missing := func(qc *QuorumCertificate) bool {
		if qc == nil || qc.View == 0 || e.certBlockHeldLocked(qc.BlockHash) {
			return false
		}
		if parent, ok := held(qc.BlockHash); ok {
			e.rememberImported(qc.BlockHash, parent)
			return false
		}
		if e.verifiedCommitQC(qc) {
			e.withheld.wanted = append(e.withheld.wanted, qc.BlockHash)
			return false
		}
		return true
	}
	if qc := e.roundState.LastCommittedQC(); e.commitUnplaced(qc) {
		e.withheld.wanted = append(e.withheld.wanted, qc.BlockHash)
	}
	if qc := e.entryQC; missing(qc) {
		e.withheld.qcView = qc.View
		log.Warn("hotstuff: restored entry QC withheld until its block is here", "qcView", qc.View, "hash", qc.BlockHash, "view", e.roundState.CurrentView())
	}
	if tc := e.roundState.HighestTC(); tc != nil && missing(&tc.HighQC) {
		e.withheld.tcView = tc.View
		log.Warn("hotstuff: restored TC withheld until the block of its high QC is here", "tcView", tc.View, "highQCView", tc.HighQC.View, "hash", tc.HighQC.BlockHash, "view", e.roundState.CurrentView())
	}
}

// certBlockHeldLocked reports whether the block of a certificate is durable
// here, or stands behind the lock or the committed QC: those came from this
// member's own durable record or, since the start, from a member that sends
// them. Caller must hold e.mu.
func (e *ConsensusEngine) certBlockHeldLocked(hash types.Hash) bool {
	if e.importedBlocks[hash] && !e.notDurable[hash] {
		return true
	}
	lock, committed := e.roundState.LockedQC(), e.roundState.LastCommittedQC()
	return lock != nil && lock.BlockHash == hash || committed != nil && committed.BlockHash == hash
}

// withheldQCLocked is the entry QC while it is withheld, else nil. It lets the
// QC go once its block is here. Caller must hold e.mu.
func (e *ConsensusEngine) withheldQCLocked() *QuorumCertificate {
	if e.withheld.qcView == 0 || e.entryQC == nil || e.entryQC.View != e.withheld.qcView {
		return nil
	}
	if e.certBlockHeldLocked(e.entryQC.BlockHash) {
		log.Info("hotstuff: restored entry QC no longer withheld", "qcView", e.entryQC.View)
		e.withheld.qcView = 0
		return nil
	}
	return e.entryQC
}

// withheldTCLocked is withheldQCLocked for the highest TC.
func (e *ConsensusEngine) withheldTCLocked() *TimeoutCertificate {
	tc := e.roundState.HighestTC()
	if e.withheld.tcView == 0 || tc == nil || tc.View != e.withheld.tcView {
		return nil
	}
	if e.certBlockHeldLocked(tc.HighQC.BlockHash) {
		log.Info("hotstuff: restored TC no longer withheld", "tcView", tc.View)
		e.withheld.tcView = 0
		return nil
	}
	return tc
}

// sendableTC is the highest TC, or nil while it is withheld: a TC is sent as
// it was formed or not at all. Caller must hold e.mu.
func (e *ConsensusEngine) sendableTC() *TimeoutCertificate {
	if e.withheldTCLocked() != nil {
		return nil
	}
	return e.roundState.HighestTC()
}

// withheldEnterLocked is the highest view a withheld certificate enters, 0
// when none is withheld. Caller must hold e.mu.
func (e *ConsensusEngine) withheldEnterLocked(rule EnterRule) (enter ViewNumber) {
	if qc := e.withheldQCLocked(); qc != nil {
		enter = rule.Enter(ViewReportKindQCVote, qc.View)
	}
	if tc := e.withheldTCLocked(); tc != nil {
		enter = max(enter, rule.EnterTC(tc.View, tc.HighQC.View))
	}
	return enter
}

// fetchWithheldBlocksLocked asks for the blocks of the withheld certificates
// and of restored CommitQCs.
// It runs with every own Timeout, so a lost request is repeated. Caller must
// hold e.mu.
func (e *ConsensusEngine) fetchWithheldBlocksLocked() {
	if qc := e.withheldQCLocked(); qc != nil {
		_ = e.emit(EngineOutput{Type: OutputExecuteBlock, Hash: qc.BlockHash})
	}
	if tc := e.withheldTCLocked(); tc != nil && (e.withheldQCLocked() == nil || tc.HighQC.BlockHash != e.entryQC.BlockHash) {
		_ = e.emit(EngineOutput{Type: OutputExecuteBlock, Hash: tc.HighQC.BlockHash})
	}
	e.withheld.wanted = slices.DeleteFunc(e.withheld.wanted, func(hash types.Hash) bool {
		return hash == e.ownCommitted || e.importedBlocks[hash] && !e.notDurable[hash]
	})
	for _, hash := range e.withheld.wanted {
		_ = e.emit(EngineOutput{Type: OutputExecuteBlock, Hash: hash})
	}
}

// leadsPast reports whether a member in view w leaves it on this certificate.
// enter() > w is not enough for a TC: one with VAT <= w moves no view by
// itself, and its HighQC of view w is only raised in place (AM48 1.3).
func (c viewReportCert) leadsPast(rule EnterRule, w ViewNumber) bool {
	if c.kind == ViewReportKindTC {
		return rule.VAT(c.view) > w || c.high > w
	}
	return c.enter(rule) > w
}

// answerLateTimeout signs a Timeout for the view w of another member's
// Timeout, w below this member's own view, while it can show no QC or TC that
// would bring the other one past w (ruling 52 (e)); a JC does not count, as not
// every client takes one. A Timeout promises no vote in w any more, which the
// durable record says already. The lock covers
// the last CommitVote, so its QC hides nothing. An abstaining member does not
// know what it signed and does not answer. Caller must hold e.mu.
func (e *ConsensusEngine) answerLateTimeout(timeout *TimeoutMessage) error {
	if !e.profile1() {
		return nil
	}
	w, view := timeout.View, e.roundState.CurrentView()
	if w >= view || view-w > lateTimeoutWindow || w <= e.roundState.LockedQC().View || w <= e.voteFloor || e.floorPending ||
		timeout.Sender == e.myIndex || !e.isMember() || e.removed ||
		e.journalledTimeoutView < w { // the first own Timeout writes it
		return nil
	}
	if last, ok := e.lateAnswered[w]; ok && time.Since(last) < e.pacemaker.baseTimeout {
		return nil
	}
	rule := e.enterRuleLocked()
	c, ok := pickViewCert(rule, e.heldViewReportCertsLocked(false), w)
	if ok && !c.leadsPast(rule, w) {
		ok = false
	}
	if ok || !e.verifyTimeoutSignature(e.p1Set, timeout) {
		return nil // it can show one: the other member asks for it (view_cert)
	}
	if e.executionWithholdsLocked() {
		return nil
	}
	signature, err := e.signLocked(e.timeoutSigningMessage(w))
	if err != nil {
		log.Error("hotstuff: not answering a late Timeout, the signature was refused", "view", w, "err", err)
		return nil
	}
	if _, again := e.lateAnswered[w]; !again {
		e.logOwnSignature("timeout", w, types.Hash{})
	}
	for v := range e.lateAnswered {
		if view-v > lateTimeoutWindow {
			delete(e.lateAnswered, v)
		}
	}
	log.Warn("hotstuff: no certificate to show that leads past a lower view, signing its Timeout too", "timeoutView", w, "view", view, "sender", timeout.Sender)
	if err := e.emit(EngineOutput{
		Type: OutputBroadcast,
		Message: &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{
			View:      w,
			HighQC:    e.roundState.LockedQC().Clone(),
			Sender:    e.myIndex,
			Signature: signature.Marshal(),
			HighTC:    e.sendableTC(),
		}},
		Direct: true,
	}); err != nil {
		return err
	}
	if e.lateAnswered == nil {
		e.lateAnswered = make(map[ViewNumber]time.Time)
	}
	e.lateAnswered[w] = time.Now()
	metricTimeoutSent("late-answer").Inc()
	return nil
}
