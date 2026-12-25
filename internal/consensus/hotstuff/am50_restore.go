// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM48 1.5b restart repair, with AM50 (restore of a lock that cannot be
// checked) and AM50-1c (FAIL only on authoritative inputs).
//
// Rulings: AM48 FINAL (sha256 13651b86...8a86), AM50 FINAL (a5fa0323...f816),
// AM50-1b FINAL (c905a263...625f, not applicable to gov5: the commit domain
// signs a zero changes hash, interop_v4.go, so the signed bytes of every QC
// can always be rebuilt and case 2 of AM50 item 1 cannot arise), AM50-1c
// FINAL (d97cc5d8...e309).
//
// At a restart the node enters
//
//	max(V, lvv, lcvv, tv, L.view+1 if L.view > V, C.view+1 if C.view > V and C verifies)
//
// where V is the persisted view, which in gov5 is also the journalled entry
// view (the record that enters w is written with the view entry, before
// anything is signed in w). A lock L or committed QC C above V is checked
// against the validator set of its view, and only against a set known
// EXACTLY (ExactValidatorSetForView): fixed, staged, or derived from a held
// committed change, never carried forward. The outcomes:
//
//   - verified: L (or C) sets the view, c resets (AM48 1.6);
//   - L cannot be checked (set not exact): AM50. L sets the view, stays the
//     lock for the vote rule, and is marked "unverified at restore" in the
//     same record. A marked lock is never a proposal justify and never used
//     as verified by adoption or gossip; the node's own Timeout may carry it.
//     It is re-checked whenever its set may have become exact (every event,
//     every signature, a stale Decide for its block included);
//   - L checked against an exact set and FAILS (a bitmap that does not fit the
//     set, a bad signature): the start is refused. A marked L that fails a
//     later check latches the engine: nothing is signed again, a durable
//     marker refuses the next start, an ERROR is logged;
//   - C cannot be checked: AM50 7a. C does not set the view and is marked
//     like L;
//   - C checked and FAILS: 1.5b allows a refused start or a start without C.
//     Here the start goes on with an ERROR: C does not set the view, is not
//     installed and is kept out of production, and every vote watermark holds.
//
// Profile 1 never takes the AM50 path (fixed membership: every lookup is
// exact). A profile-1 node that restores any mark refuses to start.

package hotstuff

import (
	"bytes"
	"errors"
	"fmt"

	prometheus "github.com/n42blockchain/N42/common/metrics"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/log"
)

var (
	// metricAM50Marked counts QCs marked unverified at restore (AM50 item 5).
	metricAM50Marked = prometheus.GetOrCreateCounter("hotstuff_am50_unverified_restore_total", false)
	// metricAM50Reverified counts marks cleared by a later verified check.
	metricAM50Reverified = prometheus.GetOrCreateCounter("hotstuff_am50_reverified_total", false)
	// metricAM50CheckFailed counts authoritative checks of a lock that failed
	// (start refused or engine latched).
	metricAM50CheckFailed = prometheus.GetOrCreateCounter("hotstuff_am50_check_failed_total", false)
	// metricAM48Repaired counts restarts whose view a verified L or C set.
	metricAM48Repaired = prometheus.GetOrCreateCounter("hotstuff_am48_restart_repairs_total", false)
	// metricAM48CommitFallback counts a C above the view that failed its
	// check and fell back to the persisted view (1.5b).
	metricAM48CommitFallback = prometheus.GetOrCreateCounter("hotstuff_am48_committed_qc_fallback_total", false)
	// metricFailedCommitReplaced counts failed committed QCs replaced in the
	// record merge by a different certificate at the same view (review R3-2).
	metricFailedCommitReplaced = prometheus.GetOrCreateCounter("hotstuff_failed_commit_replaced_same_view_total", false)
	// metricCommittedQCUnchecked counts committed QCs left unverified at
	// restart (C at or below the view) or in the vote store merge because
	// their validator set is not known exactly (docs/OPEN_ISSUES.md).
	metricCommittedQCUnchecked = prometheus.GetOrCreateCounter("hotstuff_committed_qc_unchecked_total", false)
	// metricLockRaisedToCommitted counts restarts whose persisted lock was
	// below the verified committed QC and was raised to it (review R3).
	metricLockRaisedToCommitted = prometheus.GetOrCreateCounter("hotstuff_restart_lock_raised_to_committed_total", false)
	// metricLockReplacedSameView counts restarts whose persisted lock had
	// the view of the verified committed QC but named another block, and
	// was replaced by it (C+E follow-up ruling (b)).
	metricLockReplacedSameView = prometheus.GetOrCreateCounter("hotstuff_restart_lock_replaced_same_view_total", false)
	// metricRestoreSignRefused counts signatures refused by the latch.
	metricRestoreSignRefused = prometheus.GetOrCreateCounter("hotstuff_am50_signing_refused_total", false)
)

var (
	// ErrRestoreLockFailed: a persisted lock checked against its exact
	// validator set does not verify (AM48 1.5b refusal, AM50 item 6 as
	// amended by 1c). The start is refused.
	ErrRestoreLockFailed = errors.New("hotstuff: persisted lock fails its check against its exact validator set (AM48 1.5b)")
	// ErrRestoreLatched: a lock kept unverified at restore failed a later
	// authoritative check; the engine signs nothing again (AM50 item 3).
	ErrRestoreLatched = errors.New("hotstuff: a lock kept unverified at restore failed its authoritative re-check (AM50)")
	// ErrProfile1UnverifiedMark: a profile-1 node restored an AM50 mark,
	// which no profile-1 node writes (AM50 item 7).
	ErrProfile1UnverifiedMark = errors.New("hotstuff: profile 1 restored an AM50 unverified-at-restore mark")
)

// restoreMark is an AM50 "unverified at restore" mark: the view and block
// hash of the QC it names. failed (committed QC only) marks a C that was
// checked against its exact set and failed: it is never re-checked and never
// persisted.
type restoreMark struct {
	view   ViewNumber
	hash   types.Hash
	failed bool
	// sig is the marked certificate's aggregate signature. A failed
	// commit mark rides every snapshot with it, so the record merge
	// condemns that exact certificate only (review R3-1).
	sig []byte
}

func (m restoreMark) isSet() bool { return m.view != 0 }

func (m restoreMark) names(qc *QuorumCertificate) bool {
	return restoreMarkNames(m.view, m.hash, qc)
}

func markOf(qc *QuorumCertificate) restoreMark {
	return restoreMark{view: qc.View, hash: qc.BlockHash, sig: bytes.Clone(qc.AggregateSignature)}
}

// exactSetForViewLocked is the validator set of view when this node knows
// it exactly (AM50-1c (i)): the genesis set on profile 1, otherwise
// EpochManager.ExactValidatorSetForView. Caller must hold e.mu.
func (e *ConsensusEngine) exactSetForViewLocked(view ViewNumber) (*ValidatorSet, bool) {
	if e.p1Set != nil {
		return e.p1Set, true
	}
	return e.epochManager.ExactValidatorSetForView(uint64(view))
}

// verifyRestoreQCLocked checks qc against vs, which the caller looked up
// exactly, in either signing domain (a lock may be a Round-1 QC; a
// committed QC goes through verifyRestoreCommittedQCLocked). It never
// consults the certificate cache (AM50 1a): neither a cached success nor a
// cached failure stands in for the pairing. A bitmap that does not fit vs fails. Caller must hold
// e.mu.
func (e *ConsensusEngine) verifyRestoreQCLocked(qc *QuorumCertificate, vs *ValidatorSet) error {
	if err := e.profile1CertError(qc.View, len(qc.Signers)); err != nil {
		return err
	}
	if _, err := checkQCAggregate(qc, vs, e.voteSigningMessage(qc.View, qc.BlockHash), "QC"); err == nil {
		return nil
	}
	_, err := checkQCAggregate(qc, vs, e.commitSigningMessage(qc.View, qc.BlockHash), "CommitQC")
	return err
}

// verifyRestoreCommittedQCLocked checks a committed QC ("C") against vs in
// the commit signing domain only. Every runtime writer of LastCommittedQC
// stores a commit-domain certificate (tryFormCommitQC, the Decide path); a
// Round-1/Prepare QC certifies no commit, so one found in the committed-QC
// field of a record (damaged or foreign) must not pass as C: it would raise
// or replace the lock, and seed the committed head, with a block that may
// not be committed. Caller must hold e.mu.
func (e *ConsensusEngine) verifyRestoreCommittedQCLocked(qc *QuorumCertificate, vs *ValidatorSet) error {
	if err := e.profile1CertError(qc.View, len(qc.Signers)); err != nil {
		return err
	}
	_, err := checkQCAggregate(qc, vs, e.commitSigningMessage(qc.View, qc.BlockHash), "CommitQC")
	return err
}

// committedQCMergeCheck is the record merge's committed-QC check (review
// finding E): the restart check of planRestartLocked, against the exact set
// for the QC's view, under the engine lock. A QC whose set is not known
// exactly is not checked. Callers inside a database transaction may use it
// only before the engine runs (openVoteStore), so the lock is never held by
// a goroutine waiting for that transaction.
func (e *ConsensusEngine) committedQCMergeCheck(qc *QuorumCertificate) (ok, checked bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	vs, exact := e.exactSetForViewLocked(qc.View)
	if !exact {
		noteCommittedQCUnchecked("vote-store-merge", qc)
		return false, false
	}
	return e.verifyRestoreCommittedQCLocked(qc, vs) == nil, true
}

// noteCommittedQCUnchecked logs (WARN + counter) a committed QC that is not
// verified because the validator set of its view is not known exactly
// (epoch >= 1 without a held set change). where names the check skipped.
func noteCommittedQCUnchecked(where string, qc *QuorumCertificate) {
	metricCommittedQCUnchecked.Inc()
	log.Warn("hotstuff: committed QC NOT verified: its validator set is not known exactly",
		"check", where, "committedView", qc.View, "block", qc.BlockHash, "reason", "set-not-exact")
}

// restartPlan is the outcome of the 1.5b restore: the restart view, whether
// L or C set it (c resets), and the marks.
type restartPlan struct {
	view          ViewNumber
	resetTimeouts bool
	source        string
	lockMark      restoreMark
	commitMark    restoreMark
	// lockRechecked: a mark persisted with L was checked and cleared.
	lockRechecked bool
	// lockFromCommitted: C verified and is above L, or at L's view for
	// another block, so the lock is set to C (the restart form of
	// RoundState.Commit raising the lock).
	lockFromCommitted bool
	// committedVerified: C verified against its exact set. Its block is a
	// floor under the chain's committed-head marker for the vote rule
	// (committed_head_rule.go, condition 7).
	committedVerified bool
}

// PlanRestart is planRestartLocked under the engine lock.
func (e *ConsensusEngine) PlanRestart(st *ConsensusState) (restartPlan, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.planRestartLocked(st)
}

// planRestartLocked classifies the persisted lock and committed QC of st
// and computes the restart view (AM48 5b / 1.5b, AM50 items 1-2, 6, 7a).
// It changes nothing; the caller journals the result before applying it.
// Must run before the engine processes events, after the epoch state was
// restored. Caller must hold e.mu.
func (e *ConsensusEngine) planRestartLocked(st *ConsensusState) (restartPlan, error) {
	v := st.View
	plan := restartPlan{view: max(v, st.LastVotedView, st.LastCommitVotedView, st.HighestTimeoutView), source: "persisted"}
	if plan.view > v {
		plan.source = "watermark"
	}
	if e.profile1() && (st.UnverifiedLockView != 0 || st.UnverifiedCommitView != 0) {
		return plan, fmt.Errorf("%w: lock mark view %d, committed mark view %d",
			ErrProfile1UnverifiedMark, st.UnverifiedLockView, st.UnverifiedCommitView)
	}

	lock := &st.LockedQC
	lockMarked := restoreMarkNames(st.UnverifiedLockView, st.UnverifiedLockHash, lock)
	if lock.View > v || lockMarked {
		if vs, exact := e.exactSetForViewLocked(lock.View); !exact {
			plan.lockMark = markOf(lock)
			metricAM50Marked.Inc()
			log.Warn("hotstuff: AM50 lock kept UNVERIFIED at restore: its validator set is not known exactly; "+
				"it binds the vote rule, is never a proposal justify, and is re-checked when its set becomes known",
				"lockView", lock.View, "block", lock.BlockHash, "persistedView", v, "persistedMark", lockMarked,
				"reason", "am50-set-not-exact")
		} else if err := e.verifyRestoreQCLocked(lock, vs); err != nil {
			metricAM50CheckFailed.Inc()
			return plan, fmt.Errorf("%w: lock view %d block %x, persisted view %d, persisted mark %v: %v",
				ErrRestoreLockFailed, lock.View, lock.BlockHash, v, lockMarked, err)
		} else if lockMarked {
			plan.lockRechecked = true
			metricAM50Reverified.Inc()
			log.Info("hotstuff: AM50 lock marked at an earlier restart re-verified, mark cleared",
				"lockView", lock.View, "block", lock.BlockHash)
		}
		if lock.View > v && lock.View+1 > plan.view {
			plan.view, plan.resetTimeouts, plan.source = lock.View+1, true, "lock"
		}
	}

	committed := &st.LastCommittedQC
	verifiedC := false
	commitMarked := restoreMarkNames(st.UnverifiedCommitView, st.UnverifiedCommitHash, committed)
	if restoreMarkNames(st.FailedCommitView, st.FailedCommitHash, committed) {
		// Review F3: failed at an earlier start or at runtime. Never
		// installed again, whatever the view; no re-check.
		plan.commitMark = markOf(committed)
		plan.commitMark.failed = true
		metricAM48CommitFallback.Inc()
		log.Error("hotstuff: AM48 1.5b committed QC that FAILED its check earlier is not installed",
			"committedView", committed.View, "block", committed.BlockHash, "persistedView", v)
	} else if committed.View > v || commitMarked {
		if vs, exact := e.exactSetForViewLocked(committed.View); !exact {
			plan.commitMark = markOf(committed)
			metricAM50Marked.Inc()
			log.Warn("hotstuff: AM50 7a committed QC kept UNVERIFIED at restore: its validator set is not known exactly; "+
				"it does not set the restart view and is kept out of production and gossip until verified",
				"committedView", committed.View, "block", committed.BlockHash, "persistedView", v,
				"persistedMark", commitMarked, "reason", "am50-set-not-exact")
		} else if err := e.verifyRestoreCommittedQCLocked(committed, vs); err != nil {
			// AM48 1.5b: the start goes on without C, on the persisted view
			// for this term. The failed C is not installed (recoverState,
			// review F3).
			plan.commitMark = markOf(committed)
			plan.commitMark.failed = true
			metricAM48CommitFallback.Inc()
			log.Error("hotstuff: AM48 1.5b committed QC above the view FAILS its check: starting without it on "+
				"the persisted view for this term, C is kept out of production", "committedView", committed.View, "block", committed.BlockHash,
				"persistedView", v, "err", err)
		} else {
			verifiedC = true
			if committed.View > v && committed.View+1 > plan.view {
				plan.view, plan.resetTimeouts, plan.source = committed.View+1, true, "committed"
			}
		}
	} else if committed.View != 0 {
		// Review finding C: a C at or below the view (every C the message
		// flow writes) is checked too when its set is known exactly, and a
		// failure takes the failed-C path above. A C whose set is not
		// known exactly is installed unchecked and unmarked as before: a
		// mark here would refuse production at every restart in a later
		// epoch.
		if vs, exact := e.exactSetForViewLocked(committed.View); !exact {
			noteCommittedQCUnchecked("restart", committed)
		} else if err := e.verifyRestoreCommittedQCLocked(committed, vs); err != nil {
			plan.commitMark = markOf(committed)
			plan.commitMark.failed = true
			metricAM48CommitFallback.Inc()
			log.Error("hotstuff: AM48 1.5b committed QC at or below the view FAILS its check; "+
				"it is not installed and is kept out of production", "committedView", committed.View,
				"block", committed.BlockHash, "persistedView", v, "err", err)
		} else {
			verifiedC = true
		}
	}
	plan.committedVerified = verifiedC
	if verifiedC {
		source := "restart record, at or below the persisted view"
		if committed.View > v {
			source = "restart record, above the persisted view"
		}
		// Committed-head port review (2): the verified C and the
		// committed-head marker are both commit evidence; on different
		// chains the start is refused.
		if err := e.checkRestartCommittedAgainstMarkerLocked(committed, source); err != nil {
			return plan, err
		}
	}
	if verifiedC && committed.View > lock.View {
		// Review R3 (lock guard review, 2026-12-14): a lock below this
		// node's own verified committed QC is outside the protocol
		// (Commit and Decide raise the lock to the CommitQC, so an honest
		// record has L >= C). Restoring it would let the view-only vote
		// rule accept a sibling of the committed block, so the lock is
		// raised to C. A C that failed, or whose set is not known
		// exactly, raises nothing. The old lock's AM50 mark goes with it.
		plan.lockFromCommitted = true
		plan.lockMark = restoreMark{}
		metricLockRaisedToCommitted.Inc()
		log.Warn("hotstuff: persisted lock below the verified committed QC; lock raised to the committed QC",
			"lockView", lock.View, "lockBlock", lock.BlockHash, "committedView", committed.View,
			"committedBlock", committed.BlockHash, "persistedView", v)
	} else if verifiedC && committed.View == lock.View && committed.BlockHash != lock.BlockHash {
		// C+E follow-up ruling (b): the lock and the verified committed QC
		// share a view but name different blocks. Only one block of a view
		// can be committed without more than f equivocating signers, and
		// C, verified in the commit signing domain only
		// (verifyRestoreCommittedQCLocked; a Round-1/Prepare QC in the
		// committed-QC field fails as C), is that evidence, so it wins: the
		// lock is replaced by C, journalled like the raise (the record merge keeps
		// a lock that is the record's own committed QC, persistence.go).
		plan.lockFromCommitted = true
		plan.lockMark = restoreMark{}
		metricLockReplacedSameView.Inc()
		log.Error("hotstuff: persisted lock and the verified committed QC name different blocks at one view; "+
			"lock replaced by the committed QC", "view", committed.View, "lockBlock", lock.BlockHash,
			"committedBlock", committed.BlockHash, "persistedView", v)
	}
	if e.profile1() && (plan.lockMark.isSet() || plan.commitMark.isSet() && !plan.commitMark.failed) {
		// Unreachable: fixed membership makes every lookup exact.
		return plan, fmt.Errorf("%w: profile 1 took the AM50 path", ErrProfile1UnverifiedMark)
	}
	if plan.resetTimeouts {
		metricAM48Repaired.Inc()
	}
	return plan, nil
}

// applyRestartPlanLocked installs the plan's marks once RestoreState put
// the lock and committed QC in place. A mark that names neither is dropped.
// Caller must hold e.mu.
func (e *ConsensusEngine) applyRestartPlanLocked(plan restartPlan) {
	e.lockMark, e.commitMark = restoreMark{}, restoreMark{}
	if plan.committedVerified && !plan.commitMark.isSet() {
		// The marker may be missing (replay output) or behind C
		// (condition 7): C is the higher verified of the two.
		e.noteRestartCommitted(e.roundState.LastCommittedQC())
	}
	if plan.lockMark.names(e.roundState.LockedQC()) {
		e.lockMark = plan.lockMark
	}
	if plan.commitMark.failed {
		// Review F3: the failed C was not installed (recoverState); only
		// its mark is kept, for the record that still holds it.
		e.failedCommit = plan.commitMark
		return
	}
	if plan.commitMark.names(e.roundState.LastCommittedQC()) {
		e.commitMark = plan.commitMark
	}
}

// committedQCToInstall is the LastCommittedQC recoverState installs for
// plan: never a C that failed its check (review F3), which is replaced by
// none (genesis) -- there is no earlier verified C in the record.
func committedQCToInstall(st *ConsensusState, plan restartPlan) QuorumCertificate {
	if plan.commitMark.failed {
		return GenesisQC()
	}
	return st.LastCommittedQC
}

// ApplyRestartPlan is applyRestartPlanLocked under the engine lock.
func (e *ConsensusEngine) ApplyRestartPlan(plan restartPlan) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.applyRestartPlanLocked(plan)
}

// lockUnverifiedLocked reports whether the current lock is the one marked
// unverified at restore. Caller must hold e.mu.
func (e *ConsensusEngine) lockUnverifiedLocked() bool {
	return e.lockMark.names(e.roundState.LockedQC())
}

// committedUnverifiedLocked reports whether the current last committed QC
// is marked (unverified or failed at restore). Caller must hold e.mu.
func (e *ConsensusEngine) committedUnverifiedLocked() bool {
	return e.commitMark.names(e.roundState.LastCommittedQC())
}

// RestoreMarks reports which restore marks are in force: the lock, the
// last committed QC.
func (e *ConsensusEngine) RestoreMarks() (lock, committed bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lockUnverifiedLocked(), e.committedUnverifiedLocked()
}

// recheckRestoreMarksLocked re-checks the marked lock and committed QC
// whenever their validator set may have become exact (AM50 3a): it runs at
// every event, every timeout and every signature, so a stale Decide for the
// lock's own block (lesson 3), a staged epoch or an epoch transition all
// trigger it. A mark whose QC was replaced by a higher one is dropped. A
// verified QC loses its mark; a marked lock that FAILS latches the engine.
// Caller must hold e.mu.
func (e *ConsensusEngine) recheckRestoreMarksLocked() {
	if e.restoreHalt != nil {
		return
	}
	if e.lockMark.isSet() {
		lock := e.roundState.LockedQC()
		switch {
		case !e.lockMark.names(lock):
			log.Info("hotstuff: AM50 unverified lock superseded by a higher lock, mark dropped",
				"markView", e.lockMark.view, "lockView", lock.View)
			e.lockMark = restoreMark{}
		default:
			if vs, exact := e.exactSetForViewLocked(lock.View); exact {
				if err := e.verifyRestoreQCLocked(lock, vs); err != nil {
					e.latchRestoreFailureLocked("lock", lock, err)
					return
				}
				e.lockMark = restoreMark{}
				metricAM50Reverified.Inc()
				log.Info("hotstuff: AM50 unverified lock re-verified, mark cleared", "lockView", lock.View, "block", lock.BlockHash)
			}
		}
	}
	if e.commitMark.isSet() {
		committed := e.roundState.LastCommittedQC()
		switch {
		case !e.commitMark.names(committed):
			e.commitMark = restoreMark{}
		case !e.commitMark.failed:
			if vs, exact := e.exactSetForViewLocked(committed.View); exact {
				if err := e.verifyRestoreCommittedQCLocked(committed, vs); err != nil {
					// No refusal and no stop for C (1.5b): the failed C is uninstalled (review F3), so it
					// is never a header QC, a persisted lock, or a floor a
					// valid later commit QC cannot pass.
					e.failedCommit = e.commitMark
					e.failedCommit.failed = true
					e.failedCommit.sig = bytes.Clone(committed.AggregateSignature)
					e.commitMark = restoreMark{}
					e.roundState.DropLastCommittedQC()
					e.persistedCommitted = QuorumCertificate{}
					metricAM48CommitFallback.Inc()
					log.Error("hotstuff: AM50 7a committed QC marked at restore FAILS its re-check; uninstalled",
						"committedView", committed.View, "block", committed.BlockHash, "err", err)
					return
				}
				e.commitMark = restoreMark{}
				metricAM50Reverified.Inc()
				log.Info("hotstuff: AM50 7a committed QC re-verified, mark cleared", "committedView", committed.View)
			}
		}
	}
}

// latchRestoreFailureLocked stops this engine after a marked lock failed
// an authoritative check: nothing is signed from now on (signLocked), the
// failure is made durable through restoreFailSink (the service writes the
// start-refusal marker, file and directory synced), and the pacemaker
// stops. Caller must hold e.mu.
func (e *ConsensusEngine) latchRestoreFailureLocked(what string, qc *QuorumCertificate, cause error) {
	e.restoreHalt = fmt.Errorf("%w: %s view %d block %x: %v", ErrRestoreLatched, what, qc.View, qc.BlockHash, cause)
	metricAM50CheckFailed.Inc()
	log.Error("hotstuff: AM50 CORRUPTION -- a "+what+" kept unverified at restore FAILS its check against its "+
		"exact validator set. Stopping: this node signs nothing from now on, and the next start is refused "+
		"until an operator removes the failure marker.", "view", qc.View, "block", qc.BlockHash, "err", cause)
	switch {
	case e.restoreFailSink == nil:
		log.Error("hotstuff: AM50 failure marker is not configured; the next start will NOT refuse")
	default:
		if err := e.restoreFailSink(e.restoreHalt.Error()); err != nil {
			log.Error("hotstuff: AM50 failure marker could not be written; the next start will NOT refuse", "err", err)
		}
	}
	e.pacemaker.Stop()
}

// SetRestoreFailureSink installs the durable writer of the AM50 failure
// marker. Call before Start.
func (e *ConsensusEngine) SetRestoreFailureSink(fn func(reason string) error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.restoreFailSink = fn
}

// RestoreLatched re-checks the restore marks and reports the latch: non-nil
// once a marked lock failed an authoritative check (nothing may be signed).
func (e *ConsensusEngine) RestoreLatched() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.recheckRestoreMarksLocked()
	return e.restoreHalt
}

// signLocked is the one place the engine signs a consensus message
// (proposal, Round-1 vote, CommitVote, Timeout, NewView, view report): it
// re-checks the restore marks first and refuses once the AM50 latch is set
// (design lesson 5: the latch gates every signing path, not only the event
// loop), and while the lock of an own commit vote is not on disk
// (unwritten_lock.go). A commit learned since the last record is written first.
// Caller must hold e.mu.
func (e *ConsensusEngine) signLocked(msg []byte) (common.Signature, error) {
	if e.diskLatched() {
		return nil, ErrDiskSpaceLatched
	}
	e.recheckRestoreMarksLocked()
	if e.restoreHalt != nil {
		metricRestoreSignRefused.Inc()
		return nil, e.restoreHalt
	}
	e.takeOwnCertLocked()
	if e.silentLocked() {
		return nil, errAbstaining
	}
	if e.executionWithholdsLocked() {
		return nil, errExecutionWithholds
	}
	if e.unwritten.qc != nil {
		return nil, errLockUnwritten
	}
	if err := e.writeLearned(); err != nil {
		return nil, err
	}
	return e.secretKey.Sign(msg), nil
}

// restoreProductionRefusedLocked reports why this node may not produce or
// propose while a restore mark or the latch is in force, or "": a marked
// lock is never a proposal justify (AM50 item 4), a marked or failed
// committed QC never goes into an own block header (AM50 7a). Caller must
// hold e.mu.
func (e *ConsensusEngine) restoreProductionRefusedLocked() string {
	e.recheckRestoreMarksLocked()
	switch {
	case e.restoreHalt != nil:
		return "am50_latched"
	case e.lockUnverifiedLocked():
		return "am50_unverified_lock"
	case e.committedUnverifiedLocked():
		return "am50_unverified_committed_qc"
	}
	return ""
}

// RestoreProductionRefused is restoreProductionRefusedLocked under the
// engine lock, for the service's production trigger.
func (e *ConsensusEngine) RestoreProductionRefused() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.restoreProductionRefusedLocked()
}

// noteRestoreProductionRefused counts and logs a production step refused by
// a restore mark or the latch (restoreProductionRefusedLocked).
func noteRestoreProductionRefused(view ViewNumber, reason, stage string) {
	metricProductionRefused(reason, stage).Inc()
	log.Warn("hotstuff: not producing a block, AM50 restore mark or latch in force",
		"view", view, "reason", reason, "stage", stage)
}
