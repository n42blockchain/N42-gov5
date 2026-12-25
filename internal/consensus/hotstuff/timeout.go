// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// View timeout handling for the HotStuff-2 engine.
// onTimeout is invoked by the pacemaker when the current view
// exceeds its deadline. It transitions the round state to
// PhaseTimedOut, broadcasts a TimeoutMsg signed with the local BLS
// key and drives view change recovery without breaking safety locks.

package hotstuff

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/log"
)

// onTimeout handles a view timeout triggered by the pacemaker.
func (e *ConsensusEngine) onTimeout() error {
	view := e.roundState.CurrentView()

	// Guard against a stale timer fire. The pacemaker reuses one timer that the
	// loop re-arms only after it fires; ResetForView (called on every view
	// advance) moves the deadline forward but does NOT re-arm the timer. So a
	// timer armed for an earlier view fires ~base-timeout after that view began,
	// by which point many healthy views may have committed — declaring the
	// CURRENT view timed out here would be a spurious timeout every base-timeout
	// interval, churning a needless view change. Ignore a fire whose deadline
	// has not actually passed; the loop re-arms to the current deadline on its
	// next iteration, so a genuine timeout still fires at the correct time.
	if !e.pacemaker.IsTimedOut() {
		return nil
	}
	return e.sendTimeout(view, timeoutCauseTimer)
}

// rearmBase arms the view timer at the base timeout (AM42 item 2): once this
// node has sent Timeout(view) the timer only paces re-broadcasts, and a node
// in back-off still re-broadcasts at least once per base timeout -- back-off
// delays giving up on a view, not telling laggards where the fleet is. The
// consecutive-timeout count is left as it is (AM33). Caller must hold e.mu.
func (e *ConsensusEngine) rearmBase(view ViewNumber) {
	e.syncPacemakerCommittee()
	e.pacemaker.ResetForView(view, 0)
}

// sendTimeout sends Timeout(view) now: the first one for the view, or a
// re-broadcast once this node already timed out in it. onTimeout calls it
// when the view timer has expired, OnCaughtUp (AM42) without waiting for the
// timer. Caller must hold e.mu.
func (e *ConsensusEngine) sendTimeout(view ViewNumber, cause string) error {
	// AM34: no timeout is signed for the last view; a TC for it is invalid.
	if !certViewValid(view) {
		log.Error("hotstuff: view 2^64-1 reached, not signing a timeout (AM34)")
		return nil
	}

	e.timerEndedView = view
	if e.silentLocked() || e.executionWithholdsLocked() {
		return e.silentTimeoutLocked(view, cause)
	}

	// A repeat also when the phase moved on (a proposal arriving after the
	// timeout re-enters Voting) or the timeout was restored after a restart:
	// Timeout(view) has been sent, so this is a re-broadcast (E7a).
	if e.roundState.Phase() == PhaseTimedOut || e.roundState.TimedOutInView(view) {
		// Already timed out: re-broadcast timeout for late arrivals.
		log.Warn("view timed out (repeat, re-broadcasting)", "view", view)
		e.rearmBase(view)

		// E7a: the Timeout is durable before it leaves (a no-op once the
		// first send of this view journalled it).
		if err := e.journalTimeout(view); err != nil {
			return err
		}
		message := e.timeoutSigningMessage(view)
		signature, err := e.signLocked(message)
		if err != nil {
			log.Error("hotstuff: not re-sending Timeout, the signature was refused", "view", view, "err", err)
			return nil
		}
		e.logOwnSignature("timeout", view, types.Hash{})
		timeoutMsg := &TimeoutMessage{
			View:      view,
			HighQC:    e.roundState.LockedQC().Clone(),
			Sender:    e.myIndex,
			Signature: signature.Marshal(),
			HighTC:    e.sendableTC(),
		}
		if err := e.emit(EngineOutput{
			Type: OutputBroadcast,
			Message: &ConsensusMsg{
				Type:    MsgTimeout,
				Payload: timeoutMsg,
			},
			Direct: true, // AM42 item 2: also point to point
		}); err != nil {
			return err
		}
		metricTimeoutSent(cause).Inc()
		e.noteOwnTimeout(view, cause)
		e.fetchWithheldBlocksLocked()

		// E7a: sendVote refuses this re-send, since this node has already
		// sent Timeout(view); it is kept so the refusal is metered.
		// Re-send this view's vote alongside the timeout re-broadcast: votes are
		// single-shot; on a lossy/degraded mesh the leader may have missed the
		// vote even though this node cast it (observed live: all nodes logged
		// "voting now" yet no QC formed). The leader's collector treats a
		// duplicate vote as a no-op, so the re-send is harmless when the first
		// one did arrive. Skipped when we ARE the leader for the view: the
		// leader's own vote went straight into its local collector and was never
		// on the wire, so re-sending it would only publish a vote addressed to
		// ourselves. (The leader now records a vote commitment for its own
		// proposal — the proposal is signed over the vote message — which is why
		// this guard is needed.)
		if h, ok := e.roundState.VotedHashInView(view); ok && !e.isLeader(e.myIndex, view, e.validatorSet()) {
			if verr := e.sendVote(view, h); verr != nil {
				log.Debug("timeout vote re-send failed", "view", view, "err", verr)
			}
		}

		if e.ownEntryMissing(timeoutMsg) {
			return e.processOwnTimeout(timeoutMsg) // it checks the quorum too
		}
		e.raiseOwnTimeout(view)

		// Check if quorum was reached while waiting. ANY node holding a
		// timeout quorum forms the TC and advances — view progression must
		// not depend on the next leader being alive (see tryFormTCAndAdvance).
		quorumSize := e.validatorSet().QuorumSize()
		nextView := e.viewAfterTC(view)
		if e.timeoutCollector != nil && e.timeoutCollector.HasQuorum(quorumSize) {
			return e.tryFormTCAndAdvance(view, nextView)
		}
		return nil
	}

	log.Warn("view timed out", "view", view)

	// Flush any pending vote buffers before transitioning.
	if len(e.prepareVoteBuf) > 0 {
		_ = e.flushPrepareVotes()
	}
	if len(e.commitVoteBuf) > 0 {
		_ = e.flushCommitVotes()
	}

	e.roundState.Timeout()
	// AM42 item 2: from here the timer paces re-broadcasts at the base rate.
	e.rearmBase(view)

	// E7a: from here on this node casts no Round-1 vote and no CommitVote in
	// view. A held CommitVote for the view is dropped; a pending deferred
	// Round-1 vote stays recorded but every vote path refuses it
	// (voteRefusedAfterTimeout). The record is durable before the Timeout is
	// sent (AM35 ordering); if it cannot be written, the Timeout is not sent.
	if e.pendingCommitQC != nil && e.pendingCommitQC.View <= view {
		log.Info("hotstuff: dropping held commit vote, view timed out (E7a)",
			"view", view, "blockHash", e.pendingCommitQC.BlockHash)
		e.dropHeldCommitQC("held-prepareqc-timeout")
	}
	if err := e.journalTimeout(view); err != nil {
		return err
	}

	// Keep importedBlocks across the timeout: a block we imported
	// we still have, and the new-view leader re-proposes it. Wiping here caused
	// the same import-gated-vote deadlock as wiping on advance (see advanceToView).

	// Preserve any already-collected timeouts.
	nValidators := e.validatorSet().Len()
	if e.timeoutCollector == nil {
		e.timeoutCollector = NewTimeoutCollector(view, nValidators)
	}

	message := e.timeoutSigningMessage(view)
	signature, err := e.signLocked(message)
	if err != nil {
		log.Error("hotstuff: not sending Timeout, the signature was refused", "view", view, "err", err)
		return nil
	}
	e.logOwnSignature("timeout", view, types.Hash{})

	timeoutMsg := &TimeoutMessage{
		View:      view,
		HighQC:    e.roundState.LockedQC().Clone(),
		Sender:    e.myIndex,
		Signature: signature.Marshal(),
		HighTC:    e.sendableTC(),
	}

	if err := e.emit(EngineOutput{
		Type: OutputBroadcast,
		Message: &ConsensusMsg{
			Type:    MsgTimeout,
			Payload: timeoutMsg,
		},
		// AM42 item 1: the restart announce MAY also go point to point.
		Direct: cause == timeoutCauseRestart,
	}); err != nil {
		return err
	}
	metricTimeoutSent(cause).Inc()
	e.noteOwnTimeout(view, cause)
	e.fetchWithheldBlocksLocked()

	return e.processOwnTimeout(timeoutMsg)
}

// ownEntryMissing reports whether this node's Timeout, sent just now, has to go
// into the collector: it has no entry there and its high QC verifies. The
// signature is the same in every copy, so an entry with it needs no check.
// Caller must hold e.mu.
func (e *ConsensusEngine) ownEntryMissing(timeout *TimeoutMessage) bool {
	if e.timeoutCollector != nil && e.timeoutCollector.HasSignature(e.myIndex, timeout.Signature) {
		e.timeoutCollector.verified[e.myIndex] = true
		return false
	}
	if err := e.verifyEmbeddedQC(&timeout.HighQC); err != nil {
		log.Warn("hotstuff: own timeout not counted, the lock does not verify", "view", timeout.View, "lockedQCView", timeout.HighQC.View, "err", err)
		return false
	}
	return true
}

// raiseOwnTimeout gives this node's collected Timeout for view the high QC of its
// lock, if that is higher and verifies: the lock may have risen since the Timeout
// was collected. The signature covers the view only and stays. Caller must hold
// e.mu.
func (e *ConsensusEngine) raiseOwnTimeout(view ViewNumber) {
	tc, lock := e.timeoutCollector, e.roundState.LockedQC()
	if tc == nil || tc.View() != view || !tc.verified[e.myIndex] ||
		lock.View <= tc.highQCView(e.myIndex) {
		return
	}
	// The check the certificate's builder makes: a QC that fails it would take
	// the whole entry out.
	if err := e.verifyQCAnyDomain(lock); err != nil {
		log.Warn("hotstuff: own timeout keeps its high QC, the lock does not verify", "view", view, "lockedQCView", lock.View, "err", err)
		return
	}
	tc.raiseHighQC(e.myIndex, lock.Clone())
}

// processOwnTimeout counts this node's own, freshly signed timeout: its
// signature needs no verification.
func (e *ConsensusEngine) processOwnTimeout(timeout *TimeoutMessage) error {
	return e.processTimeoutWith(timeout, true)
}

// processTimeout processes a timeout message received from the network.
func (e *ConsensusEngine) processTimeout(timeout *TimeoutMessage) error {
	return e.processTimeoutWith(timeout, false)
}

// processTimeoutWith is the timeout handler. Signatures of current-view
// timeouts are not verified one by one on arrival (AM22(b)): a timeout is
// decoded (subgroup check), its sender and embedded high QC are checked
// (the QC through the verified-certificate cache), and it is collected as
// pending. When the pending set reaches the TC threshold the collector
// batch-verifies it with one pairing check and drops any invalid signature
// (bisection) before the TC is built, so the emitted TC only aggregates
// verified signatures. own marks this node's own signature.
func (e *ConsensusEngine) processTimeoutWith(timeout *TimeoutMessage, own bool) error {
	view := e.roundState.CurrentView()

	if !certViewValid(timeout.View) {
		return &InvalidTCError{View: timeout.View, Reason: errCertViewOverflow}
	}

	if timeout.View < view {
		return e.adoptLateTimeoutHighQC(timeout)
	}

	if timeout.View > view {
		return e.handleFutureViewTimeout(view, timeout)
	}

	// A byte-identical repeat (re-broadcast, or a relayed copy) of a
	// timeout already collected needs no crypto at all, unless its high QC is
	// higher than the collected one: that counts for the TC and the lock.
	vs := e.validatorSet()
	if e.timeoutCollector != nil && e.timeoutCollector.HasSignature(timeout.Sender, timeout.Signature) {
		if own || timeout.HighQC.View <= e.timeoutCollector.highQCView(timeout.Sender) {
			return nil
		}
		if !e.verifyTimeoutSignature(vs, timeout) {
			return &InvalidSignatureError{View: view, ValidatorIndex: timeout.Sender}
		}
		if err := e.verifyEmbeddedQC(&timeout.HighQC); err != nil {
			return err
		}
		// As for a first copy, the QC is adopted before it is collected: if
		// the view entry cannot be written, the next copy is tried again.
		if moved, err := e.adoptTimeoutHighQC(timeout); err != nil || moved {
			return err
		}
		e.timeoutCollector.raiseHighQC(timeout.Sender, timeout.HighQC.Clone())
		return nil
	}

	// Current-view timeout processing.
	if _, err := vs.GetPublicKey(timeout.Sender); err != nil {
		return err
	}
	msg := e.timeoutSigningMessage(view)

	sig, sErr := bls.SignatureFromBytes(timeout.Signature)
	if sErr != nil {
		return &InvalidSignatureError{View: view, ValidatorIndex: timeout.Sender}
	}

	// On profile 1 the sender's signature comes before anything the message
	// carries. Elsewhere it is batch-verified at TC time (AM22(b)).
	signed := own || e.profile1()
	if !own && signed && !e.verifyTimeoutSignature(vs, timeout) {
		return &InvalidSignatureError{View: view, ValidatorIndex: timeout.Sender}
	}

	// Verify embedded high_qc.
	if err := e.verifyEmbeddedQC(&timeout.HighQC); err != nil {
		warnRefusal(refuseInvalid, "rejecting timeout with invalid high_qc",
			"view", view, "sender", timeout.Sender, "err", err)
		return err
	}

	// AM38 item 1: adopt a high QC above our lock, from a signed timeout only;
	// one left to the batch path pays its individual check here.
	if !own && !e.certAddsNothing(&timeout.HighQC) {
		if !signed && !e.verifyTimeoutSignature(vs, timeout) {
			return &InvalidSignatureError{View: view, ValidatorIndex: timeout.Sender}
		}
		// AM48 1.2: a high QC above the view enters qc.view + 1; this
		// Timeout is then for a view the node has left.
		if moved, err := e.adoptTimeoutHighQC(timeout); err != nil || moved {
			return err
		}
	}

	nValidators := vs.Len()
	quorumSize := vs.QuorumSize()
	nextView := e.viewAfterTC(view)

	if e.timeoutCollector == nil {
		e.timeoutCollector = NewTimeoutCollector(view, nValidators)
	}

	var addErr error
	if signed && (!own || timeout.Sender == e.myIndex) {
		addErr = e.timeoutCollector.addVerifiedTimeoutBytes(timeout.Sender, sig, timeout.Signature, timeout.HighQC.Clone())
	} else {
		addErr = e.timeoutCollector.AddPendingTimeout(timeout.Sender, sig, timeout.Signature, timeout.HighQC.Clone(), vs, msg)
	}
	if addErr != nil {
		if _, ok := addErr.(*DuplicateVoteError); ok {
			return nil
		}
		return addErr
	}
	if !own && e.profile1() {
		noteTimeoutReceived(view, timeout.Sender, e.timeoutCollector.TimeoutCount())
	}

	// ANY node holding a timeout quorum forms the TC and advances — view
	// progression must not depend on the next leader being alive (see
	// tryFormTCAndAdvance).
	if e.timeoutCollector.HasQuorum(quorumSize) {
		return e.tryFormTCAndAdvance(view, nextView)
	}

	if !own {
		return e.joinTimeoutAtFPlusOne(view, vs, msg)
	}
	return nil
}

// noteTimeoutReceived logs one line per newly collected current-view Timeout
// from another member (profile 1), so a leg report can time the (f+1)th
// receipt against the AM33(b) join. Logging only; a variable so tests can
// observe it.
//
// At most one line per sender per second: the timeout is not verified yet
// here, so a forged flood naming a member would otherwise write one line per
// message. An honest member sends one timeout per view.
var noteTimeoutReceived = func(view ViewNumber, sender ValidatorIndex, count int) {
	if ok, _ := engineRefusalLog.allow(fmt.Sprintf("timeout received/%d", sender), time.Second); !ok {
		return
	}
	log.Info("hotstuff: timeout received", "view", view, "sender", sender, "count", count,
		"tMs", time.Now().UnixMilli())
}

// joinTimeoutAtFPlusOne (AM33(b), profile 1): a member that holds f+1 valid
// Timeouts for its current view and has not timed out in it times out now
// (c += 1), however it entered the view -- a QC, a TC, or a TC embedded in
// a Timeout. At least one of the f+1 is honest, so the view is already
// failing for an honest member; waiting for the local timer only delays the
// TC. The f+1 are counted after the pending signatures are batch-verified,
// so forged timeouts cannot trigger it. Caller must hold e.mu.
func (e *ConsensusEngine) joinTimeoutAtFPlusOne(view ViewNumber, vs *ValidatorSet, msg []byte) error {
	if !e.profile1() || !e.isMember() || e.removed || e.timeoutCollector == nil {
		return nil
	}
	if e.roundState.Phase() == PhaseTimedOut || e.roundState.TimedOutInView(view) {
		return nil
	}
	threshold := int(vs.FaultTolerance()) + 1
	if e.timeoutCollector.TimeoutCount() < threshold {
		return nil
	}
	if e.timeoutCollector.VerifiedTimeoutCount(vs, msg) < threshold {
		return nil
	}
	// The (f+1)th Timeout was received in this same call: tMs is its
	// processing time and the join time.
	log.Warn("hotstuff: f+1 timeouts for the current view, timing out now (AM33(b))",
		"view", view, "threshold", threshold, "count", e.timeoutCollector.TimeoutCount(),
		"tMs", time.Now().UnixMilli())
	return e.sendTimeout(view, "fplus1")
}

// adoptTimeoutHighQC (AM38 item 1) raises the lock to the high QC of one
// received timeout whose sender signature and high QC have both been
// verified by the caller. Every timeout counts, not only the 2f+1 a TC
// aggregates: a QC that only some honest node holds (a hidden lock) would
// otherwise stay hidden from the next leader whenever its holder's timeout
// is not among those picked, and that leader's proposal would fail the
// holder's safety rule view after view. UpdateLockedQC is monotonic, so a
// lower QC never lowers the lock. The QC goes through adoptQC (AM48 1.2):
// at or below the view it is raised in place and the consecutive-timeout
// count is left alone (AM33); above the view the node enters qc.view + 1
// (a QC entry, c reset), so the lock never sits above the view. It reports
// whether the view moved.
//
// An in-place raise is not journalled here. Adopting a QC only narrows what
// this node will vote for; losing it in a crash restores the older, lower
// lock, which every honest node may hold anyway. Commit safety rests on the
// lock written with each commit vote (journalCommitVote writes the full
// in-memory lock), and the next snapshot persists the raised lock as usual
// (persistableLock). This matches the TC, NewView and SyncInfo adoptions.
// Caller must hold e.mu.
func (e *ConsensusEngine) adoptTimeoutHighQC(timeout *TimeoutMessage) (bool, error) {
	if e.certAddsNothing(&timeout.HighQC) {
		return false, nil
	}
	logf := log.Info
	if timeout.HighQC.View <= e.roundState.LockedQC().View {
		logf = log.Debug // the lock stays; a commit logs itself
	}
	logf("hotstuff: adopting a timeout's high QC (AM38)",
		"timeoutView", timeout.View, "sender", timeout.Sender,
		"oldLockView", e.roundState.LockedQC().View, "qcView", timeout.HighQC.View,
		"tMs", time.Now().UnixMilli())
	// Every caller verified the sender's signature first.
	return e.adoptQC(&timeout.HighQC, adoptSrc{name: "timeout", carrierView: timeout.View, carrierVerified: true})
}

// adoptEmbeddedQC verifies qc -- a certificate carried by a message this
// node does not otherwise act on (a late or unauthenticated carrier) -- in
// either signing domain, as every embedded QC, and adopts it into the lock
// (AM38 item 1, v1.3.1 G2). A QC authenticates itself, so the carrier need
// not. The BLS check runs only when qc can add something (certAddsNothing).
// Caller must hold e.mu.
func (e *ConsensusEngine) adoptEmbeddedQC(qc *QuorumCertificate, src adoptSrc) (bool, error) {
	if qc == nil || e.certAddsNothing(qc) || !certViewValid(qc.View) {
		return false, nil
	}
	if err := e.verifyEmbeddedQC(qc); err != nil {
		log.Debug("hotstuff: carried QC does not verify, not adopted", "source", src.name, "qcView", qc.View, "err", err)
		return false, nil
	}
	return e.adoptQC(qc, src)
}

// adoptPrepareDomainQC is adoptEmbeddedQC for a certificate that can only
// be a PrepareQC (a PrepareQC message, a proposal's piggybacked PrepareQC):
// it verifies in the vote domain only. Caller must hold e.mu.
func (e *ConsensusEngine) adoptPrepareDomainQC(qc *QuorumCertificate, src adoptSrc) (bool, error) {
	if qc == nil || qc.View <= e.roundState.LockedQC().View && !e.besideKnownCommit(qc) || !certViewValid(qc.View) {
		return false, nil
	}
	if err := e.verifyQCWithSet(qc, e.resolveQCValidatorSet(qc.View, len(qc.Signers))); err != nil {
		log.Debug("hotstuff: carried PrepareQC does not verify, not adopted", "source", src.name, "qcView", qc.View, "err", err)
		return false, nil
	}
	return e.adoptQC(qc, src)
}

// adoptLateMessageQC (v1.3.1 G2) adopts the certificates a message for a
// view this node has already left carries: a PrepareQC message's QC
// (bound to its envelope), a proposal's justify and piggybacked PrepareQC.
// Each is verified only when it can add something (certAddsNothing). Caller must hold e.mu.
func (e *ConsensusEngine) adoptLateMessageQC(msg *ConsensusMsg) error {
	switch msg.Type {
	case MsgPrepareQC:
		// The QC view and block must match the envelope (review M7). The
		// check is redundant for movement: a late carrier is for a view
		// below the node's, so adoptQC raises any QC of view <= V in place
		// whatever the binding, and a QC above V enters q+1 on its own
		// verification. It is kept because a PrepareQC message is defined
		// as the binding of its QC to its envelope (processPrepareQC
		// refuses a mismatch before anything else), and a carrier that
		// fails its own definition contributes as little as possible here.
		if pqc, ok := msg.Payload.(*PrepareQCMsg); ok && pqc != nil &&
			pqc.QC.View == pqc.View && pqc.QC.BlockHash == pqc.BlockHash {
			_, err := e.adoptPrepareDomainQC(&pqc.QC, adoptSrc{name: "late-prepareqc", carrierView: pqc.View})
			return err
		}
	case MsgProposal:
		if p, ok := msg.Payload.(*Proposal); ok && p != nil {
			if e.certAddsNothing(&p.JustifyQC) && (p.PrepareQC == nil ||
				p.PrepareQC.View <= e.roundState.LockedQC().View && !e.besideKnownCommit(p.PrepareQC)) {
				return nil // nothing to learn: no crypto
			}
			if err := e.verifySender(msg); err != nil {
				return err
			}
			if _, err := e.adoptEmbeddedQC(&p.JustifyQC, adoptSrc{name: "late-proposal-justify", carrierView: p.View}); err != nil {
				return err
			}
			_, err := e.adoptPrepareDomainQC(p.PrepareQC, adoptSrc{name: "late-proposal-prepareqc", carrierView: p.View})
			return err
		}
	}
	return nil
}

// dropHeldCommitQC discards the held two-phase CommitVote (E7a timeout or a
// view change) after adopting its PrepareQC, verified when it was held, into
// the lock (AM38 item 1, v1.3.1 G2(b)). Caller must hold e.mu.
func (e *ConsensusEngine) dropHeldCommitQC(reason string) {
	if e.pendingCommitQC == nil {
		return
	}
	// The held QC is of a view <= the current one: an in-place raise.
	_, _ = e.adoptQC(&e.pendingCommitQC.QC, adoptSrc{name: reason, carrierView: e.pendingCommitQC.View})
	e.pendingCommitQC = nil
}

// verifyTimeoutSignature checks one timeout's BLS signature against the
// sender's key in vs.
func (e *ConsensusEngine) verifyTimeoutSignature(vs *ValidatorSet, timeout *TimeoutMessage) bool {
	if vs == nil {
		return false
	}
	pk, err := vs.GetPublicKey(timeout.Sender)
	if err != nil {
		return false
	}
	return VerifyBLSSignature(timeout.Signature, pk, e.timeoutSigningMessage(timeout.View))
}

// VerifyTimeoutSignature checks a Timeout's BLS signature against the
// current validator set (on profile 1 the set never changes, AM5). The
// AM42 transport verifies it before any state change; the engine checks
// the HighQC and HighTC itself. Only the key and the signing message are
// read under e.mu; the pairing runs after unlocking, so requests from
// non-members cannot hold the engine lock for a pairing each (n42-52
// review C1).
func (e *ConsensusEngine) VerifyTimeoutSignature(timeout *TimeoutMessage) bool {
	if timeout == nil {
		return false
	}
	if known, err := e.verifySenderEarly(&ConsensusMsg{Type: MsgTimeout, Payload: timeout}); known {
		return err == nil // no e.mu at all, and remembered when good
	}
	pk, msg := e.timeoutVerifyInputs(timeout)
	if pk == nil {
		return false
	}
	return VerifyBLSSignature(timeout.Signature, pk, msg)
}

// timeoutVerifyInputs reads the sender's key and the signing message under
// e.mu (released by defer); nil key when the sender is unknown.
func (e *ConsensusEngine) timeoutVerifyInputs(timeout *TimeoutMessage) (bls.PublicKey, []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var pk bls.PublicKey
	if vs := e.validatorSet(); vs != nil {
		if k, err := vs.GetPublicKey(timeout.Sender); err == nil {
			pk = k
		}
	}
	return pk, e.timeoutSigningMessage(timeout.View)
}

// adoptLateTimeoutHighQC handles a timeout for a view this node has already
// left (AM38 item 1): it is not counted anywhere, but its high QC is adopted
// once the sender's signature (against the set of that view) and the QC
// verify. Only a QC that can add something costs any crypto. Caller must hold e.mu.
func (e *ConsensusEngine) adoptLateTimeoutHighQC(timeout *TimeoutMessage) error {
	if timeout == nil || e.certAddsNothing(&timeout.HighQC) {
		return nil
	}
	vs := e.p1Set
	if vs == nil {
		vs = e.validatorSetForView(timeout.View)
	}
	if !e.verifyTimeoutSignature(vs, timeout) {
		return &InvalidSignatureError{View: timeout.View, ValidatorIndex: timeout.Sender}
	}
	if err := e.verifyEmbeddedQC(&timeout.HighQC); err != nil {
		log.Debug("hotstuff: late timeout with an invalid high QC, not adopted",
			"timeoutView", timeout.View, "sender", timeout.Sender, "err", err)
		return nil
	}
	_, err := e.adoptTimeoutHighQC(timeout)
	return err
}

// formJoinCertLocked forms the JC of a weak-sync join to targetView from
// the verified future Timeouts held (e.futureTimeouts): the f + 1 senders
// at the highest views (ties by sender), whose lowest view is targetView,
// so JC.view = targetView - 1. f is the set's FaultTolerance(), the same f
// the join threshold uses (weakJoinThreshold), so the JC can never need
// more Timeouts than the join counted. On profile 1 that f is
// ⌊(n - 1)/3⌋ (checkProfile1FaultTolerance), the count DecodeJC requires.
// Caller must hold e.mu.
func (e *ConsensusEngine) formJoinCertLocked(targetView ViewNumber) (*JoinCertificate, error) {
	need := weakJoinThreshold(e.validatorSet())
	held := make([]*TimeoutMessage, 0, len(e.futureTimeouts))
	for _, observed := range e.futureTimeouts {
		held = append(held, observed)
	}
	if len(held) < need {
		return nil, fmt.Errorf("%d future timeouts, a JC needs %d", len(held), need)
	}
	sort.Slice(held, func(i, j int) bool {
		if held[i].View != held[j].View {
			return held[i].View > held[j].View
		}
		return held[i].Sender < held[j].Sender
	})
	jc, err := FormJC(held[:need])
	if err != nil {
		return nil, err
	}
	if jc.View()+1 != targetView {
		return nil, fmt.Errorf("JC of view %d does not enter view %d", jc.View(), targetView)
	}
	return jc, nil
}

// weakJoinThreshold is f + 1 distinct senders for a weak-sync join, f the
// set's FaultTolerance(). The join and its JC both use it.
func weakJoinThreshold(vs *ValidatorSet) int { return int(vs.FaultTolerance()) + 1 }

// handleFutureViewTimeout handles a timeout from a future view.
//
// A single raw future timeout is not enough to advance: one Byzantine
// validator could otherwise drag the fleet forward indefinitely (H2). A TC is
// the strong synchronizer and is adopted by processEmbeddedTC before this
// handler. There is also a necessary weak-synchronizer path for crash recovery:
// nodes can legitimately restart at scattered persisted views before any one
// view has a TC. Once f+1 distinct validators have sent valid future timeouts,
// at least one report is honest. We catch up to the (f+1)-th highest reported
// view within the bounded FutureViewWindow and broadcast our own timeout there.
// This target has f+1 reports at or above it, while the f Byzantine validators
// cannot either trigger the jump alone or use one extreme report to select an
// otherwise-unbacked target.
func (e *ConsensusEngine) handleFutureViewTimeout(currentView ViewNumber, timeout *TimeoutMessage) error {
	if timeout.View > currentView+FutureViewWindow {
		return nil
	}

	// Verify BLS signature so a forged timeout can't pollute anything downstream.
	// The check uses the current set: an honest future Timeout signed by a
	// set this node does not hold yet fails here, and its QC(V) then moves
	// no view (adoptSrc.carrierVerified; see entersOnEqual's TODO for the
	// epoch-boundary liveness test).
	pk, err := e.validatorSet().GetPublicKey(timeout.Sender)
	if err != nil {
		return err
	}
	msg := e.timeoutSigningMessage(timeout.View)
	if !VerifyBLSSignature(timeout.Signature, pk, msg) {
		return &InvalidSignatureError{View: timeout.View, ValidatorIndex: timeout.Sender}
	}

	// Its TC, if any, was already adopted by processEmbeddedTC upstream.
	if err := e.verifyEmbeddedQC(&timeout.HighQC); err != nil {
		return err
	}
	if e.futureTimeouts == nil {
		e.futureTimeouts = make(map[ValidatorIndex]*TimeoutMessage)
	}
	if previous := e.futureTimeouts[timeout.Sender]; previous == nil || timeout.View > previous.View ||
		timeout.View == previous.View && timeout.HighQC.View > previous.HighQC.View {
		e.futureTimeouts[timeout.Sender] = &TimeoutMessage{
			View:      timeout.View,
			HighQC:    timeout.HighQC.Clone(),
			Sender:    timeout.Sender,
			Signature: append([]byte(nil), timeout.Signature...),
		}
	}

	// AM38 item 1: signature and high QC both verified. AM48 1.2: a high QC
	// above the view enters qc.view + 1 (the Timeout, kept above, seeds
	// that view or a later join); the join below is then re-evaluated on
	// the next future Timeout.
	// TODO(AM48 B+): a prepare-domain QC of the current view stays in place
	// here until the B+ hold lands.
	if moved, err := e.adoptTimeoutHighQC(timeout); err != nil || moved {
		return err
	}

	threshold := weakJoinThreshold(e.validatorSet())
	views := make([]ViewNumber, 0, len(e.futureTimeouts))
	for sender, observed := range e.futureTimeouts {
		if observed.View <= currentView {
			delete(e.futureTimeouts, sender)
			continue
		}
		views = append(views, observed.View)
	}
	if len(views) < threshold {
		log.Debug("future-view timeout observed; waiting for f+1 distinct validators",
			"currentView", currentView, "timeoutView", timeout.View, "sender", timeout.Sender,
			"observed", len(views), "required", threshold)
		return nil
	}

	sort.Slice(views, func(i, j int) bool { return views[i] > views[j] })
	targetView := views[threshold-1]
	if targetView <= currentView {
		return nil
	}

	// Keep already-verified reports exactly at the selected target so they
	// can seed its collector after advanceToView clears old observations.
	var targetTimeouts []*TimeoutMessage
	for _, observed := range e.futureTimeouts {
		if observed.View == targetView {
			targetTimeouts = append(targetTimeouts, observed)
		}
	}

	// V14-1 (JC amendment): the join's certificate. The f + 1 Timeouts it
	// joins on (the top f + 1 senders, so min(view_i) = targetView) become a
	// JC of targetView - 1, held before the view is entered: advanceToView
	// journals the view entry with it, and the Timeout(targetView) record
	// below follows, both before anything signed in targetView is sent.
	// Outside profile 1 (V14-1 does not apply) a join without a JC goes on
	// as before.
	jc, err := e.formJoinCertLocked(targetView)
	switch {
	case err == nil:
		e.keepJoinCertLocked(jc)
	case e.profile1():
		log.Warn("hotstuff: weak-sync join refused, no join certificate", "targetView", targetView, "err", err)
		return nil
	default:
		log.Debug("hotstuff: weak-sync join without a join certificate", "targetView", targetView, "err", err)
	}

	log.Warn("f+1 future timeouts observed; advancing weak synchronizer",
		"currentView", currentView, "targetView", targetView,
		"observed", len(views), "required", threshold, "targetRank", threshold, "jc", jc != nil)
	if err := e.advanceToView(targetView); err != nil {
		return err
	}
	if e.roundState.CurrentView() != targetView || e.removed {
		return nil
	}
	// The entered view's seeds may already have timed this node out in it
	// (AM33(b), advanceToView); it then counts no second timeout.
	if e.roundState.TimedOutInView(targetView) {
		return nil
	}

	if e.silentLocked() || e.executionWithholdsLocked() {
		for _, observed := range targetTimeouts {
			if e.roundState.CurrentView() != targetView {
				return nil
			}
			if err := e.processTimeout(observed); err != nil {
				log.Debug("hotstuff: skipping unverifiable retained timeout seed", "targetView", targetView, "sender", observed.Sender, "err", err)
			}
		}
		if e.roundState.CurrentView() != targetView {
			return nil
		}
		return e.silentTimeoutLocked(targetView, timeoutCauseTimer)
	}

	// This is a timeout-driven catch-up, not a proposal view: enter timed-out
	// phase immediately and help the target view form its strong TC.
	e.roundState.Timeout()
	e.timeoutCollector = NewTimeoutCollector(targetView, e.validatorSet().Len())

	for _, observed := range targetTimeouts {
		// A retained report can fail re-verification if advanceToView crossed an
		// epoch boundary (the validator set changed, so the old-set signature no
		// longer verifies). That is not a reason to abort recovery: skip the
		// stale seed and still broadcast our own timeout below so the new-set TC
		// can form. Any other processTimeout outcome (added to collector, or it
		// formed a TC and moved the view) is handled by the view re-check.
		if err := e.processTimeout(observed); err != nil {
			log.Debug("hotstuff: skipping unverifiable retained timeout seed during recovery",
				"targetView", targetView, "sender", observed.Sender, "err", err)
			continue
		}
		if e.roundState.CurrentView() != targetView {
			return nil // the retained reports already formed a TC
		}
	}

	// E7a: this is a Timeout(targetView) too -- durable before it is sent,
	// and no vote in targetView afterwards.
	if e.pendingCommitQC != nil && e.pendingCommitQC.View <= targetView {
		e.dropHeldCommitQC("held-prepareqc-timeout")
	}
	if err := e.journalTimeout(targetView); err != nil {
		// Nothing is signed: the entry's anchored arm stands (AM46, ruling
		// on gap 2; AM46a's max(entry + timeout(c), anchor + m(c)), at most
		// entry + I + timeout(c)), and its expiry retries the Timeout.
		return err
	}
	// AM42 item 2 / AM46 item 2: the Timeout(targetView) is signed and sent
	// below, so from here the timer only paces its re-broadcasts, at
	// now + base_eff, never anchored (ruling on gap 2).
	e.rearmBase(targetView)
	e.fetchWithheldBlocksLocked()
	ownSignature, err := e.signLocked(e.timeoutSigningMessage(targetView))
	if err != nil {
		log.Error("hotstuff: not sending Timeout, the signature was refused", "view", targetView, "err", err)
		return nil
	}
	e.logOwnSignature("timeout", targetView, types.Hash{})
	ownTimeout := &TimeoutMessage{
		View:      targetView,
		HighQC:    e.roundState.LockedQC().Clone(),
		Sender:    e.myIndex,
		Signature: ownSignature.Marshal(),
		HighTC:    e.sendableTC(),
	}
	if err := e.emit(EngineOutput{
		Type: OutputBroadcast,
		Message: &ConsensusMsg{
			Type:    MsgTimeout,
			Payload: ownTimeout,
		},
	}); err != nil {
		return err
	}
	return e.processOwnTimeout(ownTimeout)
}

// processNewView processes a NewView message from the new leader.
func (e *ConsensusEngine) processNewView(nv *NewViewMsg) error {
	view := e.roundState.CurrentView()

	if nv.View == 0 {
		return nil
	}
	if nv.View <= view {
		return e.adoptLateNewViewQC(nv)
	}

	expectedLeader := e.LeaderForView(nv.View, e.validatorSet())
	if nv.Leader != expectedLeader {
		return &InvalidProposerError{View: nv.View, Expected: expectedLeader, Actual: nv.Leader}
	}

	// Verify leader's signature.
	pk, err := e.validatorSet().GetPublicKey(nv.Leader)
	if err != nil {
		return err
	}
	nvMsg := e.newViewSigningMessage(nv.View)
	if !VerifyBLSSignature(nv.Signature, pk, nvMsg) {
		return &InvalidSignatureError{View: nv.View, ValidatorIndex: nv.Leader}
	}

	if !certViewValid(nv.TimeoutCert.View) {
		return &InvalidTCError{View: nv.TimeoutCert.View, Reason: errCertViewOverflow}
	}

	// The TC must be for the view this NewView succeeds: nv.view - 1, or,
	// under rotate-on-timeout, the view whose successor is nv.view
	// (ViewAfterTimeout).
	if e.viewAfterTC(nv.TimeoutCert.View) != nv.View {
		return &InvalidTCError{
			View:   nv.TimeoutCert.View,
			Reason: "TC view does not precede the NewView view",
		}
	}
	if err := e.verifyTCWithSet(&nv.TimeoutCert, e.resolveQCValidatorSet(nv.TimeoutCert.View, len(nv.TimeoutCert.Signers))); err != nil {
		return err
	}

	// Verify TC's high_qc.
	if err := e.verifyEmbeddedQC(&nv.TimeoutCert.HighQC); err != nil {
		return err
	}

	log.Info("received NewView, advancing", "oldView", view, "newView", nv.View,
		"tcView", nv.TimeoutCert.View, "highQCView", nv.TimeoutCert.HighQC.View)

	tc := nv.TimeoutCert
	_, err = e.adoptQC(&tc.HighQC, adoptSrc{name: "newview", carrierView: nv.View, tc: &tc, countTC: true})
	return err
}

// processDecide processes a Decide message from the leader.
func (e *ConsensusEngine) processDecide(decide *Decide) error {
	currentView := e.roundState.CurrentView()

	if decide.View < currentView {
		// AM50 3a, design lesson 3: a Decide for the block of a lock kept
		// unverified at restore always arrives stale (the restart entered
		// L.view + 1); the re-check still fires on it.
		if e.lockMark.isSet() && decide.BlockHash == e.lockMark.hash ||
			e.commitMark.isSet() && decide.BlockHash == e.commitMark.hash {
			e.recheckRestoreMarksLocked()
			if e.restoreHalt != nil {
				return e.restoreHalt
			}
		}
		return e.adoptLateDecideQC(decide)
	}

	quorumSize := e.validatorSet().QuorumSize()
	if decide.CommitQC.SignerCount() < quorumSize {
		return &InsufficientVotesError{
			View: decide.View,
			Have: decide.CommitQC.SignerCount(),
			Need: quorumSize,
		}
	}

	if decide.CommitQC.View != decide.View {
		return &ViewMismatchError{Current: decide.View, Received: decide.CommitQC.View}
	}

	if decide.CommitQC.BlockHash != decide.BlockHash {
		return &BlockHashMismatchError{Expected: decide.BlockHash, Got: decide.CommitQC.BlockHash}
	}

	// Verify CommitQC aggregate BLS signature.
	if err := e.verifyCommitQCWithSet(&decide.CommitQC, e.resolveQCValidatorSet(decide.CommitQC.View, len(decide.CommitQC.Signers))); err != nil {
		return err
	}

	if decide.View > currentView+SyncGapThreshold {
		log.Warn("large view gap detected, requesting state sync",
			"currentView", currentView, "decideView", decide.View)
		if err := e.emit(EngineOutput{
			Type:       OutputSyncRequired,
			LocalView:  currentView,
			TargetView: decide.View,
		}); err != nil {
			return err
		}
	}

	log.Info("received Decide, committing block", "view", decide.View, "blockHash", decide.BlockHash)

	// AM48 1.2: CommitQC(decide.View) enters decide.View + 1 (a commit-domain
	// QC of the current view casts no CommitVote). The commit is reported
	// only once that entry is journalled (F8).
	_, err := e.adoptQC(&decide.CommitQC, adoptSrc{name: "decide", carrierView: decide.View, decide: true,
		onEntered: func() error {
			now := time.Now()
			e.viewTiming.CommitQCFormed = &now
			err := e.emit(EngineOutput{
				Type: OutputBlockCommitted,
				View: decide.View,
				Hash: decide.BlockHash,
				QC:   &decide.CommitQC,
			})
			if err == nil {
				e.noteCommitted(&decide.CommitQC)
			}
			return err
		}})
	return err
}

// adoptLateDecideQC (AM38 item 1, v1.3.1 G2(c)) adopts the CommitQC of a
// Decide for a view this node has already left when it is above the lock. On
// profile 1 it also commits its block (commitByQC).
// The certificate is checked exactly as processDecide checks a current one
// (quorum size, view and block binding, commit-domain aggregate) before it
// touches the lock; no vote is cast here. Caller must hold e.mu.
func (e *ConsensusEngine) adoptLateDecideQC(decide *Decide) error {
	qc := &decide.CommitQC
	last := e.roundState.LastCommittedQC()
	if qc.View <= e.roundState.LockedQC().View && (!e.profile1() || qc.View == last.View && qc.BlockHash == last.BlockHash) {
		return nil
	}
	if qc.View != decide.View || qc.BlockHash != decide.BlockHash ||
		qc.SignerCount() < e.validatorSet().QuorumSize() {
		return nil
	}
	if err := e.verifyCommitQCWithSet(qc, e.resolveQCValidatorSet(qc.View, len(qc.Signers))); err != nil {
		log.Debug("hotstuff: late Decide with an invalid CommitQC, not adopted", "view", decide.View, "err", err)
		return nil
	}
	_, err := e.adoptQC(qc, adoptSrc{name: "late-decide", carrierView: decide.View})
	return err
}

// adoptLateNewViewQC (AM38 item 1, v1.3.1 G2(d)) adopts the TC high QC of a
// NewView for a view this node has already reached or left when it is above
// the lock, once the QC verifies (in either signing domain, as every
// embedded QC). Caller must hold e.mu.
func (e *ConsensusEngine) adoptLateNewViewQC(nv *NewViewMsg) error {
	if e.certAddsNothing(&nv.TimeoutCert.HighQC) {
		return nil
	}
	if err := e.verifySender(&ConsensusMsg{Type: MsgNewView, Payload: nv}); err != nil {
		return err
	}
	_, err := e.adoptEmbeddedQC(&nv.TimeoutCert.HighQC, adoptSrc{name: "late-newview", carrierView: nv.View})
	return err
}

// tryFormTCAndAdvance builds a TC from the current timeout_collector and broadcasts NewView.
func (e *ConsensusEngine) tryFormTCAndAdvance(currentView, nextView ViewNumber) error {
	if e.timeoutCollector == nil {
		return nil
	}

	e.raiseOwnTimeout(currentView)
	build := e.timeoutCollector.BuildTCWithMessages
	if e.profile1() {
		// AM19: every counted timeout's high QC verifies; no genesis fallback.
		build = e.timeoutCollector.BuildTCWithMessagesStrict
	}
	tc, err := build(
		e.validatorSet(),
		e.timeoutSigningMessage(currentView),
		e.verifyQCAnyDomain,
	)
	if err != nil {
		var short *InsufficientVotesError
		if errors.As(err, &short) {
			// The batch check dropped invalid timeouts and the valid ones
			// are below quorum: keep collecting.
			log.Debug("TC not formed yet: valid timeouts below quorum",
				"view", currentView, "have", short.Have, "need", short.Need)
			return nil
		}
		return err
	}

	// Only the legitimate next-view leader announces the NewView; every other
	// node advances LOCALLY on its own quorum and the TC travels via the
	// SyncInfo piggyback (HighTC on subsequent votes/timeouts). View
	// progression must never depend on the next leader being alive: with the
	// mesh at exactly quorum size and the next leader among the dead, the old
	// leader-only rule left every survivor holding a complete TC it was not
	// allowed to act on — the whole network spun on a single view
	// re-broadcasting timeouts forever (observed live: 5/7 nodes wedged on
	// view 5408, +0 blocks in 4 minutes, timeout counters climbing).
	isNewLeader := e.LeaderForView(nextView, e.validatorSet()) == e.myIndex
	if isNewLeader {
		log.Info("TC formed, I am the new leader", "view", currentView, "nextView", nextView, "highQCView", tc.HighQC.View)
	} else {
		log.Info("TC formed locally, advancing without the next leader",
			"view", currentView, "nextView", nextView, "highQCView", tc.HighQC.View)
	}

	// AM38 item 9, v1.3.1 G5: the NewView announces this node acting in
	// nextView, so it leaves only after advanceToView journalled the view
	// entry. A failed entry journal sends no NewView (the TC still travels
	// as SyncInfo on later votes and timeouts).
	sendNewView := func() error {
		if !isNewLeader || e.removed {
			return nil
		}
		if !e.viewEntryDurable(nextView) {
			log.Warn("hotstuff: NOT SENDING NEWVIEW — the view entry could not be journalled (AM38 item 9)",
				"view", nextView)
			return nil
		}
		nvSig, err := e.signLocked(e.newViewSigningMessage(nextView))
		if errors.Is(err, errAbstaining) || errors.Is(err, errExecutionWithholds) {
			return nil
		}
		if err != nil {
			log.Error("hotstuff: not sending NewView, the signature was refused", "view", nextView, "err", err)
			return nil
		}
		e.logOwnSignature("new_view", nextView, types.Hash{})
		newView := &NewViewMsg{
			View:        nextView,
			TimeoutCert: *tc,
			Leader:      e.myIndex,
			Signature:   nvSig.Marshal(),
		}
		return e.emit(EngineOutput{
			Type: OutputBroadcast,
			Message: &ConsensusMsg{
				Type:    MsgNewView,
				Payload: newView,
			},
		})
	}
	_, err = e.adoptQC(&tc.HighQC, adoptSrc{name: "tc-formed", carrierView: currentView, tc: tc, countTC: true,
		afterAdvance: sendNewView})
	return err
}

// countTCAdvance bumps n42_tc_formed_total once per TC view: a TC formed
// locally or accepted via NewView that advances the view.
func (e *ConsensusEngine) countTCAdvance(tcView ViewNumber) {
	if e.tcCounted && e.tcCountedView >= tcView {
		return
	}
	e.tcCounted, e.tcCountedView = true, tcView
	metricN42TCFormed.Inc()
}

// OnCaughtUp is AM42 item 1: this node left catch-up for live operation. For
// its current view v, in this order: (a) the view timer is reset to the base
// timeout; (b) a pending or standing proposal for v is evaluated under the
// vote rules, E7a and the AM43 floor (the ordinary vote paths, which carry
// those gates), and voted on if allowed; (c) only if no vote was cast,
// Timeout(v) is broadcast at once. A node that already sent Timeout(v) during
// the pull cannot vote in v: it re-sends its Timeout and waits for TC(v).
// Repeated calls in the same view do nothing (the hook is edge-triggered, but
// two sync paths may both report the same exit).
func (e *ConsensusEngine) OnCaughtUp() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.eventsStarted = true
	if !e.isMember() {
		return nil
	}
	view := e.roundState.CurrentView()
	if e.caughtUpView == view {
		return nil
	}
	e.caughtUpView = view
	_, err := e.announceViewLocked(view, timeoutCauseCatchup)
	return err
}

// announceViewLocked is AM42 item 1 (a)-(c) for the current view: it re-arms
// the view timer at the base timeout, re-sends the Timeout of a view this
// node already timed out in, votes on a standing proposal if it may, and
// only if it cast no vote broadcasts Timeout(view). It reports whether a
// Timeout was sent. Caller must hold e.mu.
func (e *ConsensusEngine) announceViewLocked(view ViewNumber, cause string) (bool, error) {
	e.rearmBase(view) // (a)
	if e.roundState.TimedOutInView(view) {
		log.Info("hotstuff: entered a view this node already timed out in; re-sending its Timeout (AM42)",
			"view", view, "cause", cause)
		return true, e.sendTimeout(view, cause)
	}
	if e.roundState.HasVotedInView(view) {
		log.Info("hotstuff: already voted in this view; no Timeout (AM42)", "view", view, "cause", cause)
		return false, nil
	}
	// Two-phase mode (AM48 5a): a CommitVote cast in view without a Round-1
	// vote there (the journal holds lcvv = view and lvv < view) leaves the
	// standing Round-1 vote refused. The node has voted in view all the
	// same, so it sends no Timeout, as after a Round-1 vote; the view timer
	// armed above still runs and times the view out as usual.
	if e.roundState.HasCommitVotedInView(view) {
		log.Info("hotstuff: already commit-voted in this view; no Timeout (AM42)", "view", view, "cause", cause)
		return false, nil
	}
	voted, err := e.tryStandingVote(view) // (b)
	if err != nil || voted {
		log.Info("hotstuff: voted on the standing proposal (AM42)", "view", view, "cause", cause, "err", err)
		return false, err
	}
	log.Info("hotstuff: no vote possible; announcing the view with a Timeout (AM42)", "view", view, "cause", cause)
	return true, e.sendTimeout(view, cause) // (c)
}

// AnnounceStartView is AM42 item 1 for a node that started with a stored
// view: once its first peer is up, it acts as on leaving catch-up, so a
// fleet that moved on while it was down answers its Timeout (and the R3(a)
// asks it opens) at once instead of after its first view timer (mxup VIEW
// 3136: the restarted leader of the next tenure missed TC(3129) and lost the
// tenure). It does nothing once the node has left view, or acted in it
// through OnCaughtUp. It is AnnounceStartViewWith with no block held: the
// leader of its start view bound to nothing there announces the view by its
// proposal, and one bound to a block there (profile 1) sends Timeout(view).
// It reports whether a Timeout was sent; a caller that gets false opens
// R3(a) itself.
//
// Test-only: no production code calls it, and none may. With no block held,
// a restarted leader bound to a block it could still re-propose would time
// its view out instead. Production goes through Service.announceStartView,
// which reads the bound block and calls AnnounceStartViewWith.
func (e *ConsensusEngine) AnnounceStartView(view ViewNumber) (bool, error) {
	sent, _, err := e.AnnounceStartViewWith(view, nil)
	return sent, err
}

// TimeoutViewNow sends Timeout(view) at once if view is still the current
// view and this node has not timed out in it yet (AM42: a leader that is
// behind gives up on its view instead of sitting it out).
func (e *ConsensusEngine) TimeoutViewNow(view ViewNumber) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.eventsStarted = true
	if !e.isMember() || e.roundState.CurrentView() != view || e.roundState.TimedOutInView(view) ||
		e.roundState.Phase() == PhaseTimedOut {
		return nil
	}
	log.Warn("hotstuff: leader behind, timing out its view now (AM42)", "view", view)
	return e.sendTimeout(view, timeoutCauseAnnounce)
}

// tryStandingVote casts the Round-1 vote for view's pending proposal through
// the ordinary vote paths, if one of them allows it now. Caller must hold e.mu.
func (e *ConsensusEngine) tryStandingVote(view ViewNumber) (bool, error) {
	if voted, err := e.tryHeaderVote(view); voted || err != nil {
		return voted, err
	}
	if voted, err := e.tryDeferredVote(view); voted || err != nil {
		return voted, err
	}
	pending, ok := e.pendingProposals[view]
	if !ok || e.profile1() || !e.importedBlocks[pending] || e.roundState.HasVotedInView(view) {
		return false, nil
	}
	// Import-gated voting (not profile 1), as onBlockImported casts it.
	if !e.extendsJustify(view, pending) || !e.deferredVoteSafe(view) || e.voteRefusedAfterTimeout(view, "prepare") {
		return false, nil
	}
	if err := e.journalPrepareVote(view, pending); err != nil {
		return false, voteOrderAbstain(err)
	}
	return true, e.sendVote(view, pending)
}
