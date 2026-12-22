// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Pipelined proposals (N42_PIPELINE_PROPOSE=1): a node enters view v+1 as
// soon as it holds view v's PrepareQC, and view v's Round 2 (commit votes,
// CommitQC, Decide) finishes behind it as a trailing round.

package hotstuff

import (
	"os"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// pipelinePropose is N42_PIPELINE_PROPOSE=1: a node that holds the PrepareQC
// of its current view v -- the leader that formed it, a follower that
// received it, or a follower that finds it as the JustifyQC of view v+1's
// proposal -- locks on it, sends (or holds) its commit vote for v, and enters
// view v+1 at once. The next leader builds its block on v's block during v's
// Round 2 instead of after the CommitQC, which takes Round 2 (~24 ms of a ~70
// ms cycle, E1N26 run 9) off the per-height critical path.
//
// View v's Round 2 is unchanged and finishes as a trailing round: the
// leader's commit collector, a follower's held commit vote and the view's
// timing move into e.trailing, commit votes and the Decide for v are still
// accepted, and the CommitQC commits v's block without moving the view. A
// block commits only through a CommitQC, as before; when v's never forms
// (its leader failed, or v+1's PrepareQC replaced the trailing round first),
// v+1's CommitQC commits it as an ancestor.
//
// Safety. Entering v+1 early is a view advance like any other; the lock
// moves to v's PrepareQC before it, so every later timeout carries a HighQC
// of at least v, and every later vote follows the usual rule (JustifyQC view
// >= lock). The commitment to v is journalled BEFORE the node enters v+1, a
// held one included, so the journal keeps the vote order (AM48 5a: a
// CommitVote in v is recorded before any vote in v+1) and a commit vote is
// still cast at most once. What the switch relaxes is when a held CommitVote
// for v leaves: it may be signed and sent after this node's Round-1 vote in
// v+1. A node that sent Timeout(v) or any later Timeout releases none (E7a),
// and a node that timed out in v never enters v+1 this way.
//
// Perf-only: off by default, ignored on profile 1; not at an epoch boundary
// (the next epoch is activated from the committed reconfiguration, which v's
// CommitQC stages).
var pipelinePropose = os.Getenv("N42_PIPELINE_PROPOSE") == "1"

// SetPipelineProposeForTest switches pipelinePropose and returns the restore.
func SetPipelineProposeForTest(on bool) func() {
	prev := pipelinePropose
	pipelinePropose = on
	return func() { pipelinePropose = prev }
}

// pipelineSuperseded counts trailing rounds replaced before their CommitQC.
var pipelineSuperseded atomic.Uint64

// trailingRound is view v's Round 2 state once the node entered v+1 early.
type trailingRound struct {
	view      ViewNumber
	blockHash types.Hash

	// Swapped into the engine's own fields while the round is worked on
	// (inTrailing), so the Round 2 handlers run unchanged.
	collector     *VoteCollector
	voteBuf       []pendingVote
	equivocation  map[ValidatorIndex]types.Hash
	equivocations map[ValidatorIndex][]byte // the tracked votes' signatures
	timing        ViewTiming
	held          *PrepareQCMsg
	early         earlyCommit

	committed bool
}

func (e *ConsensusEngine) pipelining() bool { return pipelinePropose && !e.profile1() }

// r2View is the view the Round 2 handlers work on: the trailing round's
// inside inTrailing, else the current view.
func (e *ConsensusEngine) r2View() ViewNumber {
	if e.trailingActive {
		return e.trailing.view
	}
	return e.roundState.CurrentView()
}

// pipelineAdvance enters view+1 once this node holds view's PrepareQC for
// blockHash and journalled its own commitment to it, keeping view's Round 2 as
// the trailing round. A no-op unless the switch is on and view is still
// current and not timed out. Caller must hold e.mu.
func (e *ConsensusEngine) pipelineAdvance(view ViewNumber, qc *QuorumCertificate) error {
	if !e.pipelining() || e.trailingActive || view != e.roundState.CurrentView() ||
		!e.roundState.HasCommitVotedInView(view) || e.roundState.TimedOutInView(view) || !e.isMember() {
		return nil
	}
	if e.epochManager.EpochsEnabled() && e.epochManager.IsEpochBoundary(view+1) {
		return nil
	}
	if old := e.trailing; old != nil {
		e.dropTrailing("superseded")
	}
	e.roundState.UpdateLockedQC(qc)
	e.keepEntryQCLocked(qc) // v+1 is entered by this QC (V14-1)
	e.trailing = &trailingRound{
		view:          view,
		blockHash:     qc.BlockHash,
		collector:     e.commitCollector,
		voteBuf:       e.commitVoteBuf,
		equivocation:  e.commitEquivocationTracker,
		equivocations: e.commitEquivocationSigs,
		timing:        e.viewTiming,
		held:          e.pendingCommitQC,
		early:         e.earlyCommit,
	}
	// Detached here so advanceToView's per-view resets leave them alone. The
	// trackers go to the closed view's evidence book in clearTrailing.
	e.commitCollector = nil
	e.commitVoteBuf = nil
	e.commitEquivocationTracker = make(map[ValidatorIndex]types.Hash)
	e.commitEquivocationSigs = make(map[ValidatorIndex][]byte)
	e.pendingCommitQC = nil
	e.earlyCommit = earlyCommit{}
	log.Debug("pipeline: entering the next view on the PrepareQC", "view", view, "blockHash", qc.BlockHash)
	if err := e.advanceToView(view + 1); err != nil {
		return err
	}
	return e.emit(EngineOutput{Type: OutputViewChanged, View: e.roundState.CurrentView()})
}

// inTrailing runs fn on the trailing round: its Round 2 state is swapped
// into the engine's fields for the call. A committed round is published and
// cleared afterwards.
func (e *ConsensusEngine) inTrailing(fn func() error) error {
	t := e.trailing
	if t == nil || e.trailingActive {
		return nil
	}
	e.swapTrailing(t)
	e.trailingActive = true
	err := fn()
	e.trailingActive = false
	e.swapTrailing(t)
	if t.committed && e.trailing == t {
		e.publishCommittedTiming(t.timing)
		e.clearTrailing()
	}
	return err
}

func (e *ConsensusEngine) swapTrailing(t *trailingRound) {
	e.commitCollector, t.collector = t.collector, e.commitCollector
	e.commitVoteBuf, t.voteBuf = t.voteBuf, e.commitVoteBuf
	e.commitEquivocationTracker, t.equivocation = t.equivocation, e.commitEquivocationTracker
	e.commitEquivocationSigs, t.equivocations = t.equivocations, e.commitEquivocationSigs
	e.viewTiming, t.timing = t.timing, e.viewTiming
	e.pendingCommitQC, t.held = t.held, e.pendingCommitQC
	e.earlyCommit, t.early = t.early, e.earlyCommit
}

// clearTrailing ends the trailing round. The commit votes it verified move to
// the closed view's evidence book (late_votes.go), so a later conflicting
// commit vote is still caught.
func (e *ConsensusEngine) clearTrailing() {
	t := e.trailing
	if t == nil {
		return
	}
	e.trailing = nil
	if t.view < e.roundState.CurrentView() {
		delete(e.pendingJustifyBlocks, t.view)
		delete(e.pendingJustifyViews, t.view)
		delete(e.pendingJustifyAlts, t.view)
	}
	for _, c := range e.closedLedViews {
		if c.view != t.view {
			continue
		}
		for voter, hash := range t.equivocation {
			if _, ok := c.commit.verified[voter]; !ok {
				c.commit.verified[voter] = signedVote{hash: hash, sig: t.equivocations[voter]}
			}
		}
	}
}

// dropTrailing abandons an uncommitted trailing round; its block commits as
// an ancestor of a later CommitQC.
func (e *ConsensusEngine) dropTrailing(why string) {
	t := e.trailing
	if t == nil {
		return
	}
	if !t.committed {
		pipelineSuperseded.Add(1)
		log.Info("pipeline: trailing round dropped before its CommitQC", "view", t.view,
			"blockHash", t.blockHash, "why", why, "total", pipelineSuperseded.Load())
	}
	e.clearTrailing()
}

// trailingCommitVote handles a commit vote for the trailing view this node
// led and reports whether it did. Otherwise the vote takes the usual path of
// a late vote, equivocation evidence included.
func (e *ConsensusEngine) trailingCommitVote(cv *CommitVote, mt msgTiming) (bool, error) {
	t := e.trailing
	if t == nil || e.trailingActive || cv.View != t.view || t.collector == nil {
		return false, nil
	}
	if e.roundState.LastCommittedQC().View > t.view {
		e.dropTrailing("a later view committed")
		return false, nil
	}
	return true, e.inTrailing(func() error { return e.processCommitVote(cv, mt) })
}

// trailingDecide commits the trailing round's block on its Decide without
// moving the view: the node is already in a later one. The certificate is
// checked as processDecide checks a current one. Caller must hold e.mu.
func (e *ConsensusEngine) trailingDecide(decide *Decide) error {
	qc := &decide.CommitQC
	if have, need := qc.SignerCount(), e.validatorSet().QuorumSize(); have < need {
		return &InsufficientVotesError{View: decide.View, Have: have, Need: need}
	}
	if qc.View != decide.View {
		return &ViewMismatchError{Current: decide.View, Received: qc.View}
	}
	if qc.BlockHash != decide.BlockHash {
		return &BlockHashMismatchError{Expected: decide.BlockHash, Got: qc.BlockHash}
	}
	if err := e.verifyCommitQCWithSet(qc, e.resolveQCValidatorSet(qc.View, len(qc.Signers))); err != nil {
		return err
	}
	if e.roundState.LastCommittedQC().View > decide.View {
		e.dropTrailing("a later view committed")
		return nil
	}
	return e.inTrailing(func() error {
		log.Info("received Decide, committing block", "view", decide.View, "blockHash", decide.BlockHash)
		now := time.Now()
		e.viewTiming.CommitQCFormed = &now
		e.roundState.CommitKeepPhase(qc.Clone())
		e.trailing.committed = true
		return e.emit(EngineOutput{
			Type: OutputBlockCommitted,
			View: decide.View,
			Hash: decide.BlockHash,
			QC:   qc,
		})
	})
}

// trailingCastHeld releases the trailing round's held commit vote once its
// block is attested.
func (e *ConsensusEngine) trailingCastHeld(blockHash types.Hash, gate string) {
	t := e.trailing
	if t == nil || e.trailingActive || t.held == nil || t.held.BlockHash != blockHash {
		return
	}
	_ = e.inTrailing(func() error {
		e.castHeldCommitVoteIfAttested(blockHash, gate)
		return nil
	})
}

// pipelineFromJustify takes the JustifyQC of view current+1's proposal as
// the current view's PrepareQC when that message has not arrived yet, so
// the proposal is processed now instead of waiting in the future buffer.
// Reports whether the view advanced.
func (e *ConsensusEngine) pipelineFromJustify(p *Proposal) bool {
	view := e.roundState.CurrentView()
	if !e.pipelining() || e.trailingActive || p.View != view+1 || p.JustifyQC.View != view ||
		e.prepareQC != nil {
		return false
	}
	pqc := &PrepareQCMsg{View: view, BlockHash: p.JustifyQC.BlockHash, QC: p.JustifyQC}
	if err := e.processPrepareQC(pqc, msgTiming{}); err != nil {
		log.Debug("pipeline: proposal JustifyQC not taken as the PrepareQC", "view", view, "err", err)
		return false
	}
	return e.roundState.CurrentView() == p.View
}
