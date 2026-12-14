// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Restart lock guard: the persisted lock must cover the journalled commit
// vote.
//
// In HotStuff-2 a CommitVote (Round 2) at view v is a vote on PrepareQC(v),
// and the node locks on that QC before the vote is journalled: both commit
// vote paths raise the in-memory lock to PrepareQC(v) (processPrepareQC and
// tryFormPrepareQC) before journalCommitVote, which writes the
// FULL in-memory lock with the commitment (never the profile-1 AM35 clamp)
// and raises persistedLock to it, so every later snapshot carries a lock of
// at least v as well. The on-disk merge never lowers a lock, and the vote
// store merge into chaindata keeps the higher copy. So an honest record
// always satisfies
//
//	LockedQC.View >= LastCommitVotedView, and
//	LockedQC.BlockHash == LastCommitVotedHash when the views are equal
//	(the lock is PrepareQC(v) itself; a second QC at v for another block
//	needs more than f faulty signers).
//
// A record that breaks this was lowered outside the protocol (a damaged or
// edited record, a copy restored from an older backup). Restoring it would
// let the vote rule (justify.View >= lock.View, views only) accept a sibling
// of a block this node may have helped commit: with B committed at view 10
// and the lock lowered to an older valid QC9, a proposal for B' at view 12
// justified by QC9 passes the rule. The start is refused instead.
//
// The Round-1 commitment (LastVotedView/Hash) implies no lower bound on the
// lock (a prepare vote only requires justify.View >= lock.View at the time),
// and no lock view is journalled apart from LockedQC itself, so there is
// nothing further to check on that side. A consensus record checksum is a
// separate follow-up (docs/OPEN_ISSUES.md).

package hotstuff

import (
	"errors"
	"fmt"
)

// ErrRestoreLockBelowCommitVote: the persisted lock does not cover the
// journalled commit vote. The start is refused.
var ErrRestoreLockBelowCommitVote = errors.New("hotstuff: persisted lock is below the journalled commit vote; refusing to start")

// checkRestoredLockCoversCommitVote refuses a consensus record whose lock
// does not cover its own journalled commit vote (see the file comment). A
// record without a commit vote (view 0) always passes.
func checkRestoredLockCoversCommitVote(st *ConsensusState) error {
	if st == nil || st.LastCommitVotedView == 0 {
		return nil
	}
	lock := &st.LockedQC
	switch {
	case st.LastCommitVotedView > lock.View:
		return fmt.Errorf("%w: lock view %d block %x, commit vote view %d block %x",
			ErrRestoreLockBelowCommitVote, lock.View, lock.BlockHash, st.LastCommitVotedView, st.LastCommitVotedHash)
	case st.LastCommitVotedView == lock.View && st.LastCommitVotedHash != lock.BlockHash:
		return fmt.Errorf("%w: lock view %d block %x, commit vote view %d names another block %x",
			ErrRestoreLockBelowCommitVote, lock.View, lock.BlockHash, st.LastCommitVotedView, st.LastCommitVotedHash)
	}
	return nil
}
