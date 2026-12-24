// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A commit of another chain is evidence and not a commit, profile 1 only.
//
// Every verified CommitQC goes to the vote rule before anything is done with it
// (takesCommit). If the rule finds two chains, the halt is written and nothing else moves:
// not the lock, not the last commit, no marker, no row, no block is executed for it.
//
// Where its place is not known yet, the certificate is adopted and its block is fetched,
// and the question is asked again before the marker moves (commitPlace) and whenever a
// header comes. The marker also waits while the links from the block down to the marker do
// not meet a commit of an earlier view whose own header is missing. That header is asked
// for; with it the commit is carried out, or the two chains are found.
//
// A certificate can have been adopted before its chain was found to be another one. Then
// the last commit goes back to the highest one on the own chain. The lock and what was
// voted are never lowered.

package hotstuff

import (
	"errors"
	"slices"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

var (
	errCommitOtherChain = errors.New("hotstuff: the commit is on another chain than one known here")
	errCommitWaits      = errors.New("hotstuff: a commit of an earlier view is not placed yet")
)

// takesCommit gives a verified CommitQC to the vote rule and reports whether it may be
// adopted. Caller must hold e.mu.
func (e *ConsensusEngine) takesCommit(qc *QuorumCertificate) bool {
	if !e.profile1() || qc.View == 0 {
		return true
	}
	e.undecidedSlot() // of the last commit so far
	e.noteCommitted(qc)
	if e.ch.chain == nil {
		return true
	}
	if !e.foundBeside(qc.BlockHash) {
		return true
	}
	log.Error("hotstuff: a verified commit is on another chain than one known here, it is not carried out", "view", qc.View, "block", qc.BlockHash)
	return false
}

// isCommitQC reports whether a certificate that the caller verified in one of the domains
// is a CommitQC. Caller must hold e.mu.
func (e *ConsensusEngine) isCommitQC(qc *QuorumCertificate) bool {
	vs := e.resolveQCValidatorSet(qc.View, len(qc.Signers))
	// The cache tells which domain it was.
	return !e.certCache.qcCached(qc, vs, e.voteSigningMessage(qc.View, qc.BlockHash)) && e.verifyCommitQCWithSet(qc, vs) == nil
}

// earlierCommitNotMet reports whether the known links lead from h, committed in view, down
// to the marker without meeting a commit of an earlier view that is not placed. Caller must
// hold e.mu.
func (e *ConsensusEngine) earlierCommitNotMet(h types.Hash, view ViewNumber) bool {
	if !e.profile1() || e.ch.chain == nil || e.ch.aboveMarker == (types.Hash{}) || len(e.ch.waiting.list) == 0 && e.ch.aboveMarker == h {
		return false
	}
	num, marker, present, err := e.readMarker()
	if err != nil || !present || h == marker {
		return false
	}
	open := slices.DeleteFunc(e.openCommits(h, marker), func(c waitingCommit) bool {
		if c.view >= view || e.foundBeside(c.hash) && e.onOtherChain(c.hash) {
			return true
		}
		left, _ := e.followDown(c.hash, []waitingCommit{{hash: h}}, num)
		return len(left) == 0 // it stands on h
	})
	rest, reached := e.followDown(h, open, num)
	return reached && len(rest) > 0
}

// commitPlace says whether the commit of h in view may be carried out here: nil, or one of the two
// errors above.
func (e *ConsensusEngine) commitPlace(h types.Hash, view ViewNumber) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() || e.ch.chain == nil {
		return nil
	}
	e.committedHead() // the headers that came since
	e.proveFork()
	switch {
	case e.foundBeside(h):
		return errCommitOtherChain
	case e.earlierCommitNotMet(h, view):
		return errCommitWaits
	}
	return nil
}

// undecidedSlot is the certificate for the record's slot of an undecided commit, nil for
// none: the last commit, but an earlier one stays until it is placed or the last commit is
// shown to stand on it. Caller must hold e.mu.
func (e *ConsensusEngine) undecidedSlot() *QuorumCertificate {
	last, slot := e.roundState.LastCommittedQC(), &e.ch.slot
	if !e.commitUndecided(last) {
		return nil
	}
	if slot.View == 0 || slot.View >= last.View || !e.commitUndecided(slot) || e.standsOn(last.BlockHash, slot.BlockHash) {
		*slot = last.Clone()
	}
	return slot
}

// standsOn reports whether the known links lead from h down to low above the marker. Caller
// must hold e.mu.
func (e *ConsensusEngine) standsOn(h, low types.Hash) bool {
	if h == low || e.ch.chain == nil {
		return h == low
	}
	num, _, _, err := e.readMarker()
	rest, _ := e.followDown(h, []waitingCommit{{hash: low}}, num)
	return err == nil && len(rest) == 0
}

// onOtherChain reports whether the headers show h beside the marker or beside the commit
// of the slot, which was known before it. Caller must hold e.mu.
func (e *ConsensusEngine) onOtherChain(h types.Hash) bool {
	if h == (types.Hash{}) || h == e.ch.refused {
		return h != (types.Hash{})
	}
	if _, marker, present, err := e.readMarker(); err == nil && present && e.compareByHeaders(h, marker).beside() {
		return true
	}
	s := e.ch.slot
	return s.View != 0 && s.BlockHash != e.ch.refused && s.BlockHash != h && e.compareByHeaders(h, s.BlockHash).beside()
}

// leaveOtherChain takes the last commit back to the highest one on the own chain after two
// chains were found, and gives up an entry certificate of the other one. Caller must hold e.mu.
func (e *ConsensusEngine) leaveOtherChain() {
	if last := e.roundState.LastCommittedQC(); e.onOtherChain(last.BlockHash) {
		own := e.persistedCommitted
		if s := e.ch.slot; s.View > own.View && !e.onOtherChain(s.BlockHash) {
			own = s
		}
		log.Error("hotstuff: the last commit is on another chain, it is taken back to the one on the own chain; the lock stays",
			"view", last.View, "block", last.BlockHash, "ownView", own.View, "ownBlock", own.BlockHash,
			"lockView", e.roundState.LockedQC().View, "lockBlock", e.roundState.LockedQC().BlockHash)
		e.roundState.setCommitted(own.Clone())
		e.ch.slot = own.Clone()
	}
	if e.entryQC != nil && e.onOtherChain(e.entryQC.BlockHash) {
		e.entryQC = nil
	}
}

// refuseCommit records that the chain refused h as a commit of another chain.
func (e *ConsensusEngine) refuseCommit(h types.Hash) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() || e.ch.chain == nil || h == e.canonicalHeadHash() {
		return
	}
	e.ch.refused = h
	e.leaveOtherChain()
}
