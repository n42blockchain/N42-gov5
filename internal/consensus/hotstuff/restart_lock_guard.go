// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Restart lock guard: the persisted lock must cover the journalled commit
// vote.
//
// Invariant (an honest record, killed at any instant, in either store):
//
//	LockedQC.View >= LastCommitVotedView, and LockedQC.BlockHash ==
//	LastCommitVotedHash when the views are equal
//
// It rests on this write order (main, at the guard's commit):
//   - the lock is raised to PrepareQC(v) before the commit vote is
//     journalled (proposal.go:1056 -> :1063, voting.go:257 -> :308/:393);
//   - journalCommitVote puts the full lock, persistedLock and the watermark
//     in ONE record written in ONE MDBX txn (engine.go:814-828 ->
//     service.go:1801); the in-memory watermark is set only after that
//     write (engine.go:840), so every later snapshot carries lock >= v;
//   - the record merge keeps each field's maximum (persistence.go:364,
//     :411), and the vote-store merge into chaindata is one txn
//     (vote_store.go:318).
// WARNING: whoever splits that record into separate writes must redo this
// analysis, or the guard may refuse honest crashed validators.
//
// One protocol path writes a record the guard refuses, on purpose: the
// restart's same-view replacement (C+E follow-up ruling (b),
// am50_restore.go) journals lock = C(B') next to a commit vote (v, B) for
// the old block. Two certificates at one view for different blocks need
// more than f equivocating signers or a damaged lock, and a member that
// commit-voted B may not vote on as if it had not; so the next start is
// refused, the member stays down and is rebuilt by sync under runbook R5
// (TestRestartLockSameViewReplaceThenGuardRefusesNextStart).
//
// Any other record that breaks this was lowered outside the protocol (a
// damaged or edited record, a copy restored from an older backup). Restoring it would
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
