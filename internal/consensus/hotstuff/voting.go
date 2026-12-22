// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Vote buffering and batch verification for HotStuff-2.
// batchVerifyThreshold sets the minimum number of buffered votes
// before the engine attempts bls/blst batch verification; below the
// threshold votes are verified individually since batch setup cost
// outweighs the benefit. Feeds verified votes into VoteCollector.

package hotstuff

import (
	"errors"
	"time"

	"github.com/n42blockchain/N42/crypto/bls/blst"
	"github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/log"
)

// batchVerifyThreshold is the minimum number of buffered votes before batch
// verification is attempted. Below this threshold, votes are verified
// individually (batch overhead outweighs the benefit for very small sets).
const batchVerifyThreshold = 4

// pendingVote holds an unverified vote for batch BLS verification.
type pendingVote struct {
	voter    ValidatorIndex
	sigBytes []byte
	pk       common.PublicKey
	message  []byte
}

// processVote processes a Round 1 (Prepare) vote from a validator. mt is
// S14/S17's diagnostic arrival timing (zero unless N42_CONTENTION_DIAG=1);
// tLocked is taken here, the first line that runs once e.mu is held for
// this message -- see contentionStamps.
func (e *ConsensusEngine) processVote(vote *Vote, mt msgTiming) error {
	receivedAt := mt.arrive
	tLocked := time.Now()
	view := e.roundState.CurrentView()
	st := e.voteIntake(view)
	st.received++

	if vote.View != view {
		st.viewMismatch++
		return &ViewMismatchError{Current: view, Received: vote.View}
	}

	if !e.isLeader(e.myIndex, view, e.validatorSet()) {
		st.notLeader++
		// Not counted; kept only for equivocation evidence (no BLS here).
		e.noteSideVote(false, view, vote.Voter, vote.BlockHash, vote.Signature, mt.from)
		return nil
	}

	// Validate voter index is within the known validator set.
	vs := e.validatorSet()
	if _, err := vs.GetPublicKey(vote.Voter); err != nil {
		st.badVoter++
		return err
	}

	// Equivocation detection. The tracker holds only VERIFIED votes (recorded in
	// flushPrepareVotes after batch verification), so a recorded prevHash is
	// authentic. A conflicting hash from the same voter is treated as
	// equivocation — and can produce slashing evidence — only after THIS vote's
	// signature is individually verified: the consensus gossip topic is
	// unsigned, so an attacker could otherwise inject two Vote payloads naming a
	// victim for two hashes and fabricate an equivocation. This individual
	// verify fires only on the rare conflicting-hash path; the normal
	// same-hash path stays on batch verification.
	if prevHash, exists := e.equivocationTracker[vote.Voter]; exists && prevHash != vote.BlockHash {
		pk, err := vs.GetPublicKey(vote.Voter)
		if err != nil {
			return err
		}
		if !VerifyBLSSignature(vote.Signature, pk, e.voteSigningMessage(view, vote.BlockHash)) {
			return &InvalidSignatureError{View: view, ValidatorIndex: vote.Voter}
		}
		log.Warn("equivocation detected: validator voted for two different blocks",
			"view", view, "validator", vote.Voter, "prevHash", prevHash, "newHash", vote.BlockHash)
		_ = e.emit(EngineOutput{
			Type:      OutputEquivocationDetected,
			View:      view,
			Validator: vote.Voter,
			Hash1:     prevHash,
			Hash2:     vote.BlockHash,

			EvidenceKind: EvidenceKindVote,
			PublicKey:    pk.Marshal(),
			Msg1:         e.voteSigningMessage(view, prevHash),
			Msg2:         e.voteSigningMessage(view, vote.BlockHash),
			Sig1:         e.equivocationSigs[vote.Voter],
			Sig2:         vote.Signature,
		})
		return nil
	}

	// Check collector exists and block hash matches.
	if e.voteCollector == nil {
		st.noCollector++
		return nil
	}
	if vote.BlockHash != e.voteCollector.BlockHash() {
		st.hashMismatch++
		// A first-seen vote whose hash differs from the collector's is dropped
		// here (it never enters the QC), but must still be recorded — once
		// verified — so a LATER collector-hash vote from the same voter is
		// caught as equivocation regardless of arrival order. Verify
		// individually since this vote bypasses the batch path; a forged one is
		// dropped without polluting the tracker. Fires only on the anomalous
		// non-proposal-hash path.
		if _, exists := e.equivocationTracker[vote.Voter]; !exists {
			pk, err := vs.GetPublicKey(vote.Voter)
			if err != nil {
				return err
			}
			if !VerifyBLSSignature(vote.Signature, pk, e.voteSigningMessage(view, vote.BlockHash)) {
				return &InvalidSignatureError{View: view, ValidatorIndex: vote.Voter}
			}
			e.equivocationTracker[vote.Voter] = vote.BlockHash
			e.equivocationSigs[vote.Voter] = append([]byte(nil), vote.Signature...)
		}
		return nil
	}

	pk, err := vs.GetPublicKey(vote.Voter)
	if err != nil {
		return err
	}
	msg := e.voteSigningMessage(view, vote.BlockHash)

	// S75 (docs/QS_WIN2_RESIDUAL.md): "first vote received" -- the first
	// Round 1 vote for THIS view's collector hash to reach this point
	// (unverified but hash-matched; equivocation/hash-mismatch votes above
	// never reach here). Distinct from PrepareQCFormed (tryFormPrepareQC),
	// which fires only once a full quorum is collected.
	if e.viewTiming.FirstPrepareVoteAt == nil {
		t := time.Now()
		e.viewTiming.FirstPrepareVoteAt = &t
	}

	// Buffer vote for batch verification.
	st.buffered++
	e.prepareVoteBuf = append(e.prepareVoteBuf, pendingVote{
		voter:    vote.Voter,
		sigBytes: vote.Signature,
		pk:       pk,
		message:  msg,
	})

	// Flush batch when enough votes buffered or quorum reachable.
	pendingCount := len(e.prepareVoteBuf)
	existingCount := 0
	if e.voteCollector != nil {
		existingCount = e.voteCollector.VoteCount()
	}
	quorum := vs.QuorumSize()
	if pendingCount >= batchVerifyThreshold || (existingCount+pendingCount) >= quorum {
		if err := e.flushPrepareVotes(); err != nil {
			return err
		}
	}

	if contentionDiagEnabled && !receivedAt.IsZero() {
		// Total accounted for after this vote's own buffer-or-flush above:
		// verified-in-collector plus still-buffered-unverified. Whether THIS
		// is the quorum-completing vote is judged the same way the flush
		// decision above already was.
		total := e.prepareVoteCollectorCount() + len(e.prepareVoteBuf)
		quorumReached := total >= quorum
		e.viewTiming.Contention.round1.record(receivedAt, tLocked, time.Now(), quorumReached)
		if !mt.rx.IsZero() {
			rx := &e.viewTiming.Contention.rx
			recordVoteRx(rx, &rx.seenPrepareVoteMask, &rx.pv, vote.Voter, mt, quorumReached)
		}
	}

	return e.tryFormPrepareQC()
}

// prepareVoteCollectorCount is nil-safe VoteCollector.VoteCount() for the
// Round 1 collector, used only by the S14 contention accounting above.
func (e *ConsensusEngine) prepareVoteCollectorCount() int {
	if e.voteCollector == nil {
		return 0
	}
	return e.voteCollector.VoteCount()
}

// flushPrepareVotes batch-verifies all buffered Round 1 votes and adds valid
// ones to the collector. Falls back to individual verification on batch failure.
func (e *ConsensusEngine) flushPrepareVotes() error {
	if len(e.prepareVoteBuf) == 0 {
		return nil
	}
	buf := e.prepareVoteBuf
	e.prepareVoteBuf = e.prepareVoteBuf[:0] // reset

	valid := batchVerifyVotes(buf)
	// All buffered prepare votes share the collector's block hash (they passed
	// the block-hash gate in processVote). Record the first VERIFIED vote per
	// voter into the equivocation tracker here — so the tracker only ever holds
	// authentic hashes, and a later conflicting-hash vote is checked against a
	// real prior vote (see processVote).
	collectorHash := e.voteCollector.BlockHash()
	for _, pv := range valid {
		if _, exists := e.equivocationTracker[pv.voter]; !exists {
			e.equivocationTracker[pv.voter] = collectorHash
			e.equivocationSigs[pv.voter] = append([]byte(nil), pv.sigBytes...)
		}
		if err := e.voteCollector.AddVerifiedVoteFromBytes(pv.voter, pv.sigBytes); err != nil {
			if _, ok := err.(*DuplicateVoteError); ok {
				continue
			}
			return err
		}
	}
	return nil
}

// tryFormPrepareQC attempts to form a PrepareQC from collected Round 1 votes.
func (e *ConsensusEngine) tryFormPrepareQC() error {
	view := e.roundState.CurrentView()
	vs := e.validatorSet()

	// Flush remaining buffered votes before checking quorum.
	if len(e.prepareVoteBuf) > 0 {
		if err := e.flushPrepareVotes(); err != nil {
			return err
		}
	}

	if e.voteCollector == nil || !e.voteCollector.HasQuorum(vs.QuorumSize()) || e.prepareQC != nil {
		return nil
	}
	// E7a, deliberate and conservative: when voteRefusedAfterTimeout refuses
	// a commit vote in view -- the node sent its own Timeout(view), or its
	// vote journal is pending (floorPending), or view <= voteFloor -- the
	// leader neither self-votes nor broadcasts PrepareQC(view). A leader
	// that has left view (or may not vote in it) forms no certificate there;
	// the followers' Round-1 votes are simply not turned into a PrepareQC by
	// this node.
	if e.voteRefusedAfterTimeout(view, "commit") {
		return nil
	}

	qc, err := e.voteCollector.BuildQCWithMessage(vs, e.voteSigningMessage(view, e.voteCollector.BlockHash()))
	if err != nil {
		return err
	}

	now := time.Now()
	e.viewTiming.PrepareQCFormed = &now
	e.viewTiming.PrepareVoteCount = uint32(e.voteCollector.VoteCount())
	e.prepareQC = qc
	e.roundState.EnterPreCommit()
	_, _ = e.adoptQC(qc, adoptSrc{name: "own-prepareqc", carrierView: view, quiet: true}) // qc.View == view: in place

	blockHash := qc.BlockHash
	prepareQCMsg := &PrepareQCMsg{View: view, BlockHash: blockHash, QC: qc.Clone()}

	// v1.3.1 G1 (profile 1): the leader's own CommitVote passes the same
	// Round-2 gate as a follower's (commitVoteAttested: imported AND
	// durable). A leader whose sealed block's write failed (ErrStaleSeal
	// after recordSealedOnParent) may still re-propose it in a later view;
	// it must not certify a block it does not hold durably. The PrepareQC
	// is still broadcast so the followers can vote; the self CommitVote is
	// parked in pendingCommitQC and released by the durable import event
	// (castHeldCommitVoteIfAttested -> castLeaderSelfCommitVote).
	if e.twoPhaseVote && e.profile1() && !e.commitVoteAttested(blockHash) {
		// The parked write (N42_LEADER_WRITE_AFTER_JOURNAL) is what makes the
		// block durable here; it must not wait on a commit vote that in turn
		// waits on it.
		if leaderWriteAfterJournalEnabled {
			e.fireWriteLatch(blockHash, "held")
		}
		if err := e.emit(EngineOutput{
			Type: OutputBroadcast,
			Message: &ConsensusMsg{
				Type:    MsgPrepareQC,
				Payload: prepareQCMsg,
			},
		}); err != nil {
			// v1.3.1b: like the unheld path, release the formed-QC latch
			// so the next arriving vote rebuilds and re-broadcasts the
			// PrepareQC and sets the hold then. Keeping prepareQC set
			// without a hold would leave the view wedged: no re-broadcast
			// (the latch blocks it) and no self vote (nothing is held).
			// The lock raised above stays (it is monotonic and verified).
			e.prepareQC = nil
			return err
		}
		held := PrepareQCMsg{View: view, BlockHash: blockHash, QC: qc.Clone()}
		e.pendingCommitQC = &held
		if contentionDiagEnabled {
			e.viewTiming.Contention.commitVoteHeld = true
		}
		log.Info("two-phase vote: leader holding its own commit vote until the block is durable",
			"view", view, "blockHash", blockHash)
		return nil
	}

	// Committed-head vote rule: the leader's own CommitVote, like every
	// block-endorsing signature, needs its block to extend this node's
	// committed head. Otherwise only the PrepareQC (a certificate, not a vote
	// of this node) is broadcast, as on the AM48 5a refusal below.
	if !e.committedHeadAllowsOwn(view, blockHash, e.ownJustifyBlock(view, blockHash), "leader-commit") {
		if leaderWriteAfterJournalEnabled {
			e.fireWriteLatch(blockHash, "refused")
		}
		if err := e.emit(EngineOutput{
			Type:    OutputBroadcast,
			Message: &ConsensusMsg{Type: MsgPrepareQC, Payload: prepareQCMsg},
		}); err != nil {
			e.prepareQC = nil
			return err
		}
		return nil
	}

	if e.journalEarly() {
		return e.broadcastPrepareQCThenSelfVote(view, blockHash, prepareQCMsg)
	}

	// Journal the lock just advanced above together with the Round 2 commitment
	// the leader is about to make (its self commit-vote, which counts toward the
	// CommitQC) — before either leaves this node. Abstaining on a journal failure
	// stalls the view, which the pacemaker recovers from; releasing an
	// unjournalled commitment is not recoverable.
	if err := e.journalCommitVote(view, blockHash); err != nil {
		if errors.Is(err, errVoteOrder) {
			// AM48 5a refused the leader's own CommitVote: a vote in a higher
			// view was already cast. The PrepareQC is a certificate, not a
			// vote of this node: it is still broadcast (the lock was raised
			// above as usual) and the latch stays set, so later votes do not
			// rebuild it. Only the self CommitVote is withheld: nothing is
			// signed or journalled for it.
			if leaderWriteAfterJournalEnabled {
				e.fireWriteLatch(blockHash, "refused")
			}
			if err := e.emit(EngineOutput{
				Type:    OutputBroadcast,
				Message: &ConsensusMsg{Type: MsgPrepareQC, Payload: prepareQCMsg},
			}); err != nil {
				// As on the held path: a PrepareQC that never left must be
				// rebuilt by the next vote, so release the latch.
				e.prepareQC = nil
				return err
			}
			return nil
		}
		// Release the formed-QC latch so the next arriving vote retries this
		// step instead of leaving the view wedged behind a PrepareQC that was
		// built but never broadcast.
		e.prepareQC = nil
		return err
	}

	// S19 (6co): journalCommitVote just returned successfully -- if this
	// block is THIS node's own proposal and its write is parked waiting on
	// WaitForCommitVoteJournal (N42_LEADER_WRITE_AFTER_JOURNAL=1), release
	// it now. A no-op on followers (this whole function only reaches here
	// when e.voteCollector is non-nil, i.e. only on the leader that proposed
	// blockHash) and when the switch is off.
	if leaderWriteAfterJournalEnabled {
		e.fireWriteLatch(blockHash, "journal")
	}

	if err := e.emit(EngineOutput{
		Type: OutputBroadcast,
		Message: &ConsensusMsg{
			Type:    MsgPrepareQC,
			Payload: prepareQCMsg,
		},
	}); err != nil {
		// The journal write succeeded but the PrepareQC never left: release
		// the latch so the next vote rebuilds and re-sends it, instead of
		// leaving the view to the pacemaker.
		e.prepareQC = nil
		return err
	}

	// Leader self-vote for CommitVote (Round 2).
	commitMsg := e.commitSigningMessage(view, blockHash)
	commitSig, err := e.signLocked(commitMsg)
	if err != nil {
		log.Error("hotstuff: not casting the leader's CommitVote, signing is latched (AM50)", "view", view, "err", err)
		return nil
	}
	if e.commitCollector != nil {
		_ = e.commitCollector.AddVote(e.myIndex, commitSig)
	}

	if err := e.tryFormCommitQC(); err != nil {
		return err
	}
	return e.pipelineAdvance(view, qc)
}

// castLeaderSelfCommitVote releases the leader's own CommitVote held by
// tryFormPrepareQC (v1.3.1 G1) once its block is imported and durable. It
// journals the commitment first, exactly like the unheld path, and adds the
// vote to the local collector at most once per view. If the journal write
// fails, the hold is restored (v1.3.1b) so the next import notice retries;
// the caller has already taken it out of pendingCommitQC. Caller must hold
// e.mu.
func (e *ConsensusEngine) castLeaderSelfCommitVote(held *PrepareQCMsg) error {
	view, blockHash := held.View, held.BlockHash
	if e.commitCollector == nil || e.commitCollector.BlockHash() != blockHash {
		return nil
	}
	if e.roundState.HasCommitVotedInView(view) {
		return nil
	}
	if e.voteRefusedAfterTimeout(view, "commit") {
		return nil
	}
	if !e.committedHeadAllowsOwn(view, blockHash, e.ownJustifyBlock(view, blockHash), "leader-commit") {
		return nil // committed-head vote rule: withheld
	}
	if err := e.journalCommitVote(view, blockHash); err != nil {
		if errors.Is(err, errVoteOrder) {
			return nil // AM48 5a: refused for good, nothing to hold
		}
		if e.pendingCommitQC == nil && e.roundState.CurrentView() == view {
			e.pendingCommitQC = held
		}
		return err // abstain for now: the commitment is not durable
	}
	log.Info("two-phase vote: leader casting its held commit vote", "view", view, "blockHash", blockHash)
	commitSig, err := e.signLocked(e.commitSigningMessage(view, blockHash))
	if err != nil {
		log.Error("hotstuff: not casting the held leader CommitVote, signing is latched (AM50)", "view", view, "err", err)
		return nil
	}
	_ = e.commitCollector.AddVote(e.myIndex, commitSig)
	return e.tryFormCommitQC()
}

// processCommitVote processes a Round 2 (Commit) vote from a validator. mt
// is S14/S17's diagnostic arrival timing; see processVote.
func (e *ConsensusEngine) processCommitVote(cv *CommitVote, mt msgTiming) error {
	receivedAt := mt.arrive
	tLocked := time.Now()
	view := e.r2View()

	if cv.View != view {
		return &ViewMismatchError{Current: view, Received: cv.View}
	}

	if !e.isLeader(e.myIndex, view, e.validatorSet()) {
		// Not counted; kept only for equivocation evidence (no BLS here).
		e.noteSideVote(true, view, cv.Voter, cv.BlockHash, cv.Signature, mt.from)
		return nil
	}

	// Validate voter index is within the known validator set.
	vs := e.validatorSet()
	if _, err := vs.GetPublicKey(cv.Voter); err != nil {
		return err
	}

	// CommitVote equivocation detection (mirrors processVote): the tracker holds
	// only VERIFIED commit votes (recorded in flushCommitVotes), and a
	// conflicting hash produces evidence only after THIS vote's signature is
	// individually verified — the gossip topic is unsigned, so an unverified
	// payload naming a victim must not fabricate an equivocation.
	if prevHash, exists := e.commitEquivocationTracker[cv.Voter]; exists && prevHash != cv.BlockHash {
		pk, err := vs.GetPublicKey(cv.Voter)
		if err != nil {
			return err
		}
		if !VerifyBLSSignature(cv.Signature, pk, e.commitSigningMessage(view, cv.BlockHash)) {
			return &InvalidSignatureError{View: view, ValidatorIndex: cv.Voter}
		}
		log.Warn("commit-vote equivocation detected",
			"view", view, "validator", cv.Voter, "prevHash", prevHash, "newHash", cv.BlockHash)
		_ = e.emit(EngineOutput{
			Type:      OutputEquivocationDetected,
			View:      view,
			Validator: cv.Voter,
			Hash1:     prevHash,
			Hash2:     cv.BlockHash,

			EvidenceKind: EvidenceKindCommitVote,
			PublicKey:    pk.Marshal(),
			Msg1:         e.commitSigningMessage(view, prevHash),
			Msg2:         e.commitSigningMessage(view, cv.BlockHash),
			Sig1:         e.commitEquivocationSigs[cv.Voter],
			Sig2:         cv.Signature,
		})
		return nil // discard conflicting commit vote
	}

	if e.commitCollector == nil {
		return nil
	}
	if cv.BlockHash != e.commitCollector.BlockHash() {
		// Record a first-seen non-collector-hash commit vote (once verified) so
		// a later collector-hash vote from the same voter is caught as
		// equivocation regardless of order. Mirrors processVote.
		if _, exists := e.commitEquivocationTracker[cv.Voter]; !exists {
			pk, err := vs.GetPublicKey(cv.Voter)
			if err != nil {
				return err
			}
			if !VerifyBLSSignature(cv.Signature, pk, e.commitSigningMessage(view, cv.BlockHash)) {
				return &InvalidSignatureError{View: view, ValidatorIndex: cv.Voter}
			}
			e.commitEquivocationTracker[cv.Voter] = cv.BlockHash
			e.commitEquivocationSigs[cv.Voter] = append([]byte(nil), cv.Signature...)
		}
		return nil
	}

	pk, err := vs.GetPublicKey(cv.Voter)
	if err != nil {
		return err
	}
	msg := e.commitSigningMessage(view, cv.BlockHash)

	// Buffer vote for batch verification.
	e.commitVoteBuf = append(e.commitVoteBuf, pendingVote{
		voter:    cv.Voter,
		sigBytes: cv.Signature,
		pk:       pk,
		message:  msg,
	})

	// Flush batch when enough votes buffered or quorum reachable.
	pendingCount := len(e.commitVoteBuf)
	existingCount := 0
	if e.commitCollector != nil {
		existingCount = e.commitCollector.VoteCount()
	}
	quorum := vs.QuorumSize()
	if pendingCount >= batchVerifyThreshold || (existingCount+pendingCount) >= quorum {
		if err := e.flushCommitVotes(); err != nil {
			return err
		}
	}

	if contentionDiagEnabled && !receivedAt.IsZero() {
		total := e.commitVoteCollectorCount() + len(e.commitVoteBuf)
		quorumReached := total >= quorum
		e.viewTiming.Contention.round2.record(receivedAt, tLocked, time.Now(), quorumReached)
		if !mt.rx.IsZero() {
			rx := &e.viewTiming.Contention.rx
			recordVoteRx(rx, &rx.seenCommitVoteMask, &rx.cv, cv.Voter, mt, quorumReached)
		}
	}

	return e.tryFormCommitQC()
}

// commitVoteCollectorCount is nil-safe VoteCollector.VoteCount() for the
// Round 2 collector, used only by the S14 contention accounting above.
func (e *ConsensusEngine) commitVoteCollectorCount() int {
	if e.commitCollector == nil {
		return 0
	}
	return e.commitCollector.VoteCount()
}

// flushCommitVotes batch-verifies all buffered Round 2 votes.
func (e *ConsensusEngine) flushCommitVotes() error {
	if len(e.commitVoteBuf) == 0 {
		return nil
	}
	buf := e.commitVoteBuf
	e.commitVoteBuf = e.commitVoteBuf[:0]

	valid := batchVerifyVotes(buf)
	collectorHash := e.commitCollector.BlockHash()
	for _, pv := range valid {
		if _, exists := e.commitEquivocationTracker[pv.voter]; !exists {
			e.commitEquivocationTracker[pv.voter] = collectorHash
			e.commitEquivocationSigs[pv.voter] = append([]byte(nil), pv.sigBytes...)
		}
		if err := e.commitCollector.AddVerifiedVoteFromBytes(pv.voter, pv.sigBytes); err != nil {
			if _, ok := err.(*DuplicateVoteError); ok {
				continue
			}
			return err
		}
	}
	return nil
}

// tryFormCommitQC attempts to form a Commit QC from collected Round 2 votes.
func (e *ConsensusEngine) tryFormCommitQC() error {
	view := e.r2View()
	vs := e.validatorSet()

	// Flush remaining buffered votes before checking quorum.
	if len(e.commitVoteBuf) > 0 {
		if err := e.flushCommitVotes(); err != nil {
			return err
		}
	}

	if e.commitCollector == nil || !e.commitCollector.HasQuorum(vs.QuorumSize()) {
		return nil
	}

	blockHash := e.commitCollector.BlockHash()
	commitMsg := e.commitSigningMessage(view, blockHash)
	commitQC, err := e.commitCollector.BuildQCWithMessage(vs, commitMsg)
	if err != nil {
		return err
	}

	commitVoteCount := e.commitCollector.VoteCount()
	now := time.Now()
	e.viewTiming.CommitQCFormed = &now
	e.viewTiming.CommitVoteCount = uint32(commitVoteCount)

	log.Info("block committed!", "view", view, "blockHash", blockHash)

	if e.trailingActive {
		// The view already moved on (pipelinePropose): keep its phase.
		e.roundState.CommitKeepPhase(commitQC.Clone())
	} else {
		e.roundState.Commit(commitQC.Clone())
	}

	// Broadcast Decide.
	decide := &Decide{
		View:      view,
		BlockHash: blockHash,
		CommitQC:  commitQC.Clone(),
	}
	if err := e.emit(EngineOutput{
		Type: OutputBroadcast,
		Message: &ConsensusMsg{
			Type:    MsgDecide,
			Payload: decide,
		},
	}); err != nil {
		return err
	}

	// Emit BlockCommitted.
	if err := e.emit(EngineOutput{
		Type: OutputBlockCommitted,
		View: view,
		Hash: blockHash,
		QC:   commitQC,
	}); err != nil {
		return err
	}

	if e.trailingActive {
		e.trailing.committed = true
		return nil
	}

	nextView := view + 1
	if err := e.advanceToView(nextView); err != nil {
		return err
	}

	actualView := e.roundState.CurrentView()
	return e.emit(EngineOutput{Type: OutputViewChanged, View: actualView})
}

// batchVerifyVotes verifies a batch of pending votes using BLS batch pairing.
// Returns only the votes with valid signatures. On batch failure, falls back
// to individual verification to isolate the invalid signature(s).
func batchVerifyVotes(votes []pendingVote) []pendingVote {
	if len(votes) == 0 {
		return nil
	}
	if len(votes) == 1 {
		// Single vote: individual verify (batch overhead not worth it).
		if VerifyBLSSignature(votes[0].sigBytes, votes[0].pk, votes[0].message) {
			return votes
		}
		warnRefusal(refuseSignature, "BLS vote verification failed (single)", "voter", votes[0].voter)
		return nil
	}

	// Prepare batch arrays.
	sigs := make([][]byte, len(votes))
	msgs := make([][]byte, len(votes))
	pks := make([]common.PublicKey, len(votes))
	for i, v := range votes {
		sigs[i] = v.sigBytes
		msgs[i] = v.message
		pks[i] = v.pk
	}

	// Batch verify all at once.
	notePairingCheck()
	ok, err := blst.VerifyMultipleSignaturesVarMsg(sigs, msgs, pks)
	if err == nil && ok {
		return votes // All valid.
	}

	// Batch failed: fall back to individual verification to find bad votes.
	if err != nil {
		warnRefusal(refuseSignature, "BLS batch verification error, falling back to individual", "err", err, "count", len(votes))
	} else {
		warnRefusal(refuseSignature, "BLS batch verification failed, isolating invalid signatures", "count", len(votes))
	}
	valid := make([]pendingVote, 0, len(votes))
	for _, v := range votes {
		if VerifyBLSSignature(v.sigBytes, v.pk, v.message) {
			valid = append(valid, v)
		} else {
			warnRefusal(refuseSignature, "BLS vote verification failed (individual fallback)", "voter", v.voter)
		}
	}
	return valid
}
