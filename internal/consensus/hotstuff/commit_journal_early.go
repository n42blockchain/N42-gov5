// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"os"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// commitJournalEarly is N42_COMMIT_JOURNAL_EARLY=1 (perf-only, off by
// default): take the Round 2 journal write (an fsync) off the commit round's
// critical path. A follower whose commit vote is held for the block's
// attestation locks on the PrepareQC and journals the commitment while it
// waits, so the release only signs and sends; the leader broadcasts the
// PrepareQC before journalling its own commitment and counts its self commit
// vote only once that is durable. Votes are still never released before they
// are on disk, and every check of an ordinary commit vote runs again at the
// release. Ignored on profile 1.
var commitJournalEarly = os.Getenv("N42_COMMIT_JOURNAL_EARLY") == "1"

// SetCommitJournalEarlyForTest switches commitJournalEarly and returns the
// restore.
func SetCommitJournalEarlyForTest(on bool) func() {
	prev := commitJournalEarly
	commitJournalEarly = on
	return func() { commitJournalEarly = prev }
}

// earlyCommit names the held commit vote whose commitment is already durable
// and which has not been released yet; the zero hash means none.
type earlyCommit struct {
	view ViewNumber
	hash types.Hash
}

func (e *ConsensusEngine) journalEarly() bool { return commitJournalEarly && !e.profile1() }

// heldCommitJournaled reports whether the commit vote (view, hash) is
// journalled and still unreleased. Caller must hold e.mu.
func (e *ConsensusEngine) heldCommitJournaled(view ViewNumber, hash types.Hash) bool {
	return hash != (types.Hash{}) && e.earlyCommit == earlyCommit{view, hash}
}

// journalHeldCommitVote makes a held Round 2 commitment durable while the
// block's attestation is still pending. The PrepareQC was verified by the
// caller: the lock advances to it, and the lock and the commit vote are
// journalled together, as processPrepareQC would at the release. Journalling
// a commitment that is never sent is safe -- it only stops this node from
// commit voting another block in this view, which it may not do anyway -- and
// locking on a valid PrepareQC is what every node that receives it may do. On
// a journal error the vote stays held unjournalled and the release journals
// it. Caller must hold e.mu.
func (e *ConsensusEngine) journalHeldCommitVote(pqc *PrepareQCMsg) {
	if !e.isMember() || e.roundState.HasCommitVotedInView(pqc.View) {
		return
	}
	_, _ = e.adoptQC(&pqc.QC, adoptSrc{name: "prepareqc-held", carrierView: pqc.View, quiet: true})
	if err := e.journalCommitVote(pqc.View, pqc.BlockHash); err != nil {
		return
	}
	e.earlyCommit = earlyCommit{pqc.View, pqc.BlockHash}
}

// broadcastPrepareQCThenSelfVote is tryFormPrepareQC's tail under
// commitJournalEarly: the PrepareQC aggregates the followers' votes and is no
// commitment of the leader's, so it leaves before the leader journals its own
// lock and commitment, and the followers' Round 2 runs alongside that write.
// The self commit vote is counted only once the commitment is durable; if the
// journal fails or refuses it, the leader abstains in Round 2 and the CommitQC
// can still form from the followers' votes. Caller must hold e.mu.
func (e *ConsensusEngine) broadcastPrepareQCThenSelfVote(view ViewNumber, blockHash types.Hash, prepareQCMsg *PrepareQCMsg) error {
	if err := e.emit(EngineOutput{
		Type:    OutputBroadcast,
		Message: &ConsensusMsg{Type: MsgPrepareQC, Payload: prepareQCMsg},
	}); err != nil {
		e.prepareQC = nil // never left: the next vote rebuilds it
		return err
	}
	if err := e.journalCommitVote(view, blockHash); err != nil {
		refused := errors.Is(err, errVoteOrder)
		if leaderWriteAfterJournalEnabled && refused {
			e.fireWriteLatch(blockHash, "refused")
		}
		if refused {
			return nil // AM48 5a: only the self CommitVote is withheld
		}
		return err
	}
	if leaderWriteAfterJournalEnabled {
		e.fireWriteLatch(blockHash, "journal")
	}
	commitSig, err := e.signLocked(e.commitSigningMessage(view, blockHash))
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
	return e.pipelineAdvance(view, &prepareQCMsg.QC)
}
