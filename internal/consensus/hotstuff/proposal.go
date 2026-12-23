// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Leader-side block proposal emission for HotStuff-2.
// onBlockReady is invoked when the local node (as leader for the
// current view) has a block hash and tx root ready to broadcast.
// Guards non-leaders via IsLeader against the validator set and
// wires the proposal into the engine output channel under the
// current view number.

package hotstuff

import (
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// profile1OwnBlockExtendsLock is the profile-1 extends rule for the
// leader's own proposal, which is its Round-1 commitment: the block's parent
// must be positively known (an import notice, or the parent Seal recorded)
// and equal the LockedQC block, or the genesis block under the genesis QC.
// Unknown fails closed. Caller must hold e.mu.
func (e *ConsensusEngine) profile1OwnBlockExtendsLock(view ViewNumber, blockHash types.Hash) bool {
	parent, known := e.importedParents[blockHash]
	if !known || parent == (types.Hash{}) {
		parent, known = e.profile1OwnParent(blockHash)
	}
	want := e.roundState.LockedQC().BlockHash
	if want == (types.Hash{}) && e.h2V4Identity != nil {
		want = e.h2V4Identity.GenesisHash
	}
	if !known || parent == (types.Hash{}) || want == (types.Hash{}) || parent != want {
		log.Warn("hotstuff: sealed block dropped — parent unknown or not the LockedQC block (profile 1)",
			"view", view, "block", blockHash.Hex()[:12], "parentKnown", known,
			"blockParent", parent, "justifyBlock", want)
		return false
	}
	return true
}

// onBlockReady is called when this node (as leader) has a block ready to propose.
func (e *ConsensusEngine) onBlockReady(blockHash types.Hash, txRootHash types.Hash) error {
	view := e.roundState.CurrentView()
	if !certViewValid(view) {
		log.Error("hotstuff: view 2^64-1 reached, not proposing (AM34)", "block", blockHash.Hex()[:12])
		return nil
	}

	if !e.isLeader(e.myIndex, view, e.validatorSet()) {
		// The build was triggered for an earlier view we led; by seal time the
		// view rotated. Loud, not silent: this drop means the sealed block will
		// never be proposed and the view can only time out.
		log.Warn("hotstuff: sealed block dropped — not leader for current view",
			"view", view, "block", blockHash.Hex()[:12])
		return nil
	}

	// Profile 1: a member that may not produce in this view (entry not
	// journalled, own Timeout sent, abstaining, at or below the floor) does
	// not propose either -- the last gate after trigger, seal and push. The
	// block is known here, so a journalled Round-1 commitment in view to
	// this same block does not refuse it; one to another block does.
	if reason := e.productionRefusedBlockLocked(view, blockHash); reason != "" {
		noteProductionRefused(view, reason, "propose")
		return nil
	}
	// AM50: a lock kept unverified at restore is never a proposal justify
	// (the justify below is the lock), and a marked committed QC is never
	// put in an own header; once latched nothing is signed. Every chain.
	if reason := e.restoreProductionRefusedLocked(); reason != "" {
		noteRestoreProductionRefused(view, reason, "propose")
		return nil
	}

	// AM36 item 5 on the proposer's side, every mode: the justify is the
	// lock read now, and a proposal whose justify is not below its view is
	// one every receiver refuses (refuseMalformedProposal). A lock at or
	// above the view (raised by a QC that arrived without moving the view)
	// never leaves this node as a proposal: no prepare vote is journalled,
	// voting is not entered, the view times out.
	if lockView := e.roundState.LockedQC().View; lockView >= view {
		log.Warn("hotstuff: sealed block dropped — lock not below the view, the proposal would be invalid (AM36 item 5)",
			"view", view, "block", blockHash.Hex()[:12], "lockView", lockView)
		metricProductionRefused("lock_not_below_view", "propose").Inc()
		return nil
	}

	if e.roundState.Phase() != PhaseWaitingForProposal {
		log.Warn("hotstuff: sealed block dropped — phase left WaitingForProposal",
			"view", view, "phase", e.roundState.Phase(), "block", blockHash.Hex()[:12])
		return nil
	}

	// The block was built against the parent chosen when production was
	// TRIGGERED, but justifyQC below is read NOW. A QC arriving during the
	// build moves LockedQC without rotating the view or leaving this phase, so
	// the two can disagree, and the proposal would then pair a newer JustifyQC
	// with a block on an older parent. That is precisely what extendsJustify
	// refuses at vote time: every voter rejects, the view times out, the next
	// leader repeats it, and the chain stops making progress. The window is
	// wide here: blockProductionSyncGate allows a leader two blocks behind to
	// produce, and a 22,857-transaction build takes 1.6-2 s.
	//
	// The comparison catches a SECOND shape with the same test, and that one
	// has been seen live on another client: the builder returning a block that
	// does not extend the parent it was asked for, with the driver trusting the
	// payload it got back. Here the requested parent IS the LockedQC block
	// (service.go passes lq.BlockHash), so "built on the wrong parent" and "the
	// QC moved under the build" both surface as parent != justifyBlock. One
	// check, two failures.
	//
	// (The peer's live halt turned out to be the builder-trust shape, not the
	// QC race — their QC guard fired zero times. This guard was found here by
	// reading, not by reproducing theirs, and it stands on that.)
	//
	// Drop rather than propose, matching the two checks above: a timed-out view
	// is recoverable, a proposal nobody can vote for is not. Off profile 1
	// this check is skipped when either side is unknown (the leader's own
	// write path does not always report the parent before the proposal).
	// Profile 1 fails closed below: the proposal is the leader's Round-1
	// commitment, and Seal records the parent of every own block (checked
	// after the header-view rule below).
	if parent, known := e.importedParents[blockHash]; known && parent != (types.Hash{}) {
		if justifyBlock := e.roundState.LockedQC().BlockHash; justifyBlock != (types.Hash{}) && parent != justifyBlock {
			log.Warn("hotstuff: sealed block dropped — parent no longer extends the current LockedQC",
				"view", view, "block", blockHash.Hex()[:12],
				"blockParent", parent.Hex()[:12], "justifyBlock", justifyBlock.Hex()[:12])
			metricProposalStaleParent.Inc()
			return nil
		}
	}

	// S34 (docs/OPEN_ISSUES.md "A follower re-decodes..." is unrelated; see
	// the "stale-re-proposal" entry there and docs/QS_BLOCK_TIME_BUDGET.md
	// 6dj/6dk): the check above fails OPEN when importedParents[blockHash] is
	// unknown, which is the ORDINARY case for a leader's OWN sealed block --
	// rememberImported/importedParents is populated only by internal/sync's
	// import-notification call sites (catchup, block-by-hash, gossip
	// subscriber, block push), never by the leader's own local write path.
	// Round 35zzzk view 6557: the miner's sibling-suppression path
	// (internal/miner/worker.go, "suppressing divergent same-height sibling")
	// re-proposed a990bc.. -- this node's OWN already-committed block, whose
	// QC was by then the highest known -- as if it were this view's fresh
	// candidate. With importedParents empty for it, the check above let it
	// through, and justifyQC below turned out to equal blockHash itself: a
	// proposal that certifies nothing (a block cannot extend itself), which
	// every voter correctly refused (extendsJustify, "import-gated vote
	// REFUSED"), costing one view's timeout (~6s) for no reason -- the
	// correct next block was already sealed and waiting.
	//
	// This guard is unconditional (no bookkeeping to fail open on) and MUST
	// run before journalPrepareVote/EnterVoting below: rejecting here leaves
	// the phase at WaitingForProposal, so if a genuinely fresh seal for THIS
	// view arrives moments later (as it did in the incident, dropped instead
	// by the phase-left-WaitingForProposal check above because the stale
	// proposal had already consumed the phase), it still gets proposed.
	if justify := e.roundState.LockedQC(); blockHash == justify.BlockHash {
		log.Warn("hotstuff: sealed block dropped — proposal would justify itself (already-committed block re-proposed)",
			"view", view, "block", blockHash.Hex()[:12], "justifyView", justify.View)
		metricProposalSelfJustify.Inc()
		return nil
	}

	// AM38 item 6 at proposal time: on profile 1 every honest voter needs
	// justify.view < header.view <= view, and the justify is the lock read
	// NOW. The miner's re-proposal gate (ReproposalSuperseded) checked the
	// lock when it chose to re-propose a sealed block, but a QC adopted
	// since then -- a late Timeout HighQC re-certifying the parent at a
	// view >= the block's header view -- moves the lock without rotating the
	// view, and the re-proposal could then never be voted. Drop it, like
	// the stale-parent check above: the phase stays WaitingForProposal, so a
	// freshly sealed block for this view can still be proposed, and the
	// miner's gate now reports the block superseded. The producer is asked
	// once per view (OutputRebuild) for that fresh block, extending the
	// lock's block; the phase check above admits only one proposal per view.
	//
	// Own proposals only (B1, B2, B3, E6, AM38 item 6 clarification): a
	// profile-1 proposal for view carries a block this leader built and
	// sealed itself -- leader(header.view) == leader(view), the header view
	// in (justify view, view] -- for this view or an earlier view of its own
	// tenure. A block sealed by another leader (a sibling it pushed) is never
	// proposed: every honest voter refuses it (profile1HeaderViewInRange).
	// A block whose header view this node never recorded was not sealed here
	// (Seal records every own block) and is dropped too.
	if e.profile1() {
		headerView, known := e.profile1HeaderView(blockHash)
		justifyView := e.roundState.LockedQC().View
		if !known || !(justifyView < headerView && headerView <= view) || !e.profile1SameProposer(headerView, view) {
			log.Warn("hotstuff: sealed block dropped — not this leader's own block in (justify view, view] (profile 1)",
				"view", view, "block", blockHash.Hex()[:12], "headerView", headerView, "headerViewKnown", known,
				"justifyView", justifyView)
			metricProposalHeaderView.Inc()
			if e.p1RebuildView != view {
				e.p1RebuildView = view
				return e.emit(EngineOutput{Type: OutputRebuild, View: view, Hash: e.roundState.LockedQC().BlockHash})
			}
			return nil
		}
	}

	// Profile 1: the extends rule on the leader's own block fails closed
	// (profile1OwnBlockExtendsLock), before any Round-1 commitment.
	if e.profile1() && !e.profile1OwnBlockExtendsLock(view, blockHash) {
		metricProposalStaleParent.Inc()
		return nil
	}

	// The proposal is signed over the SAME message as a Round 1 vote
	// (SigningMessage(view, blockHash)) and the leader immediately self-votes
	// with it, so proposing IS a vote commitment. Journal it before anything is
	// signed or broadcast; if the journal fails we must not propose at all —
	// the view times out and another leader takes over, which is recoverable,
	// whereas an unjournalled commitment is not.
	if e.voteRefusedAfterTimeout(view, "propose") {
		log.Warn("hotstuff: sealed block dropped — own timeout sent for this view (E7a) or AM43 vote floor",
			"view", view, "block", blockHash.Hex()[:12])
		return nil
	}
	// One Round-1 commitment per view: a proposal for view is signed over
	// the vote message, so a node that already holds a vote in view (its
	// own earlier proposal, or one restored from the journal after a
	// restart) never signs a second, different block for it. The same
	// block falls through (the journal merge accepts the same hash).
	if voted, ok := e.roundState.VotedHashInView(view); ok && voted != blockHash {
		log.Warn("hotstuff: sealed block dropped — already committed to another block in this view",
			"view", view, "block", blockHash.Hex()[:12], "voted", voted.Hex()[:12])
		metricProductionRefused("voted_other_block", "propose").Inc()
		return nil
	}
	// Committed-head vote rule: the proposal is the leader's Round-1
	// commitment, so its block must extend this node's committed head. A
	// refuse or a wait drops it before anything is journalled or signed.
	if !e.committedHeadAllowsOwn(view, blockHash, e.roundState.LockedQC().BlockHash, "propose") {
		log.Warn("hotstuff: sealed block dropped — it does not (yet) extend this node's committed head",
			"view", view, "block", blockHash.Hex()[:12])
		return nil
	}
	if err := e.journalPrepareVote(view, blockHash); err != nil {
		return voteOrderAbstain(err)
	}

	// S19 (6co): this node is proposing blockHash as leader for view -- record
	// it so advanceToView can release a write latch waiting on
	// journalCommitVote for THIS hash if the view is abandoned (a timeout)
	// before that ever runs. No-op when the switch is off, matching every
	// other leaderWriteAfterJournalEnabled call site.
	if leaderWriteAfterJournalEnabled {
		e.selfProposalHash = blockHash
	}

	justifyQC := e.roundState.LockedQC().Clone()
	message := e.proposalSigningMessage(view, blockHash)
	signature, err := e.signLocked(message)
	if err != nil {
		log.Error("hotstuff: not proposing, signing is latched (AM50)", "view", view, "err", err)
		return nil
	}
	piggybacked := e.previousPrepareQC
	e.previousPrepareQC = nil

	proposal := &Proposal{
		View:       view,
		BlockHash:  blockHash,
		JustifyQC:  justifyQC,
		Proposer:   e.myIndex,
		Signature:  signature.Marshal(),
		PrepareQC:  piggybacked,
		TxRootHash: txRootHash,
	}

	vs := e.validatorSet()
	e.voteCollector = NewVoteCollector(view, blockHash, vs.Len())
	e.commitCollector = NewVoteCollector(view, blockHash, vs.Len())
	e.roundState.EnterVoting()

	// Leader self-votes (GossipSub doesn't deliver back to sender).
	if leaderSig, err := e.signLocked(e.voteSigningMessage(view, blockHash)); err == nil && e.voteCollector != nil {
		_ = e.voteCollector.AddVote(e.myIndex, leaderSig)
	}

	now := time.Now()
	e.viewTiming.ProposalSent = &now
	e.viewTiming.BlockHash = blockHash // S75: correlates with "miner: block timeline"

	if err := e.emit(EngineOutput{
		Type: OutputBroadcast,
		Message: &ConsensusMsg{
			Type:    MsgProposal,
			Payload: proposal,
		},
	}); err != nil {
		return err
	}
	// S75 (docs/QS_WIN2_RESIDUAL.md): "proposal handed to network" -- the
	// microsecond timestamp also rides in "hotstuff view timing"'s us=...
	// JSON (ProposalSent), this line exists for the case a view never
	// commits (publishCommittedTiming only fires on commit).
	log.Info("hotstuff: proposal broadcast", "view", view, "blockHash", blockHash.Hex(), "justifyView", proposal.JustifyQC.View, "tUs", now.UnixMicro())

	// Same-leader speculative build: with a leader tenure above one this
	// node also leads view+1, and the vote-time hint never fires for its
	// own block (a leader does not import what it built). Advise the
	// producer now; it waits for the block to persist, then builds view+1
	// on its post-state while the followers import it (round 35l: without
	// this, tenure views proposed in 363-528 ms like rotation views, all
	// twenty builds "triggered (leader view)", none a speculative hit).
	if LeaderForView(view+1, vs) == e.myIndex {
		_ = e.emit(EngineOutput{Type: OutputSpeculativeBuild, View: view + 1, Hash: blockHash})
	}

	// A consecutive leader self-voted above instead of going through
	// sendVote, so it needs the same advisory build hint as a follower.
	e.hintNextBuild(view, blockHash)

	// Check if quorum already reached (single-validator scenario).
	return e.tryFormPrepareQC()
}

// refuseMalformedProposal is AM36 item 5 for a Proposal, on every chain
// (profile 1, legacy, legacy two-phase): a proposal whose justify QC is not
// for an earlier view than the proposal (justify.view >= proposal.view) is
// malformed whatever this node's state. An honest leader never builds one:
// its justify is its lock, and a QC for view v exists only after the
// single proposal of v. It is refused before anything in it is acted on:
// no vote, no vote journal, no proposal record, no buffering for a later
// view, no lock-only update. Its justify QC alone then goes to
// jumpToRejectedProposalQC (rule A). processMessage runs it before the
// future/stale gating, processProposal again on entry (replayed buffered
// messages enter there). Block headers are a separate rule: the legacy
// VerifyHeader still accepts a header QC at the header's own view (the
// header view is the build view, and stored history must keep verifying).
// Caller must hold e.mu.
func (e *ConsensusEngine) refuseMalformedProposal(p *Proposal) error {
	if p == nil {
		return nil
	}
	if err := checkProposalJustifyView(p); err != nil {
		metricProposalRefused("justify_not_below_view").Inc()
		log.Debug("proposal REFUSED, justify QC not below the proposal view (AM36 item 5)",
			"view", p.View, "justifyView", p.JustifyQC.View, "proposer", p.Proposer, "blockHash", p.BlockHash)
		if jErr := e.jumpToRejectedProposalQC(&p.JustifyQC, p.View); jErr != nil {
			return jErr
		}
		return &InvalidQCError{View: p.View, Reason: err.Error()}
	}
	// A view-0 justify is exempt from the signature check, so on profile 1 it
	// must be exactly the genesis QC (zero hash, no signature bytes, no signer
	// bitmap), whose block must extend genesis (profile1ExtendsGenesis);
	// anything else would name a parent that no certificate vouches for. The
	// Rust clients keep a placeholder signature in memory only and send the
	// same empty form.
	if qc := &p.JustifyQC; e.profile1() && qc.View == 0 && !isCanonicalGenesisQC(qc) {
		metricProposalRefused("justify_view0_not_genesis").Inc()
		log.Debug("proposal REFUSED, view-0 justify is not the genesis QC",
			"view", p.View, "justifyBlock", qc.BlockHash, "proposer", p.Proposer, "blockHash", p.BlockHash)
		return &InvalidQCError{View: p.View, Reason: "view-0 justify is not the genesis QC"}
	}
	return nil
}

// jumpToRejectedProposalQC is rule A (as amended by AM48, n42-52
// 2026-12-09) for the justify QC of a proposal refused by
// refuseMalformedProposal: once the QC verifies against the committee
// that governs it (verifyJumpQC, either domain, as a Timeout's or
// NewView's high QC) it goes through adoptQC like a standalone QC. Above
// the current view it enters qc.view + 1. At or below the view it raises
// the lock in place when above it, with no view move and c kept: the
// carrier is for a view <= the QC's, so a QC of the current view is
// raised in place (AM48 1.2). The equal case matters: the public
// PrepareQC(v) wrapped by anyone in a proposal for v with justify v must
// not pull a node in v's commit round to v+1 (resetting the
// consecutive-timeout count and abandoning the round). A QC that does not
// verify is ignored. The stateless ingress drops (the consensus topic
// validator's Reject, processConsensusMsg) discard the whole message, this
// QC included, before the engine. Caller must hold e.mu.
func (e *ConsensusEngine) jumpToRejectedProposalQC(qc *QuorumCertificate, proposalView ViewNumber) error {
	if qc == nil || qc.View == 0 || !certViewValid(qc.View) ||
		(qc.View <= e.roundState.CurrentView() && qc.View <= e.roundState.LockedQC().View) {
		return nil
	}
	if err := e.verifyJumpQC(qc, MsgProposal); err != nil {
		log.Debug("refused proposal: justify QC does not verify, ignored", "qcView", qc.View, "err", err)
		return nil
	}
	_, err := e.qcViewJump(qc, adoptSrc{name: "refused-proposal-justify", carrierView: proposalView})
	return err
}

// processProposal processes a proposal from the leader. receivedAt is S14's
// diagnostic arrival stamp (zero unless N42_CONTENTION_DIAG=1); tLocked is
// taken here, the first line that runs once e.mu is held for this message.
// The deferred recording covers every return path (safety-rule rejection,
// bad signature, etc.), not just the success path.
func (e *ConsensusEngine) processProposal(proposal *Proposal, mt msgTiming) error {
	if contentionDiagEnabled && !mt.arrive.IsZero() {
		tLocked := time.Now()
		defer func() {
			tDone := time.Now()
			e.viewTiming.Contention.proposalLockWait = tLocked.Sub(mt.arrive)
			e.viewTiming.Contention.proposalWork = tDone.Sub(tLocked)
			e.viewTiming.Contention.proposalLockWaitOK = true
			e.viewTiming.Contention.proposalWorkOK = true
		}()
	}
	// AM36 item 5, every mode: before anything in the proposal is used
	// (also covers a buffered proposal replayed by advanceToView).
	if err := e.refuseMalformedProposal(proposal); err != nil {
		return err
	}
	view := e.roundState.CurrentView()

	if proposal.View != view {
		return &ViewMismatchError{Current: view, Received: proposal.View}
	}
	if !certViewValid(view) {
		return &InvalidQCError{View: view, Reason: errCertViewOverflow}
	}

	expectedLeader := e.LeaderForView(view, e.validatorSet())
	if proposal.Proposer != expectedLeader {
		return &InvalidProposerError{View: view, Expected: expectedLeader, Actual: proposal.Proposer}
	}

	// Verify proposer's BLS signature.
	pk, err := e.validatorSet().GetPublicKey(proposal.Proposer)
	if err != nil {
		return err
	}
	msg := e.proposalSigningMessage(view, proposal.BlockHash)
	if !VerifyBLSSignature(proposal.Signature, pk, msg) {
		return &InvalidSignatureError{View: view, ValidatorIndex: proposal.Proposer}
	}

	// Proposal equivocation (M3d): a second, different proposal signed by
	// this view's leader is evidence and is refused -- no vote, no execution
	// request, no state change -- whatever order the two arrive in.
	if e.observeProposal(proposal, pk, msg) {
		return nil
	}

	// Verify justify_qc aggregate BLS signature (genesis QC is exempt).
	if proposal.JustifyQC.View > 0 {
		if vErr := e.verifyQCAnyDomainWithSet(&proposal.JustifyQC, e.resolveQCValidatorSet(proposal.JustifyQC.View, len(proposal.JustifyQC.Signers))); vErr != nil {
			warnRefusal(refuseInvalid, "rejecting proposal with invalid justify_qc",
				"view", view, "proposer", proposal.Proposer, "err", vErr)
			return vErr
		}
	}

	// HotStuff-2 safety rule.
	if !e.roundState.IsSafeToVote(&proposal.JustifyQC) {
		return &SafetyViolationError{
			QCView:     proposal.JustifyQC.View,
			LockedView: e.roundState.LockedQC().View,
		}
	}

	// Tail-fork detection: if the proposal's JustifyQC skips a view where
	// we have a QC (the previous leader produced a valid block but the
	// current leader is ignoring it), log a warning. A full Carry protocol
	// mitigation would require validators to send recent votes to the
	// incoming leader, but detection alone is valuable for monitoring.
	if proposal.JustifyQC.View+1 < view && e.roundState.LockedQC().View == view-1 {
		log.Warn("potential tail-fork: proposal skips previous view QC",
			"view", view, "justifyQC.view", proposal.JustifyQC.View,
			"lockedQC.view", e.roundState.LockedQC().View,
			"proposer", proposal.Proposer)
	}

	if _, err := e.adoptQC(&proposal.JustifyQC, adoptSrc{name: "proposal-justify", carrierView: view, quiet: true}); err != nil {
		return err
	}

	// Process piggybacked PrepareQC (chained mode).
	if proposal.PrepareQC != nil {
		if vErr := e.verifyQCWithSet(proposal.PrepareQC, e.resolveQCValidatorSet(proposal.PrepareQC.View, len(proposal.PrepareQC.Signers))); vErr == nil {
			// AM48 1.2: a piggybacked PrepareQC above the view enters
			// qc.view + 1; this proposal is then for a view the node left.
			if moved, err := e.adoptQC(proposal.PrepareQC, adoptSrc{name: "proposal-prepareqc", carrierView: view, quiet: true}); err != nil || moved {
				return err
			}
		} else {
			warnRefusal(refuseInvalid, "rejected invalid piggybacked PrepareQC", "view", view, "err", vErr)
		}
	}

	// Baby Raptr: track data availability commitment for post-import verification.
	// The TxRootHash is included in the proposal so that validators can verify
	// transaction data availability after block import.
	// TxRootHash is not covered by the proposer's signature, and a relay
	// may change it in a copy. Copies of one signed proposal that disagree
	// on it cancel the expectation (kept as zero, which skips the check):
	// a bad root then cannot fail the genuine block at import, it can only
	// turn this optional check off for the block.
	if prev, seen := e.pendingTxRoots[proposal.BlockHash]; seen {
		if prev != proposal.TxRootHash {
			e.pendingTxRoots[proposal.BlockHash] = types.Hash{}
		}
	} else if proposal.TxRootHash != (types.Hash{}) && len(e.pendingTxRoots) < MaxImportedBlocks {
		e.pendingTxRoots[proposal.BlockHash] = proposal.TxRootHash
	}

	e.roundState.EnterVoting()
	now := time.Now()
	e.viewTiming.ProposalReceived = &now
	e.viewTiming.BlockHash = proposal.BlockHash // S75: correlates with "miner: block timeline"

	// Request block execution.
	if err := e.emit(EngineOutput{Type: OutputExecuteBlock, View: view, Hash: proposal.BlockHash}); err != nil {
		return err
	}

	// Double-vote prevention: only send one Round 1 vote per view.
	if e.roundState.HasVotedInView(view) {
		log.Debug("suppressing duplicate prepare vote", "view", view)
		return nil
	}
	// E7a: no Round-1 vote in a view this node already sent a Timeout for.
	// The block is still executed (above): it is typically re-proposed.
	if e.voteRefusedAfterTimeout(view, "prepare") {
		return nil
	}

	// v1.3.1 G3: the FIRST justify accepted for the view is kept. The
	// proposal signature covers (view, block) only, so a relayed repeat of
	// the same signed proposal may carry another justify; it must not
	// overwrite what the extends rule and the AM38 item 6 range check
	// (pendingJustifyBlocks/Views) were evaluated against. A repeat with
	// another justify (verified and safe, above) is kept as an alternative:
	// a copy with a valid stale justify that arrived first would otherwise
	// fail the extends rule and shut out the genuine one (AM48 step 2,
	// second review, finding 1). The kept justify is replaced only by the
	// one whose block is the proposed block's recorded parent
	// (promoteJustify), which is the only justify the extends rule passes.
	if _, seen := e.pendingJustifyBlocks[view]; seen && e.pendingProposals[view] == proposal.BlockHash {
		e.noteJustifyAlt(view, proposal.JustifyQC.View, proposal.JustifyQC.BlockHash)
		if !e.promoteJustify(view) {
			log.Debug("repeat proposal: keeping the first justify", "view", view, "blockHash", proposal.BlockHash)
			return nil
		}
	} else {
		e.pendingProposals[view] = proposal.BlockHash
		e.pendingJustifyBlocks[view] = proposal.JustifyQC.BlockHash
		if e.pendingJustifyViews == nil {
			e.pendingJustifyViews = make(map[ViewNumber]ViewNumber)
		}
		e.pendingJustifyViews[view] = proposal.JustifyQC.View
		delete(e.pendingJustifyAlts, view)
	}

	// S26 (docs/OPEN_ISSUES.md "A quorum-committed block that no node
	// stored", round 35zzzg): two-phase mode used to vote here immediately,
	// gated only on "extendsJustify if the block happens to be already
	// imported" -- which is essentially never true this early (a Proposal
	// always arrives before the deferred-execution check or the full import
	// completes), so the extends-rule was skipped on the common path. Round 1
	// still only needs the CHEAP, non-executing guarantee ("static
	// validation": CheckDeferredBlock via EventBlockChecked) -- the execution
	// guarantee is Round 2's job either way (processPrepareQC / deferredAttested)
	// -- so two-phase mode now shares the exact same checked/imported gate as
	// import-gated voting below, with extendsJustify enforced every time the
	// block's real parent becomes known instead of only when it happens to be
	// known already.

	// Import-gated voting (NOT optimistic): vote only once the block is imported
	// locally, so a CommitQC proves a quorum actually holds the block — not just
	// its hash. This couples view progress to block propagation; the head can only
	// advance as fast as blocks reach a quorum, which is what stops the engine
	// from spinning thousands of views ahead of the chain. If the block is already
	// imported (a direct push arrived before the Proposal), vote now; otherwise
	// defer until EventBlockImported fires onBlockImported, which casts the vote.
	// Profile 1 (A13, AM19, AM23): Round 1 only through tryDeferredVote,
	// which requires the vote-time check; an import alone does not pass the
	// B4 clock bound.
	if e.importedBlocks[proposal.BlockHash] && !e.profile1() {
		if !e.extendsJustify(view, proposal.BlockHash) {
			return nil // extends-rule violation logged; do not vote
		}
		// G4 at cast time: a G3 swap may have put an earlier copy's justify
		// in place, accepted while the lock was lower.
		if !e.deferredVoteSafe(view) {
			return nil
		}
		log.Info("import-gated vote: block already imported, voting now", "view", view, "blockHash", proposal.BlockHash)
		if err := e.journalPrepareVote(view, proposal.BlockHash); err != nil {
			return voteOrderAbstain(err) // abstain: refused or not durable
		}
		return e.sendVote(view, proposal.BlockHash)
	}
	if voted, err := e.tryHeaderVote(view); voted || err != nil {
		return err
	}
	if voted, err := e.tryDeferredVote(view); voted || err != nil {
		return err
	}
	log.Info("import-gated vote: deferring until block imported",
		"view", view, "blockHash", proposal.BlockHash)
	return nil
}

// tryHeaderVote casts the Round 1 prepare vote once this view's pending
// proposal's HEADER is known (S31, docs/QS_BLOCK_TIME_BUDGET.md 6dg/6dh):
// extendsJustify only ever reads the block's parent hash, which is a header
// field, so it can be evaluated well before CheckDeferredBlock's own
// per-transaction structural check completes (that check still gates Round
// 2 unchanged, via deferredAttested/checkedBlocks). Two-phase mode only --
// import-gated (non-two-phase) voting keeps its own documented guarantee
// ("vote only once the block is imported locally") and never takes this
// path. Returns whether it voted.
func (e *ConsensusEngine) tryHeaderVote(view ViewNumber) (bool, error) {
	// Profile 1 (AM19, AM23): a header alone never carries Round 1.
	if !e.twoPhaseVote || e.profile1() {
		return false, nil
	}
	pending, ok := e.pendingProposals[view]
	if !ok || e.roundState.HasVotedInView(view) {
		return false, nil
	}
	// The header-known map entry must be a REAL, positively-known parent --
	// extendsJustify still passes a zero (genesis) justify off profile 1, and
	// that pass must not be mistaken for a checked header here, or a
	// proposal whose header has not arrived yet would vote blind.
	if parent, known := e.importedParents[pending]; !known || parent == (types.Hash{}) {
		return false, nil
	}
	if !e.extendsJustify(view, pending) {
		return false, nil // extends-rule violation logged; do not vote
	}
	if !e.deferredVoteSafe(view) { // v1.3.1 G4
		return false, nil
	}
	if e.voteRefusedAfterTimeout(view, "prepare") { // E7a
		return false, nil
	}
	if err := e.journalPrepareVote(view, pending); err != nil {
		return false, voteOrderAbstain(err) // abstain: refused or not durable
	}
	log.Info("header vote: block header known and extends its JustifyQC block, voting",
		"view", view, "blockHash", pending, "tMs", time.Now().UnixMilli())
	return true, e.sendVote(view, pending)
}

// tryDeferredVote casts the prepare vote for view's pending proposal under
// deferred execution: the block was checked (EventBlockChecked) and its
// parent -- the JustifyQC block -- is imported. Returns whether it voted.
//
// Profile 1 additionally requires this node's own successful execution of
// the block itself (p1Round1Executed). Every arrival order reaches this
// function: the proposal (processProposal), the check (onBlockChecked), the
// import notice (onBlockImportedAt) and the AM42 catch-up (tryStandingVote),
// so the vote is cast exactly once, by whichever of them completes the gate.
func (e *ConsensusEngine) tryDeferredVote(view ViewNumber) (bool, error) {
	e.promoteJustify(view)
	pending, ok := e.pendingProposals[view]
	if !ok || !e.checkedBlocks[pending] || e.roundState.HasVotedInView(view) {
		return false, nil
	}
	// S26: a zero-hash justify (the genesis QC, view 0 -- unlocked, nothing
	// committed yet) has no real parent to wait for; treat it the same way
	// extendsJustify itself already fails open for a zero justify, instead of
	// blocking forever on "genesis imports". Any non-zero justify still must
	// be imported before this attestation is trusted.
	justify, ok := e.pendingJustifyBlocks[view]
	if !ok || (justify != (types.Hash{}) && !e.importedBlocks[justify]) {
		return false, nil
	}
	if e.profile1() {
		// Profile 1: the parent must be positively known, so the extends
		// rule below never takes its fail-open branch.
		if parent, known := e.importedParents[pending]; !known || parent == (types.Hash{}) {
			return false, nil
		}
		// AM38 item 6: justify.view < header.view <= view.
		if !e.profile1HeaderViewInRange(view, pending) {
			return false, nil
		}
		// P1 backstop: a block that passes the check but fails execution
		// must never collect a PrepareQC.
		if !e.p1Round1Executed(pending) {
			return false, nil
		}
	}
	if !e.extendsJustify(view, pending) {
		return false, nil // extends-rule violation logged; do not vote
	}
	if !e.deferredVoteSafe(view) { // v1.3.1 G4
		return false, nil
	}
	if e.voteRefusedAfterTimeout(view, "prepare") { // E7a: pending vote dropped
		return false, nil
	}
	if err := e.journalPrepareVote(view, pending); err != nil {
		return false, voteOrderAbstain(err) // abstain: refused or not durable
	}
	log.Info("deferred vote: block checked and parent imported, voting", "view", view, "blockHash", pending, "tMs", time.Now().UnixMilli())
	return true, e.sendVote(view, pending)
}

// p1Round1Executed is the profile-1 Round-1 execution gate (P1 backstop: a
// block that passes the check but fails execution must never collect a
// PrepareQC). A member sends its prepare vote only once the includability
// check passed (checkedBlocks) AND this node has itself executed and
// imported the block here (executedBlocks). The rule stays until an
// explicit decision removes it.
//
// "Executed here" is the executed notice only: Service.NotifyBlockExecuted,
// which the blockchain's executed hook calls from insertChain the moment
// the block's execution and state-root validation succeeded (before the
// write). It is NOT importedBlocks: an import notice may be derived from an
// applied marker (the stored-block paths of block push and gossip, or the
// recovery mark), and a snapshot join writes the applied marker for its
// pivot without executing it. Neither ever sets executedBlocks.
//
// Round 1 needs successful execution only, not durability; durability stays
// Round 2's requirement (commitVoteAttested, AM35). A block whose import
// fails never gets the executed notice; onBlockRejected and
// DropUnwoundImports withdraw a record.
//
// The leader's own block never passes through this gate: the leader's
// Round-1 vote is the self-vote in onBlockReady, which runs on
// NotifyBlockSealed after the miner executed the block while building it.
//
// executedBlocks is in memory: after a restart a block executed before the
// crash gets no new executed notice, and the member abstains in that view
// (accepted; it votes normally from the next view).
func (e *ConsensusEngine) p1Round1Executed(blockHash types.Hash) bool {
	return e.executedBlocks[blockHash]
}

// rememberExecuted records the executed notice of a block (profile 1 only;
// other chains keep no record). Bounded FIFO like importedBlocks. Caller
// must hold e.mu.
func (e *ConsensusEngine) rememberExecuted(h types.Hash) {
	if !e.profile1() || e.executedBlocks[h] {
		return
	}
	if len(e.executedFIFO) >= MaxImportedBlocks {
		var oldest types.Hash
		oldest, e.executedFIFO = e.evictOldest(e.executedFIFO)
		delete(e.executedBlocks, oldest)
	}
	e.executedBlocks[h] = true
	e.executedFIFO = append(e.executedFIFO, h)
}

// forgetExecuted drops a block's executed record (a rejection or an
// unwind). Caller must hold e.mu.
func (e *ConsensusEngine) forgetExecuted(h types.Hash) bool {
	if !e.executedBlocks[h] {
		return false
	}
	delete(e.executedBlocks, h)
	for i, x := range e.executedFIFO {
		if x == h {
			e.executedFIFO = append(e.executedFIFO[:i], e.executedFIFO[i+1:]...)
			break
		}
	}
	return true
}

// deferredVoteSafe (v1.3.1 G4, AM44 item 3) re-runs the HotStuff-2 voting
// rule for a Round-1 vote cast after processProposal returned (a held vote:
// header, check or import gated) against the CURRENT lock. processProposal
// checked IsSafeToVote at arrival; a QC adopted since may have moved the
// lock. The rule is HotStuff-2's rank rule (justify.view >= lock.view) plus,
// at cast time only, the classic safe extends clause: vote if
// justify.view >= lock.view OR the proposed block extends the lock block.
// processProposal keeps the rank rule alone, as in the paper; the extends
// clause matters here because the lock can move onto the voted block itself
// after the proposal was accepted. "Extends" is decided only
// from hash links: the lock block is the proposed block itself, its justify
// block, or an ancestor reached through importedParents (the recorded parent
// of each block). Heights are never used; with the ancestry unknown only the
// two equality cases and the view rule remain. Without a recorded justify a
// profile-1 engine refuses; the legacy engine keeps its old pass. Caller
// must hold e.mu.
func (e *ConsensusEngine) deferredVoteSafe(view ViewNumber) bool {
	lock := e.roundState.LockedQC()
	jv, ok := e.pendingJustifyViews[view]
	if !ok {
		return !e.profile1() // legacy: the extends rule decides
	}
	if jv >= lock.View {
		return true
	}
	if e.extendsLockBlock(view, lock.BlockHash) {
		return true
	}
	if e.g4RefusedView != view {
		e.g4RefusedView = view
		metricVoteRefused("lock_moved", "prepare").Inc()
		log.Warn("held prepare vote DROPPED: the lock moved above the proposal's justify to a block it does not extend",
			"view", view, "justifyView", jv, "lockView", lock.View, "lockBlock", lock.BlockHash)
	}
	return false
}

// extendsLockBlock reports whether view's pending proposal is, or descends
// by hash links from, lockBlock: equal to the proposed block or its justify
// block, or found walking importedParents up from the proposed block. The
// walk is bounded by MaxImportedBlocks and stops at the first unknown
// parent. Caller must hold e.mu.
func (e *ConsensusEngine) extendsLockBlock(view ViewNumber, lockBlock types.Hash) bool {
	if lockBlock == (types.Hash{}) {
		return false
	}
	pending, ok := e.pendingProposals[view]
	if !ok {
		return false
	}
	if lockBlock == pending || lockBlock == e.pendingJustifyBlocks[view] {
		return true
	}
	h := pending
	for i := 0; i < MaxImportedBlocks; i++ {
		parent, known := e.importedParents[h]
		if !known || parent == (types.Hash{}) {
			return false
		}
		if parent == lockBlock {
			return true
		}
		h = parent
	}
	return false
}

// deferredAttested reports whether this node's execution guarantee for a block
// is met the deferred way: it checked the block (the header carries this node's
// own result of the parent, and the transactions are includable against that
// post-state) and it has imported the parent. A CommitQC over such votes proves
// a quorum executed the parent and validated this block, which is the guarantee
// deferred execution moves one block back. Without this the Round-2 gate waits
// for the block's own import and the cycle stays import-bound -- 35zzq measured
// the same 1.33 s block time as the round without deferred execution.
//
// Profile 1 (A13, AM19, AM23): never; the CommitVote waits for this node's
// own execution of the block (importedBlocks), not for its parent's.
func (e *ConsensusEngine) deferredAttested(blockHash types.Hash) bool {
	if e.profile1() || !e.checkedBlocks[blockHash] {
		return false
	}
	parent, ok := e.importedParents[blockHash]
	return ok && parent != (types.Hash{}) && e.importedBlocks[parent]
}

// commitVoteAttested is the Round-2 gate: whether this node may send its
// commit vote for blockHash. Outside profile 1 that is the block's import
// (the early executed notice counts) or the deferred-execution attestation.
//
// Profile 1 (AM35): the block must be imported AND its write durable — the
// early executed notice alone is not enough. Durability of the block covers
// its ancestors: a block is executed and written only on top of its applied
// parent (insertChain future-queues an unknown ancestor; the leader seal
// checks the applied marker), every block's write is one chaindata MDBX
// transaction holding block, state and applied marker, and profile 1 refuses
// N42_MDBX_SYNC, so each commit is fsynced in order and a durable child
// implies durable ancestors.
func (e *ConsensusEngine) commitVoteAttested(blockHash types.Hash) bool {
	if e.profile1() {
		return e.importedBlocks[blockHash] && !e.notDurable[blockHash]
	}
	return e.importedBlocks[blockHash] || e.deferredAttested(blockHash)
}

// castHeldCommitVoteIfAttested fires a parked Round-2 vote once its block is
// attested (imported, or checked with the parent imported). gate names which
// caller/condition is releasing it -- "own-import" | "parent-import" |
// "checked" (see contentionStamps.commitVoteGate) -- recorded only when the
// vote was actually held; ignored otherwise.
func (e *ConsensusEngine) castHeldCommitVoteIfAttested(blockHash types.Hash, gate string) {
	if !e.twoPhaseVote || e.pendingCommitQC == nil || e.pendingCommitQC.BlockHash != blockHash {
		return
	}
	if !e.commitVoteAttested(blockHash) {
		return
	}
	held := e.pendingCommitQC
	if held.View != e.roundState.CurrentView() {
		e.dropHeldCommitQC("held-prepareqc-stale")
		return
	}
	e.pendingCommitQC = nil
	if contentionDiagEnabled {
		e.viewTiming.Contention.commitVoteGate = gate
	}
	// v1.3.1 G1: the held vote is this leader's own (tryFormPrepareQC).
	if e.prepareQC != nil && e.prepareQC.View == held.View && e.prepareQC.BlockHash == blockHash &&
		e.isLeader(e.myIndex, held.View, e.validatorSet()) {
		if err := e.castLeaderSelfCommitVote(held); err != nil {
			log.Debug("two-phase held leader commit vote failed", "err", err)
		}
		return
	}
	log.Info("two-phase vote: casting held commit vote", "view", held.View, "blockHash", blockHash,
		"deferred", !e.importedBlocks[blockHash], "tMs", time.Now().UnixMilli())
	if err := e.processPrepareQC(held, msgTiming{}); err != nil {
		log.Debug("two-phase held commit vote failed", "err", err)
		// v1.3.1c: a failure before the vote was recorded (the journal
		// write) must not lose it: restore the hold so the next import
		// notice retries. HasCommitVotedInView keeps it at most once, and
		// a timeout or view change still drops the hold as usual.
		if e.pendingCommitQC == nil && e.roundState.CurrentView() == held.View &&
			!e.roundState.HasCommitVotedInView(held.View) && !e.roundState.TimedOutInView(held.View) {
			e.pendingCommitQC = held
		}
	}
}

// onBlockChecked records a block the service verified under deferred
// execution and votes for it if its parent is already imported.
func (e *ConsensusEngine) onBlockChecked(blockHash types.Hash, parentHash types.Hash) error {
	if !e.checkedBlocks[blockHash] {
		if len(e.checkedFIFO) >= MaxImportedBlocks {
			oldest := e.checkedFIFO[0]
			e.checkedFIFO = e.checkedFIFO[1:]
			delete(e.checkedBlocks, oldest)
			if !e.importedBlocks[oldest] {
				delete(e.importedParents, oldest) // recorded here for the extends-check only
			}
		}
		e.checkedBlocks[blockHash] = true
		e.checkedFIFO = append(e.checkedFIFO, blockHash)
	}
	if parentHash != (types.Hash{}) {
		e.importedParents[blockHash] = parentHash // the extends-check reads it
		e.recordCommittedHeadParent(blockHash, parentHash)
	}
	_, err := e.tryDeferredVote(e.roundState.CurrentView())
	e.castHeldCommitVoteIfAttested(blockHash, "checked")
	e.retryCommittedHeadWaits("checked")
	return err
}

// onBlockHeaderKnown records a block's parent as soon as its HEADER is known
// (S31, docs/QS_BLOCK_TIME_BUDGET.md 6dg/6dh) -- well before
// CheckDeferredBlock's own per-transaction check completes, and possibly
// before the body's transactions have even finished decoding. This does NOT
// set checkedBlocks: Round 2's execution guarantee (deferredAttested) is
// completely unaffected and still requires the real check. Bounded by its
// own FIFO, since a block may arrive here without ever being checked or
// imported (a stale/abandoned header) and must not pin importedParents
// forever; an entry already tracked by checkedBlocks/importedBlocks is left
// alone by this FIFO's own eviction, matching checkedFIFO's existing guard.
func (e *ConsensusEngine) onBlockHeaderKnown(blockHash, parentHash types.Hash, _ uint64) error {
	if parentHash == (types.Hash{}) {
		return nil // nothing to record; the extends rule waits for a real parent
	}
	if _, known := e.importedParents[blockHash]; !known {
		if len(e.headerKnownFIFO) >= MaxImportedBlocks {
			oldest := e.headerKnownFIFO[0]
			e.headerKnownFIFO = e.headerKnownFIFO[1:]
			if !e.checkedBlocks[oldest] && !e.importedBlocks[oldest] {
				delete(e.importedParents, oldest)
			}
		}
		e.headerKnownFIFO = append(e.headerKnownFIFO, blockHash)
	}
	e.importedParents[blockHash] = parentHash
	e.recordCommittedHeadParent(blockHash, parentHash)
	_, err := e.tryHeaderVote(e.roundState.CurrentView())
	e.retryCommittedHeadWaits("header")
	return err
}

// processPrepareQC processes a PrepareQC from the leader.
// processPrepareQC processes an incoming PrepareQC and, once the two-phase
// gate is satisfied, sends the Round 2 commit vote. receivedAt is S14's
// diagnostic arrival stamp for a FRESH message; it is zero when this call is
// a held-vote release re-entry from castHeldCommitVoteIfAttested, in which
// case the original arrival's lockWait/work/arrival were already recorded on
// first entry and must not be overwritten here.
func (e *ConsensusEngine) processPrepareQC(pqc *PrepareQCMsg, mt msgTiming) error {
	if contentionDiagEnabled && !mt.arrive.IsZero() {
		tLocked := time.Now()
		e.viewTiming.Contention.prepareQCArrival = mt.arrive
		defer func() {
			tDone := time.Now()
			e.viewTiming.Contention.prepareQCLockWait = tLocked.Sub(mt.arrive)
			e.viewTiming.Contention.prepareQCWork = tDone.Sub(tLocked)
			e.viewTiming.Contention.prepareQCLockWaitOK = true
			e.viewTiming.Contention.prepareQCWorkOK = true
		}()
		// S17: receiver-side t_rx->t_arrive for the one PrepareQC message
		// this view. First arrival wins; a duplicate via the OTHER
		// transport ("gossip is always sent" regardless of Rotor's own
		// success, service.go) only flips Via to "both" and counts as a
		// dup, never overwriting the first timing.
		if !mt.rx.IsZero() {
			rx := &e.viewTiming.Contention.rx
			if !rx.seenPrepareQC {
				rx.seenPrepareQC = true
				rx.pqcRx2Arr = mt.arrive.Sub(mt.rx)
				if rx.pqcRx2Arr < 0 {
					rx.pqcRx2Arr = 0
				}
				rx.pqcRxAtMs = mt.rx.UnixMilli()
				rx.pqcVia = mt.via
				rx.pqcOK = true
			} else {
				rx.dupN++
				if rx.pqcVia != "" && rx.pqcVia != mt.via {
					rx.pqcVia = "both"
				}
			}
		}
	}
	view := e.roundState.CurrentView()

	if pqc.View != view {
		return &ViewMismatchError{Current: view, Received: pqc.View}
	}

	// The aggregate signs the inner QC, while the commit vote below signs the
	// envelope. Bind them before verifying BLS or changing any consensus state:
	// a valid old QC must not authorize a vote for a substituted view or block.
	if pqc.QC.View != pqc.View {
		return &ViewMismatchError{Current: pqc.View, Received: pqc.QC.View}
	}
	if pqc.QC.BlockHash != pqc.BlockHash {
		return &BlockHashMismatchError{Expected: pqc.BlockHash, Got: pqc.QC.BlockHash}
	}

	if err := e.verifyQCWithSet(&pqc.QC, e.resolveQCValidatorSet(pqc.QC.View, len(pqc.QC.Signers))); err != nil {
		return err
	}

	// Double-vote prevention: only send one Round 2 commit vote per view.
	if e.roundState.HasCommitVotedInView(view) {
		log.Debug("suppressing duplicate commit vote", "view", view)
		return nil
	}
	// E7a: no CommitVote in a view this node already sent a Timeout for,
	// and the QC is not held for later. It is verified above, so it still
	// raises the lock (AM38 item 1, v1.3.1 G2(a)); no vote is cast.
	if e.voteRefusedAfterTimeout(view, "commit") {
		_, _ = e.adoptQC(&pqc.QC, adoptSrc{name: "prepareqc-e7a", carrierView: pqc.View}) // pqc.View == view: in place
		return nil
	}

	// Two-phase R2 gate: the CommitVote is the execution attestation — hold
	// it until the block is imported locally, so a CommitQC still proves
	// 2f+1 validators EXECUTED the block. onBlockImported re-enters this
	// function with the held message once the import lands.
	// Profile 1 (AM35) also requires the block's write to be durable.
	if e.twoPhaseVote && !e.commitVoteAttested(pqc.BlockHash) {
		held := *pqc
		e.pendingCommitQC = &held
		if contentionDiagEnabled {
			e.viewTiming.Contention.commitVoteHeld = true
		}
		log.Info("two-phase vote: holding commit vote until block imports",
			"view", view, "blockHash", pqc.BlockHash)
		return nil
	}

	// S26 (docs/OPEN_ISSUES.md "A quorum-committed block that no node
	// stored"): defense in depth for the Round 1 fix above. A valid
	// PrepareQC signature only proves 2f+1 validators SENT a prepare vote --
	// not that the block they voted for actually extends the chain. By this
	// point the block's real parent is known (imported, or checked with
	// deferredAttested true), so extendsJustify can resolve for real instead
	// of failing open; refuse the commit vote if it does not extend its own
	// JustifyQC block (recorded from this view's Proposal).
	// Committed-head vote rule (committed_head_rule.go): a block that
	// conflicts with this node's committed head gets no commit vote; one
	// whose ancestry is not resolved yet is held and re-checked.
	if e.isMember() {
		switch e.committedHeadVerdict(view, pqc.BlockHash, "commit") {
		case headRefuse:
			// The PrepareQC was verified above; it still raises the lock
			// (AM38 item 1). No vote.
			_, _ = e.adoptQC(&pqc.QC, adoptSrc{name: "prepareqc-committed-head-refused", carrierView: pqc.View})
			return nil
		case headWait:
			e.holdCommittedHeadCommit(pqc)
			return nil
		}
	}
	if !e.extendsJustifyRound2(view, pqc.BlockHash) {
		log.Warn("commit vote REFUSED: proposal does not extend its JustifyQC block",
			"view", view, "blockHash", pqc.BlockHash)
		// v1.3.1b G2: the PrepareQC was verified above; it still raises
		// the lock (AM38 item 1). No vote.
		_, _ = e.adoptQC(&pqc.QC, adoptSrc{name: "prepareqc-extends-refused", carrierView: pqc.View}) // pqc.View == view: in place
		return nil
	}

	if !e.isMember() {
		return nil // observer/removed nodes do not cast commit votes
	}

	_, _ = e.adoptQC(&pqc.QC, adoptSrc{name: "prepareqc", carrierView: pqc.View, quiet: true}) // pqc.View == view: in place
	e.roundState.EnterPreCommit()

	// Journal the Round 2 commitment BEFORE signing/sending it. The snapshot
	// also carries the lock just advanced above, so the lock and the vote it
	// justifies become durable together — a restart can never resume with a
	// commit vote on disk and a staler lock, or vice versa.
	if err := e.journalCommitVote(view, pqc.BlockHash); err != nil {
		return voteOrderAbstain(err) // abstain: refused or not durable
	}

	// Send CommitVote (Round 2).
	commitMsg := e.commitSigningMessage(view, pqc.BlockHash)
	commitSig, err := e.signLocked(commitMsg)
	if err != nil {
		log.Error("hotstuff: not sending CommitVote, signing is latched (AM50)", "view", view, "err", err)
		return nil
	}
	leader := e.LeaderForView(view, e.validatorSet())

	commitVote := &CommitVote{
		View:      view,
		BlockHash: pqc.BlockHash,
		Voter:     e.myIndex,
		Signature: commitSig.Marshal(),
		HighTC:    e.sendableTC(),
	}

	now := time.Now()
	e.viewTiming.CommitVoteSent = &now
	// The commitment was already recorded (and made durable) by
	// journalCommitVote above, which also prevents a re-attempt.

	return e.emit(EngineOutput{
		Type:   OutputSendToValidator,
		Target: leader,
		Message: &ConsensusMsg{
			Type:    MsgCommitVote,
			Payload: commitVote,
		},
	})
}

// sendVote sends a Round 1 vote for the given view and block hash.
func (e *ConsensusEngine) sendVote(view ViewNumber, blockHash types.Hash) error {
	if !e.isMember() {
		return nil // observer/removed nodes do not cast votes
	}
	// E7a: no Round-1 vote leaves after Timeout(view), a re-send included.
	// A first send is already refused before its journal write; what reaches
	// here refused is the repeat-timeout re-send.
	if e.voteRefusedAfterTimeout(view, "resend") {
		return nil
	}
	leader := e.LeaderForView(view, e.validatorSet())
	voteMsg := e.voteSigningMessage(view, blockHash)
	voteSig, err := e.signLocked(voteMsg)
	if err != nil {
		log.Error("hotstuff: not sending vote, signing is latched (AM50)", "view", view, "err", err)
		return nil
	}

	vote := &Vote{
		View:      view,
		BlockHash: blockHash,
		Voter:     e.myIndex,
		Signature: voteSig.Marshal(),
		HighTC:    e.sendableTC(),
	}

	now := time.Now()
	e.viewTiming.VoteSent = &now

	if err := e.emit(EngineOutput{
		Type:   OutputSendToValidator,
		Target: leader,
		Message: &ConsensusMsg{
			Type:    MsgVote,
			Payload: vote,
		},
	}); err != nil {
		return err
	}

	// Cross-view speculative build hint: if round-robin makes this node the
	// NEXT view's leader, its proposal will extend the block just voted for
	// (happy path). The block is already imported here — import-gated voting
	// guarantees the post-state this build needs — so the ~500ms build can run
	// during this view's vote rounds instead of after the view change. Gated
	// on importedBlocks because the two-phase mode votes before import.
	// Advisory only; see OutputSpeculativeBuild.
	e.hintNextBuild(view, blockHash)
	return nil
}

func (e *ConsensusEngine) hintNextBuild(view ViewNumber, blockHash types.Hash) {
	if view+1 > view && e.importedBlocks[blockHash] && e.LeaderForView(view+1, e.validatorSet()) == e.myIndex {
		_ = e.emit(EngineOutput{Type: OutputSpeculativeBuild, View: view + 1, Hash: blockHash})
	}
}

// evictOldest takes the oldest hash out of a non-empty FIFO of block records,
// passing over the locked, the last committed and the applied head block.
// Proposals build on them however long a height stalls, and nothing announces
// them again: once their record was pushed out by failed siblings, this member
// could not vote at the height any more. Caller must hold e.mu.
func (e *ConsensusEngine) evictOldest(fifo []types.Hash) (types.Hash, []types.Hash) {
	locked, committed := e.roundState.LockedQC().BlockHash, e.roundState.LastCommittedQC().BlockHash
	i := 0
	for j, h := range fifo {
		if h != locked && h != committed && h != e.appliedHead.hash {
			i = j
			break
		}
	}
	oldest := fifo[i]
	copy(fifo[1:i+1], fifo[:i])
	return oldest, fifo[1:]
}

// noteAppliedHead takes the applied marker a sender read as the applied head.
// Between two unwinds the marker only rises, and an unwind starts anew
// (TakeUnwind; older readings are refused before this), so the highest reading
// wins: notices come from several goroutines in any order. The marked block is
// durable: a missing mark, evicted or never notified, is set. Caller must hold
// e.mu.
func (e *ConsensusEngine) noteAppliedHead(m appliedMark) {
	if m.hash == (types.Hash{}) || e.appliedHead.hash != (types.Hash{}) && m.number < e.appliedHead.number {
		return
	}
	if !e.importedBlocks[m.hash] {
		e.rememberImported(m.hash, m.parent)
	}
	e.appliedHead = m
}

// rememberImported records that this block is locally imported, retained across
// view changes (bounded FIFO). Because importedBlocks now survives view changes,
// it needs its own eviction: evict the oldest hash once at MaxImportedBlocks so a
// new import is always recorded (a stuck round re-imports the SAME hash, which
// occupies one slot, so the recent-block window is never starved).
func (e *ConsensusEngine) rememberImported(h types.Hash, parent types.Hash) {
	e.rememberImportedAt(h, parent, false)
}

// rememberImportedAt is rememberImported with the notice's durability.
// prePersist marks a block first learned from the early executed notice as
// not yet durable (AM35); a later durable notice for it clears the mark. A
// block already imported is never marked again: a durable notice is final.
func (e *ConsensusEngine) rememberImportedAt(h types.Hash, parent types.Hash, prePersist bool) {
	if e.importedBlocks[h] {
		if parent != (types.Hash{}) {
			e.importedParents[h] = parent // backfill if the first notify lacked it
		}
		if !prePersist {
			delete(e.notDurable, h)
		}
		return
	}
	if len(e.importedFIFO) >= MaxImportedBlocks {
		var oldest types.Hash
		oldest, e.importedFIFO = e.evictOldest(e.importedFIFO)
		delete(e.importedBlocks, oldest)
		delete(e.importedParents, oldest)
		delete(e.notDurable, oldest)
	}
	e.importedBlocks[h] = true
	if prePersist {
		e.notDurable[h] = true
	}
	if parent != (types.Hash{}) {
		e.importedParents[h] = parent
	}
	e.importedFIFO = append(e.importedFIFO, h)
}

// extendsJustify enforces the HotStuff extends rule at vote time: the proposed
// block's parent must be the proposal's JustifyQC block. Without it a proposal
// can pair a high-view JustifyQC with a block on a DIFFERENT branch and voters
// certify a conflicting chain (observed live: a dead same-height sibling
// re-proposed at a committed height seeded conflicting commits at 13014242).
// A non-zero justify whose block's parent is not yet known fails CLOSED: the
// vote waits until a notice reports the parent. Off profile 1 a missing or
// zero (genesis) justify still passes.
// Profile 1 has no fail-open for the genesis justify: the block's parent must
// be the genesis block (profile1ExtendsGenesis).
//
// Every Round-1 path also requires the block to extend this node's
// committed head (committed_head_rule.go); a wait verdict arms the re-check.
func (e *ConsensusEngine) extendsJustify(view ViewNumber, blockHash types.Hash) bool {
	if !e.committedHeadAllowsPrepare(view, blockHash) {
		return false
	}
	return e.extendsJustifyRule(view, blockHash, true)
}

// extendsJustifyRound2 is the Round-2 (commit vote) form of the extends
// rule: an unknown parent does not refuse the commit vote, which is cast once
// and not re-evaluated later. On profile 1 that branch never runs: Round 2
// is gated by commitVoteAttested, which needs this node's durable import of
// the block, and the import notice always records the parent. Off profile 1
// the behaviour is unchanged from before the Round-1 rule failed closed.
func (e *ConsensusEngine) extendsJustifyRound2(view ViewNumber, blockHash types.Hash) bool {
	return e.extendsJustifyRule(view, blockHash, false)
}

func (e *ConsensusEngine) extendsJustifyRule(view ViewNumber, blockHash types.Hash, unknownRefuses bool) bool {
	e.promoteJustify(view)
	justify, ok := e.pendingJustifyBlocks[view]
	if ok && justify == (types.Hash{}) && e.profile1() {
		return e.profile1ExtendsGenesis(view, blockHash)
	}
	if !ok || justify == (types.Hash{}) {
		return true
	}
	parent, known := e.importedParents[blockHash]
	if !known || parent == (types.Hash{}) {
		// Fail closed: the justify block is known, the block's parent is
		// not yet. No vote now; every vote path re-runs this check when a
		// notice reports the parent (import, check, header known) and on
		// the standing-vote catch-up.
		if !unknownRefuses {
			return true
		}
		log.Debug("vote deferred: block parent not yet known for the extends rule",
			"view", view, "blockHash", blockHash, "justifyBlock", justify)
		return false
	}
	if parent != justify {
		log.Warn("import-gated vote REFUSED: proposal does not extend its JustifyQC block",
			"view", view, "blockHash", blockHash,
			"blockParent", parent, "justifyBlock", justify)
		return false
	}
	return true
}

// maxJustifyAlts bounds the alternative justifies kept per view (G3).
const maxJustifyAlts = 4

// justifyAlt is a verified justify relayed with a repeat of the view's
// signed proposal (G3).
type justifyAlt struct {
	view  ViewNumber
	block types.Hash
}

// noteJustifyAlt records another verified justify for view's pending
// proposal. At most maxJustifyAlts are kept, the highest views: the
// genuine justify is the leader's high QC, so stale copies lose. Caller
// must hold e.mu.
func (e *ConsensusEngine) noteJustifyAlt(view, jView ViewNumber, jBlock types.Hash) {
	if jBlock == e.pendingJustifyBlocks[view] && jView == e.pendingJustifyViews[view] {
		return
	}
	alts := e.pendingJustifyAlts[view]
	low := -1
	for i, a := range alts {
		if a.block == jBlock && a.view == jView {
			return
		}
		if low < 0 || a.view < alts[low].view {
			low = i
		}
	}
	if e.pendingJustifyAlts == nil {
		e.pendingJustifyAlts = make(map[ViewNumber][]justifyAlt)
	}
	if len(alts) < maxJustifyAlts {
		e.pendingJustifyAlts[view] = append(alts, justifyAlt{view: jView, block: jBlock})
		return
	}
	if jView > alts[low].view {
		alts[low] = justifyAlt{view: jView, block: jBlock}
	}
}

// promoteJustify swaps view's kept justify for an alternative when the
// proposed block's parent is recorded, the kept justify is not that
// parent and an alternative is, and no Round-1 vote was cast in view.
// Reports whether it swapped. Caller must hold e.mu.
func (e *ConsensusEngine) promoteJustify(view ViewNumber) bool {
	alts := e.pendingJustifyAlts[view]
	if len(alts) == 0 || e.roundState.HasVotedInView(view) {
		return false
	}
	pending, ok := e.pendingProposals[view]
	if !ok {
		return false
	}
	parent, known := e.importedParents[pending]
	if !known || parent == (types.Hash{}) || parent == e.pendingJustifyBlocks[view] {
		return false
	}
	for i, a := range alts {
		if a.block != parent {
			continue
		}
		alts[i] = justifyAlt{view: e.pendingJustifyViews[view], block: e.pendingJustifyBlocks[view]}
		e.pendingJustifyBlocks[view] = a.block
		if e.pendingJustifyViews == nil {
			e.pendingJustifyViews = make(map[ViewNumber]ViewNumber)
		}
		e.pendingJustifyViews[view] = a.view
		log.Info("repeat proposal: kept justify replaced by the one the block extends (G3)",
			"view", view, "blockHash", pending, "justifyView", a.view, "justifyBlock", a.block)
		return true
	}
	return false
}

// onBlockImported handles a durable BlockImported event and verifies the DA
// commitment.
func (e *ConsensusEngine) onBlockImported(blockHash types.Hash, actualTxRoot types.Hash, parentHash types.Hash) error {
	return e.onBlockImportedAt(blockHash, actualTxRoot, parentHash, false)
}

// onBlockImportedAt is onBlockImported with the notice's durability:
// prePersist is set by the early executed notice, which may release the
// prepare vote but, on profile 1, never the commit vote (AM35).
func (e *ConsensusEngine) onBlockImportedAt(blockHash types.Hash, actualTxRoot types.Hash, parentHash types.Hash, prePersist bool) error {
	e.rememberImportedAt(blockHash, parentHash, prePersist)
	e.recordCommittedHeadParent(blockHash, parentHash)
	// An import can resolve a waiting vote's ancestry; re-check after this
	// event's own work (committed_head_rule.go).
	defer e.retryCommittedHeadWaits("import")

	// Baby Raptr DA verification: compare the proposal's TxRootHash with
	// the actual transaction root computed during block import.
	if expectedTxRoot, ok := e.pendingTxRoots[blockHash]; ok {
		delete(e.pendingTxRoots, blockHash)
		if expectedTxRoot != (types.Hash{}) && actualTxRoot != (types.Hash{}) && expectedTxRoot != actualTxRoot {
			log.Warn("DA verification failed: TxRootHash mismatch",
				"blockHash", blockHash,
				"expected", expectedTxRoot,
				"actual", actualTxRoot,
			)
			return &DAVerificationError{
				BlockHash:    blockHash,
				ExpectedRoot: expectedTxRoot,
				ActualRoot:   actualTxRoot,
			}
		}
		log.Debug("DA verification passed", "blockHash", blockHash, "txRoot", expectedTxRoot)
	}

	// Two-phase mode: a held Round-2 CommitVote fires as soon as its block
	// imports (processPrepareQC parked it; re-entering is idempotent via
	// HasCommitVotedInView).
	if e.twoPhaseVote && e.pendingCommitQC != nil {
		// This block, or a checked child of it whose guarantee this import
		// completes (deferred execution attests the parent, not the block).
		// blockHash (this onBlockImported call's own parameter) equal to the
		// held vote's block means THIS block's own import satisfied the
		// gate ("own-import"); any other value means some other import --
		// in practice the parent's -- made deferredAttested newly true
		// ("parent-import").
		gate := "parent-import"
		if blockHash == e.pendingCommitQC.BlockHash {
			gate = "own-import"
		}
		e.castHeldCommitVoteIfAttested(e.pendingCommitQC.BlockHash, gate)
	}

	// Import-gated voting: now that this block is imported, cast the deferred
	// prepare vote if it is the block we are waiting to vote on in the current
	// view (recorded by processProposal). This is what advances the round once
	// the block has actually propagated to and been imported by us.
	view := e.roundState.CurrentView()
	if pending, ok := e.pendingProposals[view]; ok && pending == blockHash && e.viewTiming.BlockExecuted == nil {
		// S75 (docs/QS_WIN2_RESIDUAL.md): "block executed" -- this import is
		// this view's own pending proposal, i.e. local execution of this
		// block just completed (not a parent/catch-up/leader-self import).
		t := time.Now()
		e.viewTiming.BlockExecuted = &t
	}
	if pending, ok := e.pendingProposals[view]; ok && pending == blockHash &&
		!e.roundState.HasVotedInView(view) && !e.profile1() {
		if !e.extendsJustify(view, blockHash) {
			return nil // extends-rule violation logged; do not vote
		}
		if !e.deferredVoteSafe(view) { // v1.3.1 G4
			return nil
		}
		if e.voteRefusedAfterTimeout(view, "prepare") { // E7a
			return nil
		}
		if err := e.journalPrepareVote(view, blockHash); err != nil {
			return voteOrderAbstain(err) // abstain: refused or not durable
		}
		log.Info("import-gated vote: casting deferred vote after import", "view", view, "blockHash", blockHash)
		return e.sendVote(view, blockHash)
	}
	// The no-op branch: an import that is not the current view's pending
	// proposal, which is the common case (the leader importing its own block,
	// catch-up imports, a re-import after a view change). It carried Info and
	// fired on nearly every import, making it 8% of all log bytes.
	// Deferred execution: the imported block may be the PARENT of the
	// pending, already-checked proposal.
	if voted, err := e.tryDeferredVote(view); voted || err != nil {
		return err
	}
	log.Debug("import-gated vote: block imported but no matching pending proposal", "view", view, "blockHash", blockHash, "hasPending", e.pendingProposals[view])

	return nil
}

// onBlockRejected withdraws the deferred-execution check evidence of a
// block that failed on import (n42-rs found a rejected block keeping it:
// a re-proposal of the hash was voted for unchecked).
func (e *ConsensusEngine) onBlockRejected(blockHash types.Hash) {
	// Profile 1 (Round-1 execution gate): a block that failed on import
	// loses its executed record too, so it can never carry a prepare vote.
	if e.forgetExecuted(blockHash) {
		log.Warn("profile 1: execution evidence withdrawn: the block failed on import", "blockHash", blockHash)
	}
	if !e.checkedBlocks[blockHash] {
		return
	}
	delete(e.checkedBlocks, blockHash)
	for i, h := range e.checkedFIFO {
		if h == blockHash {
			e.checkedFIFO = append(e.checkedFIFO[:i], e.checkedFIFO[i+1:]...)
			break
		}
	}
	if !e.importedBlocks[blockHash] {
		delete(e.importedParents, blockHash)
	}
	log.Warn("deferred vote evidence withdrawn: the checked block failed on import", "blockHash", blockHash)
}
