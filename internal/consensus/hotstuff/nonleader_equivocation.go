// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Non-leader vote equivocation. The leader of a view records R1 and commit
// vote equivocation from its verified trackers (voting.go) and, after the
// view closed, from closedLedViews (late_votes.go). Every other member used
// to drop the votes it saw without looking at them, so a double-signing
// voter went unproven unless the leader itself saw both roots.
//
// A non-leader keeps a side record per (round, view, voter): the first copy
// it sees, unverified, and at most one conflicting root. No signature is
// checked on the normal path. Only when a copy with a DIFFERENT block hash
// arrives for the same key are both signatures verified individually
// against the view's validator set, and evidence (the same shape and store
// key as the leader path) is emitted only when both verify. A recorded first
// copy that fails verification is replaced by the verified one.
//
// Failed verifications are bounded per SENDING PEER per view, not per key:
// a per-key cap would let an ally of the equivocator spend it with forged
// copies so that the real second root is never checked. A peer that has
// spent sideVoteFailBudget failures in a view is ignored for evidence in
// that view (and its unverified first copies are dropped), while copies
// from every other peer are still checked, so a forger can never stop a
// genuine pair from being verified.
//
// Scope: the current view and the late window (lateVoteWindow views back),
// pruned like closedLedViews. Nothing here counts votes or changes the
// leader path; the record only produces extra evidence.

package hotstuff

import (
	"bytes"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// sideVoteFailBudget is how many failed signature verifications one sending
// peer may cause in one view before its copies are ignored for evidence in
// that view. An honest relay forwards copies that verify, so any failure
// is a forgery (or a corrupted relay); a few are tolerated for transient
// corruption, and 4 caps a forging peer at 4 BLS verifies (a few ms) per
// view while staying well above what an honest peer can ever reach.
const sideVoteFailBudget = 4

// sideRoot is one recorded copy of a vote: its block hash, signature and the
// peer that delivered it ("" for a message without a network sender).
type sideRoot struct {
	hash     types.Hash
	sig      []byte
	from     string
	verified bool
}

// sideVoteEntry is the record of one (round, view, voter): roots[0] is the
// first copy, roots[1] the proven conflicting one. Never more than two.
type sideVoteEntry struct {
	roots    []sideRoot
	reported bool
}

// sideVoteView is the side record of one view this node did not lead.
type sideVoteView struct {
	view     ViewNumber
	vs       *ValidatorSet
	prepare  map[ValidatorIndex]*sideVoteEntry
	commit   map[ValidatorIndex]*sideVoteEntry
	failures map[string]int
}

// sideVoteViewFor returns the side record of view, created with vs when
// create is set and none exists. Caller must hold e.mu.
func (e *ConsensusEngine) sideVoteViewFor(view ViewNumber, vs *ValidatorSet, create bool) *sideVoteView {
	for _, b := range e.sideVoteViews {
		if b.view == view {
			return b
		}
	}
	if !create || vs == nil {
		return nil
	}
	b := &sideVoteView{view: view, vs: vs}
	e.sideVoteViews = append(e.sideVoteViews, b)
	return b
}

// closeSideVoteView is called by advanceToView with closeLedView. It keeps
// the closing view's side record (creating an empty one with the closing
// view's validator set, so late copies of a view this node did not lead are
// still checked) and drops records older than the late window.
func (e *ConsensusEngine) closeSideVoteView() {
	view := e.roundState.CurrentView()
	kept := e.sideVoteViews[:0]
	for _, b := range e.sideVoteViews {
		if b.view+lateVoteWindow >= view {
			kept = append(kept, b)
		}
	}
	for i := len(kept); i < len(e.sideVoteViews); i++ {
		e.sideVoteViews[i] = nil
	}
	e.sideVoteViews = kept
	vs := e.validatorSet()
	if vs == nil || e.isLeader(e.myIndex, view, vs) {
		return
	}
	e.sideVoteViewFor(view, vs, true)
}

// noteSideVote records a current-view vote seen by a non-leader. Caller
// must hold e.mu.
func (e *ConsensusEngine) noteSideVote(commit bool, view ViewNumber, voter ValidatorIndex, hash types.Hash, sig []byte, from string) {
	if b := e.sideVoteViewFor(view, e.validatorSet(), true); b != nil {
		e.checkSideVote(b, commit, voter, hash, sig, from)
	}
}

// checkLateSideVote checks a late vote for a view this node did not lead
// against that view's side record, if one is kept. Caller must hold e.mu.
func (e *ConsensusEngine) checkLateSideVote(commit bool, view ViewNumber, voter ValidatorIndex, hash types.Hash, sig []byte, from string) {
	if b := e.sideVoteViewFor(view, nil, false); b != nil {
		e.checkSideVote(b, commit, voter, hash, sig, from)
	}
}

// sideVerify is the side record's only signature check; it counts every
// call so tests can assert the per-peer bound.
func (e *ConsensusEngine) sideVerify(sig []byte, hash types.Hash, b *sideVoteView, voter ValidatorIndex, commit bool) bool {
	e.sideVoteVerifies++
	pk, err := b.vs.GetPublicKey(voter)
	if err != nil {
		return false
	}
	signing := e.voteSigningMessage
	if commit {
		signing = e.commitSigningMessage
	}
	return VerifyBLSSignature(sig, pk, signing(b.view, hash))
}

// sideVoteFailed charges one failed verification to peer in b's view. At
// the budget, the peer's unverified first copies are dropped so they can
// cause no further verification in this view.
func (e *ConsensusEngine) sideVoteFailed(b *sideVoteView, peer string) {
	if b.failures == nil {
		b.failures = make(map[string]int)
	}
	b.failures[peer]++
	if b.failures[peer] < sideVoteFailBudget {
		return
	}
	for _, book := range []map[ValidatorIndex]*sideVoteEntry{b.prepare, b.commit} {
		for voter, ent := range book {
			if !ent.reported && !ent.roots[0].verified && ent.roots[0].from == peer {
				delete(book, voter)
			}
		}
	}
}

// checkSideVote applies one copy of a vote to b. Caller must hold e.mu.
func (e *ConsensusEngine) checkSideVote(b *sideVoteView, commit bool, voter ValidatorIndex, hash types.Hash, sig []byte, from string) {
	if b.failures[from] >= sideVoteFailBudget {
		return
	}
	pk, err := b.vs.GetPublicKey(voter)
	if err != nil {
		return
	}
	book := b.prepare
	if commit {
		book = b.commit
	}
	if book == nil {
		book = make(map[ValidatorIndex]*sideVoteEntry)
		if commit {
			b.commit = book
		} else {
			b.prepare = book
		}
	}
	ent := book[voter]
	if ent == nil {
		book[voter] = &sideVoteEntry{roots: []sideRoot{{hash: hash, sig: append([]byte(nil), sig...), from: from}}}
		return
	}
	if ent.reported {
		return
	}
	first := &ent.roots[0]
	if hash == first.hash {
		if first.verified || bytes.Equal(sig, first.sig) {
			return
		}
		// Same root, different signature bytes: BLS signatures are
		// deterministic, so one of the two copies is forged. Keep the one
		// that verifies; this copy is checked when a conflict arrives.
		if e.sideVerify(first.sig, first.hash, b, voter, commit) {
			first.verified = true
			return
		}
		bad := first.from
		*first = sideRoot{hash: hash, sig: append([]byte(nil), sig...), from: from}
		e.sideVoteFailed(b, bad)
		return
	}

	// A different root for the same key: verify both individually.
	var failed []string
	ok1 := first.verified
	if !ok1 {
		if ok1 = e.sideVerify(first.sig, first.hash, b, voter, commit); ok1 {
			first.verified = true
		} else {
			failed = append(failed, first.from)
		}
	}
	ok2 := e.sideVerify(sig, hash, b, voter, commit)
	if !ok2 {
		failed = append(failed, from)
	}
	second := sideRoot{hash: hash, sig: append([]byte(nil), sig...), from: from, verified: true}
	switch {
	case ok1 && ok2:
		ent.roots = append(ent.roots[:1], second)
		ent.reported = true
		e.emitSideEvidence(b, commit, voter, pk.Marshal(), ent.roots[0], second)
	case ok2:
		// A forged first: the slot goes to the verified copy.
		ent.roots[0] = second
	case !ok1:
		// Neither verifies: the next copy becomes the first.
		delete(book, voter)
	}
	for _, p := range failed {
		e.sideVoteFailed(b, p)
	}
}

// emitSideEvidence emits a verified pair in the leader path's evidence shape.
func (e *ConsensusEngine) emitSideEvidence(b *sideVoteView, commit bool, voter ValidatorIndex, pk []byte, first, second sideRoot) {
	signing, kind := e.voteSigningMessage, EvidenceKindVote
	if commit {
		signing, kind = e.commitSigningMessage, EvidenceKindCommitVote
	}
	log.Warn("non-leader vote equivocation detected", "commit", commit,
		"view", b.view, "validator", voter, "hash1", first.hash, "hash2", second.hash)
	_ = e.emit(EngineOutput{
		Type:      OutputEquivocationDetected,
		View:      b.view,
		Validator: voter,
		Hash1:     first.hash,
		Hash2:     second.hash,

		EvidenceKind: kind,
		PublicKey:    pk,
		Msg1:         signing(b.view, first.hash),
		Msg2:         signing(b.view, second.hash),
		Sig1:         first.sig,
		Sig2:         second.sig,
	})
}
