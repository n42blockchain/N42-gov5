// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// RoundState tracks the state of the current consensus round (view).
// A view progresses through phases WaitingForProposal to Voting to
// PreCommit to Committed; a timeout at any point transitions to
// TimedOut and triggers a view change. Holds the current view, phase
// and lockedQC (the safety lock preventing double-commits).

package hotstuff

import (
	"sync/atomic"

	"github.com/n42blockchain/N42/common/types"
)

// RoundState tracks the state of the current consensus round (view).
//
// Each view progresses through phases:
//
//	WaitingForProposal → Voting → PreCommit → Committed
//
// A timeout at any point transitions to TimedOut, triggering view change.
type RoundState struct {
	currentView         ViewNumber
	phase               Phase
	lockedQC            QuorumCertificate   // highest QC (safety lock)
	lastCommittedQC     QuorumCertificate   // most recently committed
	highestTC           *TimeoutCertificate // highest known TC (SyncInfo piggyback)
	consecutiveTimeouts uint32

	// Double-vote prevention: track which view we've already voted in. These
	// fields are the node's vote commitment and are journalled to disk BEFORE
	// the corresponding vote leaves the node (see ConsensusEngine.journalVote),
	// so a restart mid-view cannot produce a second, conflicting vote.
	votedInView       ViewNumber // Round 1 (Prepare) vote sent for this view
	commitVotedInView ViewNumber // Round 2 (Commit) vote sent for this view
	votedHash         types.Hash // block hash voted for in votedInView
	commitVotedHash   types.Hash // block hash commit-voted for in commitVotedInView
	// highestTimeoutView is the highest view this node sent a Timeout for
	// (E7a); journalled before the Timeout is sent and restored on restart.
	highestTimeoutView ViewNumber

	lockHint      *atomic.Uint64 // follows lockedQC.View when set (shareLock)
	committedHint *atomic.Uint64 // follows lastCommittedQC.View when set (shareCommitted)
}

// shareLock makes h follow the view of the lock, for readers without the
// engine's lock.
func (rs *RoundState) shareLock(h *atomic.Uint64) {
	rs.lockHint = h
	rs.setLock(rs.lockedQC)
}

func (rs *RoundState) setLock(qc QuorumCertificate) {
	rs.lockedQC = qc
	if rs.lockHint != nil {
		rs.lockHint.Store(qc.View)
	}
}

// shareCommitted makes h follow the view of the last committed QC, for readers
// without the engine's lock.
func (rs *RoundState) shareCommitted(h *atomic.Uint64) {
	rs.committedHint = h
	rs.setCommitted(rs.lastCommittedQC)
}

func (rs *RoundState) setCommitted(qc QuorumCertificate) {
	rs.lastCommittedQC = qc
	if rs.committedHint != nil {
		rs.committedHint.Store(qc.View)
	}
}

// NewRoundState creates a new round state starting at view 1.
func NewRoundState() *RoundState {
	genesis := GenesisQC()
	return &RoundState{
		currentView:     1,
		phase:           PhaseWaitingForProposal,
		lockedQC:        genesis,
		lastCommittedQC: genesis,
	}
}

// FromSnapshot restores state from a persisted snapshot (crash recovery).
func RoundStateFromSnapshot(view ViewNumber, lockedQC, lastCommittedQC QuorumCertificate, consecutiveTimeouts uint32) *RoundState {
	return &RoundState{
		currentView:         view,
		phase:               PhaseWaitingForProposal,
		lockedQC:            lockedQC,
		lastCommittedQC:     lastCommittedQC,
		consecutiveTimeouts: consecutiveTimeouts,
	}
}

// CurrentView returns the current view number.
func (rs *RoundState) CurrentView() ViewNumber {
	return rs.currentView
}

// Phase returns the current phase.
func (rs *RoundState) Phase() Phase {
	return rs.phase
}

// LockedQC returns the safety lock QC.
func (rs *RoundState) LockedQC() *QuorumCertificate {
	return &rs.lockedQC
}

// LastCommittedQC returns the last committed QC.
func (rs *RoundState) LastCommittedQC() *QuorumCertificate {
	return &rs.lastCommittedQC
}

// ConsecutiveTimeouts returns the timeout counter.
func (rs *RoundState) ConsecutiveTimeouts() uint32 {
	return rs.consecutiveTimeouts
}

// EnterVoting transitions to the Voting phase.
func (rs *RoundState) EnterVoting() {
	rs.phase = PhaseVoting
}

// EnterPreCommit transitions to the PreCommit phase.
func (rs *RoundState) EnterPreCommit() {
	rs.phase = PhasePreCommit
}

// Commit marks the current view as committed and updates QC state.
func (rs *RoundState) Commit(commitQC QuorumCertificate) {
	rs.phase = PhaseCommitted
	if commitQC.View > rs.lockedQC.View {
		rs.setLock(commitQC.Clone())
	}
	if commitQC.View >= rs.lastCommittedQC.View {
		rs.setCommitted(commitQC.Clone())
	}
	rs.consecutiveTimeouts = 0
}

// setLastCommittedQC raises the last committed QC without a phase change
// (restart).
func (rs *RoundState) setLastCommittedQC(qc *QuorumCertificate) {
	if qc.View > rs.lastCommittedQC.View {
		rs.setCommitted(qc.Clone())
	}
}

// DropLastCommittedQC forgets the last committed QC (back to genesis): the
// AM50 runtime re-check found it FAILS against its exact set (review F3), so
// it must not stay installed, be persisted as a lock, or keep a valid later
// commit QC from replacing it.
func (rs *RoundState) DropLastCommittedQC() {
	rs.setCommitted(GenesisQC())
}

// AdvanceView advances to a new view, resetting the phase.
// Enforces monotonicity: the view can only move forward.
func (rs *RoundState) AdvanceView(newView ViewNumber) {
	if newView <= rs.currentView {
		return
	}
	rs.currentView = newView
	rs.phase = PhaseWaitingForProposal
}

// HasVotedInView returns true if a Round 1 vote was already sent for this view.
func (rs *RoundState) HasVotedInView(view ViewNumber) bool {
	return rs.votedInView == view && view > 0
}

// RecordVote records that a Round 1 vote was sent for this view. The
// watermark never moves down (AM48 5a'): a lower view is not recorded.
func (rs *RoundState) RecordVote(view ViewNumber, hash types.Hash) {
	if view < rs.votedInView {
		return
	}
	rs.votedInView = view
	rs.votedHash = hash
}

// VotedHashInView returns the block hash this node voted for in view, if it
// voted — used to RE-SEND the vote on a timeout re-broadcast (votes are
// single-shot gossip; on a lossy mesh the leader may have missed the vote even
// though the node cast it, and without a re-send the round can only time out).
func (rs *RoundState) VotedHashInView(view ViewNumber) (types.Hash, bool) {
	if rs.votedInView == view && view > 0 {
		return rs.votedHash, true
	}
	return types.Hash{}, false
}

// HasCommitVotedInView returns true if a Round 2 commit vote was already sent.
func (rs *RoundState) HasCommitVotedInView(view ViewNumber) bool {
	return rs.commitVotedInView == view && view > 0
}

// RecordCommitVoteHash records the Round 2 commit vote together with the block
// hash it covers, so the durable journal can name the exact commitment.
// (It replaces the former view-only RecordCommitVote: recording a commit vote
// without its hash cannot be journalled, and every caller now goes through
// ConsensusEngine.journalCommitVote.)
//
// The watermark never moves down (AM48 5a'): a lower view is not recorded.
func (rs *RoundState) RecordCommitVoteHash(view ViewNumber, hash types.Hash) {
	if view < rs.commitVotedInView {
		return
	}
	rs.commitVotedInView = view
	rs.commitVotedHash = hash
}

// VoteCommitments returns the durable vote commitments (Round 1 and Round 2)
// this node has released. Used to build the persisted ConsensusState.
func (rs *RoundState) VoteCommitments() (votedView ViewNumber, votedHash types.Hash, commitVotedView ViewNumber, commitVotedHash types.Hash) {
	return rs.votedInView, rs.votedHash, rs.commitVotedInView, rs.commitVotedHash
}

// RestoreVoteCommitments reinstates vote commitments recovered from disk.
// Only ever moves the recorded views FORWARD: a stale record must never be able
// to unlock a view this node has already voted in during the current process.
func (rs *RoundState) RestoreVoteCommitments(votedView ViewNumber, votedHash types.Hash, commitVotedView ViewNumber, commitVotedHash types.Hash) {
	if votedView > rs.votedInView {
		rs.votedInView = votedView
		rs.votedHash = votedHash
	}
	if commitVotedView > rs.commitVotedInView {
		rs.commitVotedInView = commitVotedView
		rs.commitVotedHash = commitVotedHash
	}
}

// TimedOutInView reports whether this node sent a Timeout for view or a later
// one (E7a): it then casts no Round-1 vote and no CommitVote in view.
func (rs *RoundState) TimedOutInView(view ViewNumber) bool {
	return view > 0 && rs.highestTimeoutView >= view
}

// HighestTimeoutView returns the highest view this node sent a Timeout for.
func (rs *RoundState) HighestTimeoutView() ViewNumber {
	return rs.highestTimeoutView
}

// RecordTimeoutView raises the highest timed-out view; it never moves down,
// so a stale restore cannot re-open a view this process already timed out.
func (rs *RoundState) RecordTimeoutView(view ViewNumber) {
	if view > rs.highestTimeoutView {
		rs.highestTimeoutView = view
	}
}

// Timeout transitions to timed-out phase and increments the backoff counter.
func (rs *RoundState) Timeout() {
	rs.phase = PhaseTimedOut
	rs.consecutiveTimeouts++
	if rs.consecutiveTimeouts == 0 { // overflow protection
		rs.consecutiveTimeouts--
	}
}

// SetConsecutiveTimeouts sets the timeout counter (a rollback to a value
// read from this round state earlier).
func (rs *RoundState) SetConsecutiveTimeouts(c uint32) {
	rs.consecutiveTimeouts = c
}

// ResetConsecutiveTimeouts resets the timeout counter.
func (rs *RoundState) ResetConsecutiveTimeouts() {
	rs.consecutiveTimeouts = 0
}

// UpdateLockedQC updates the locked QC if the given QC has a higher view.
func (rs *RoundState) UpdateLockedQC(qc *QuorumCertificate) {
	if qc.View > rs.lockedQC.View {
		rs.setLock(qc.Clone())
	}
}

// HighestTC returns the highest TC seen so far (nil if none). The returned
// pointer is the stored value; callers must not mutate it. It is piggybacked
// (SyncInfo-style) on votes/timeouts so a lagging validator can jump views.
func (rs *RoundState) HighestTC() *TimeoutCertificate {
	return rs.highestTC
}

// UpdateHighestTC records tc as the highest known TC if it advances past the
// current one (by view).
func (rs *RoundState) UpdateHighestTC(tc *TimeoutCertificate) {
	if tc == nil {
		return
	}
	if rs.highestTC == nil || tc.View > rs.highestTC.View {
		clone := tc.Clone()
		rs.highestTC = &clone
	}
}

// IsSafeToVote implements the HotStuff-2 safety rule: a proposal is safe to vote on
// if its justify_qc extends the locked QC (justify_qc.view >= locked_qc.view).
func (rs *RoundState) IsSafeToVote(justifyQC *QuorumCertificate) bool {
	return justifyQC.View >= rs.lockedQC.View
}
