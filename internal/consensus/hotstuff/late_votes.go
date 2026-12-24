// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Late vote equivocation (E15, AM34 item 6): a leader advances the view the
// moment its CommitQC forms, so an R1 or commit vote that arrives afterwards
// — from a member outside the quorum, or the second of a conflicting pair —
// lands in a closed view and used to be dropped by processMessage before any
// equivocation check. A member that double-signed then went unproven.
//
// For the last lateVoteWindow views this node led, the verified first vote of
// each voter (the view's R1 and commit trackers) is kept together with the
// validator set of that view, and late votes are kept as they arrive,
// unverified. A signature is checked only when two votes of one voter and
// round differ, so an honest late vote costs one map lookup and insert.
//
// On profile 1 the leader also goes on collecting the CommitVotes of the last
// openLedViews views it led and left without a commit, until a commit at or
// above them is known. A quorum there gives the CommitQC and the Decide as in
// the view itself. Nothing is signed for a view that was left.

package hotstuff

import (
	"bytes"
	"slices"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// lateVoteWindow is how many views back a late vote is still checked
// (AM34 item 6 requires at least 3).
const lateVoteWindow = 8

// openLedViews is how many views without a commit a leader goes on collecting
// CommitVotes for. lateVoteWindow bounds them too.
const openLedViews = 4

// signedVote is one vote: the block hash and its signature bytes.
type signedVote struct {
	hash types.Hash
	sig  []byte
}

// lateVoteBook holds one round's votes of a closed view.
type lateVoteBook struct {
	// verified holds the first verified vote per voter (the view's tracker at
	// close); late holds the first late one, unverified.
	verified map[ValidatorIndex]signedVote
	late     map[ValidatorIndex]signedVote
	// reported marks voters whose equivocation was already emitted, so
	// further conflicting copies cost nothing.
	reported map[ValidatorIndex]bool
}

func newLateVoteBook(tracker map[ValidatorIndex]types.Hash, sigs map[ValidatorIndex][]byte) *lateVoteBook {
	verified := make(map[ValidatorIndex]signedVote, len(tracker))
	for voter, hash := range tracker {
		verified[voter] = signedVote{hash: hash, sig: sigs[voter]}
	}
	return &lateVoteBook{
		verified: verified,
		late:     make(map[ValidatorIndex]signedVote),
		reported: make(map[ValidatorIndex]bool),
	}
}

// closedLedView is a view this node led, kept for late votes.
type closedLedView struct {
	view    ViewNumber
	vs      *ValidatorSet
	prepare *lateVoteBook
	commit  *lateVoteBook
	// open collects the CommitVotes of a view left without a commit, else nil.
	open *VoteCollector
}

// closeLedView keeps the R1 and commit votes of the view being left when this
// node led it. Called by advanceToView before the trackers are reset and
// before any epoch boundary is crossed (vs is still the closing view's set).
func (e *ConsensusEngine) closeLedView() {
	view := e.roundState.CurrentView()
	vs := e.validatorSet()
	if vs == nil || !e.isLeader(e.myIndex, view, vs) {
		return
	}
	var open *VoteCollector
	if e.profile1() && e.commitCollector != nil && e.roundState.LastCommittedQC().View < view {
		open = e.commitCollector // holds every vote: processCommitVote leaves none in its buffer
	}
	rec := &closedLedView{
		open:    open,
		view:    view,
		vs:      vs,
		prepare: newLateVoteBook(e.equivocationTracker, e.equivocationSigs),
		commit:  newLateVoteBook(e.commitEquivocationTracker, e.commitEquivocationSigs),
	}
	kept := e.closedLedViews[:0]
	for _, c := range e.closedLedViews {
		if c.view != view && c.view+lateVoteWindow >= view {
			kept = append(kept, c)
		}
	}
	e.closedLedViews = append(kept, rec)
	for i, n := len(e.closedLedViews)-1, 0; i >= 0; i-- {
		if c := e.closedLedViews[i]; c.open != nil {
			if n++; n > openLedViews {
				c.open = nil
			}
		}
	}
}

// countLateCommitVote adds a CommitVote for a view this node led and left
// without a commit, and commits the block when the votes reach the quorum. The
// vote went through checkLateCommitVote. Caller must hold e.mu.
func (e *ConsensusEngine) countLateCommitVote(cv *CommitVote) error {
	i := slices.IndexFunc(e.closedLedViews, func(c *closedLedView) bool { return c.view == cv.View })
	if i < 0 || e.closedLedViews[i].open == nil {
		return nil
	}
	rec := e.closedLedViews[i]
	if e.roundState.LastCommittedQC().View >= rec.view {
		rec.open = nil
		return nil
	}
	// reported: this vote or an earlier one was the second half of a pair.
	if cv.BlockHash != rec.open.BlockHash() || rec.open.HasVoted(cv.Voter) || rec.commit.reported[cv.Voter] {
		return nil
	}
	pk, err := rec.vs.GetPublicKey(cv.Voter)
	if err != nil {
		return err
	}
	msg := e.commitSigningMessage(rec.view, cv.BlockHash)
	if !VerifyBLSSignature(cv.Signature, pk, msg) {
		return &InvalidSignatureError{View: rec.view, ValidatorIndex: cv.Voter}
	}
	if err := rec.open.AddVerifiedVoteFromBytes(cv.Voter, cv.Signature); err != nil {
		return err
	}
	rec.commit.verified[cv.Voter] = signedVote{hash: cv.BlockHash, sig: bytes.Clone(cv.Signature)}
	delete(rec.commit.late, cv.Voter)
	if !rec.open.HasQuorum(rec.vs.QuorumSize()) {
		return nil
	}
	qc, err := rec.open.BuildQCWithMessage(rec.vs, msg)
	if err != nil {
		return err
	}
	log.Info("hotstuff: late commit votes reached the quorum", "view", rec.view,
		"blockHash", qc.BlockHash, "currentView", e.roundState.CurrentView())
	if !e.takesCommit(qc) {
		rec.open = nil // on another chain than a commit known here: no Decide for it
		return nil
	}
	if err := e.emit(EngineOutput{Type: OutputBroadcast, Message: &ConsensusMsg{
		Type: MsgDecide, Payload: &Decide{View: rec.view, BlockHash: qc.BlockHash, CommitQC: qc.Clone()},
	}}); err != nil {
		log.Warn("hotstuff: the late Decide was not sent", "view", rec.view, "err", err)
	}
	_, err = e.adoptQC(qc, adoptSrc{name: "late-commit-votes", carrierView: rec.view})
	if e.roundState.LastCommittedQC().View >= rec.view {
		rec.open = nil // else the next vote commits
	}
	return err
}

// checkLateVote checks an R1 vote for a view this node has left.
func (e *ConsensusEngine) checkLateVote(v *Vote, from string) {
	e.checkLateSigned(false, v.View, v.Voter, v.BlockHash, v.Signature, from)
}

// checkLateCommitVote checks a commit vote for a view this node has left.
func (e *ConsensusEngine) checkLateCommitVote(cv *CommitVote, from string) {
	e.checkLateSigned(true, cv.View, cv.Voter, cv.BlockHash, cv.Signature, from)
}

// checkLateSigned checks a late vote of one round against the votes kept for
// its view and emits evidence for a verified conflicting pair. A late vote is
// never acted on otherwise, so nothing is returned. A view this node did not
// lead goes to its non-leader side record instead (nonleader_equivocation.go).
func (e *ConsensusEngine) checkLateSigned(commit bool, view ViewNumber, voter ValidatorIndex, hash types.Hash, sig []byte, from string) {
	current := e.roundState.CurrentView()
	if view >= current || current-view > lateVoteWindow {
		return
	}
	var rec *closedLedView
	for _, c := range e.closedLedViews {
		if c.view == view {
			rec = c
			break
		}
	}
	if rec == nil {
		e.checkLateSideVote(commit, view, voter, hash, sig, from)
		return
	}
	book, signing, kind := rec.prepare, e.voteSigningMessage, EvidenceKindVote
	if commit {
		book, signing, kind = rec.commit, e.commitSigningMessage, EvidenceKindCommitVote
	}
	if book.reported[voter] {
		return
	}
	pk, err := rec.vs.GetPublicKey(voter)
	if err != nil {
		return
	}

	first, ok := book.verified[voter]
	if ok {
		if first.hash == hash {
			return
		}
	} else {
		late, seen := book.late[voter]
		if !seen {
			book.late[voter] = signedVote{hash: hash, sig: append([]byte(nil), sig...)}
			return
		}
		if late.hash == hash {
			// Another signature for the same hash: one of the two is forged
			// (BLS signatures are deterministic). The place is for the real one.
			if !bytes.Equal(late.sig, sig) && !VerifyBLSSignature(late.sig, pk, signing(view, late.hash)) {
				book.late[voter] = signedVote{hash: hash, sig: append([]byte(nil), sig...)}
			}
			return
		}
		if !VerifyBLSSignature(late.sig, pk, signing(view, late.hash)) {
			// A forged first: the slot goes to this one.
			book.late[voter] = signedVote{hash: hash, sig: append([]byte(nil), sig...)}
			return
		}
		first = late
	}

	msg2 := signing(view, hash)
	if !VerifyBLSSignature(sig, pk, msg2) {
		return
	}
	book.reported[voter] = true
	log.Warn("late vote equivocation detected", "commit", commit,
		"view", view, "validator", voter, "hash1", first.hash, "hash2", hash)
	_ = e.emit(EngineOutput{
		Type:      OutputEquivocationDetected,
		View:      view,
		Validator: voter,
		Hash1:     first.hash,
		Hash2:     hash,

		EvidenceKind: kind,
		PublicKey:    pk.Marshal(),
		Msg1:         signing(view, first.hash),
		Msg2:         msg2,
		Sig1:         first.sig,
		Sig2:         append([]byte(nil), sig...),
	})
}
