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
// the last commit goes back to the highest one on the own chain and, after the halt file,
// the record on disk too: its slot for an undecided commit and its entry certificate. The
// lock and what was voted are never lowered. A start does the same again, before anything
// is signed.

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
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
	w := e.metWalkFor(h, marker, view)
	if len(w.rest) > 0 && !w.reached {
		w.rest, w.at, w.reached = e.followOn(w.at, w.rest, num)
	}
	if len(w.rest) == 0 || !w.reached {
		return false
	}
	above := e.standOn(h, w.rest, num)
	w.rest = slices.DeleteFunc(w.rest, func(c waitingCommit) bool {
		return above[c.hash] || e.foundBeside(c.hash) && e.onOtherChain(c.hash)
	})
	return len(w.rest) > 0
}

// metWalk is a walk already made: known links lead from h, committed in view, down to at
// without meeting the commits of rest. It holds for the marker and the commits of its time.
type metWalk struct {
	h, marker, top types.Hash
	view, topView  ViewNumber
	base           ViewNumber // of the marker
	changes        uint64
	at             types.Hash
	rest           []waitingCommit
	reached        bool
}

// maxMetWalks bounds the walks kept: the last commit, the lock and a retried commit or two.
const maxMetWalks = 4

// metWalkFor is the walk kept for h, or a new one. Caller must hold e.mu.
func (e *ConsensusEngine) metWalkFor(h, marker types.Hash, view ViewNumber) *metWalk {
	c := &e.ch
	k := metWalk{h: h, marker: marker, view: view, top: c.aboveMarker, topView: c.aboveView, base: e.markerView(marker), changes: c.waiting.changes}
	c.met = slices.DeleteFunc(c.met, func(w metWalk) bool {
		return w.marker != marker || w.top != k.top || w.topView != k.topView || w.base != k.base || w.changes != k.changes
	})
	for i := range c.met {
		if w := &c.met[i]; w.h == h && w.view == view {
			return w
		}
	}
	k.at = h
	k.rest = slices.DeleteFunc(e.openCommits(h, marker), func(c waitingCommit) bool { return c.view >= view })
	if len(c.met) >= maxMetWalks {
		c.met = slices.Delete(c.met, 0, 1)
	}
	c.met = append(c.met, k)
	return &c.met[len(c.met)-1]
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
func (e *ConsensusEngine) onOtherChain(h types.Hash) bool { return e.besideOwn(h, &e.ch.slot) }

// besideOwn is onOtherChain for the slot s. Caller must hold e.mu.
func (e *ConsensusEngine) besideOwn(h types.Hash, s *QuorumCertificate) bool {
	if h == (types.Hash{}) || slices.Contains(e.ch.refused, h) {
		return h != (types.Hash{})
	}
	if _, marker, present, err := e.readMarker(); err == nil && present && e.compareByHeaders(h, marker).beside() {
		return true
	}
	return s.View != 0 && !slices.Contains(e.ch.refused, s.BlockHash) && s.BlockHash != h && e.compareByHeaders(h, s.BlockHash).beside()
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

// maxRefusedCommits bounds the list. The member is halted since the first one, and from then
// on every commit is refused that is not shown to stand on the marker (foundBeside).
const maxRefusedCommits = 64

// refuseCommit records that the chain refused h as a commit of another chain.
func (e *ConsensusEngine) refuseCommit(h types.Hash) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() || e.ch.chain == nil || h == e.canonicalHeadHash() {
		return
	}
	if len(e.ch.refused) < maxRefusedCommits && !slices.Contains(e.ch.refused, h) {
		e.ch.refused = append(e.ch.refused, h)
	}
	e.leaveOtherChain()
}

// ownSlot is the certificate that stands for the own chain above the marker: the engine's
// slot, or before it has one, the first known of the undecided commits in the records, which
// is the one of the lowest view. Caller must hold e.mu.
func (e *ConsensusEngine) ownSlot(records []*ConsensusState) *QuorumCertificate {
	own := e.ch.slot
	if own.View != 0 {
		return &own
	}
	for _, st := range records {
		if st == nil || st.UndecidedCommit == nil {
			continue
		}
		if u := st.UndecidedCommit; (own.View == 0 || u.View < own.View) && !e.besideOwn(u.BlockHash, &QuorumCertificate{}) {
			own = u.Clone()
		}
	}
	return &own
}

// onOwnChain changes st so that it has no certificate of another chain than own's in its
// slot for an undecided commit and its entry. It returns the first one found, nil for none.
// Caller must hold e.mu.
func (e *ConsensusEngine) onOwnChain(st *ConsensusState, own *QuorumCertificate) (other *QuorumCertificate) {
	if u := st.UndecidedCommit; u != nil && e.besideOwn(u.BlockHash, own) {
		other, st.UndecidedCommit = u, nil
		if own.View > st.LastCommittedQC.View && !e.besideOwn(own.BlockHash, &QuorumCertificate{}) {
			c := own.Clone()
			st.UndecidedCommit = &c
		}
	}
	if q := st.EntryQC; q != nil && e.besideOwn(q.BlockHash, own) {
		other, st.EntryQC = q, nil
	}
	return other
}

// cleanRecords puts the consensus records right after two chains were found: the one in
// chaindata and the one in the separate vote store, which is first in stores. At a start the
// vote store is authoritative: it is merged into chaindata and never the other way round, so
// after a stop between the two only chaindata still has the certificate. Neither is taken up
// before both were compared again (openVoteStore), so it does not come back from there.
// Only the two slots are written, on the record as it is then, so the lock and the votes of
// both stay. found is called before the first write with a certificate of the other chain.
func (s *Service) cleanRecords(stores []kv.RwDB, found func(other *QuorumCertificate)) error {
	ce := s.consensusEngine()
	if ce == nil || !ce.isProfile1() || ce.ch.chain == nil {
		return nil
	}
	for again := true; again; {
		again = false
		before, after := make([]*ConsensusState, len(stores)), make([]*ConsensusState, len(stores))
		for i, db := range stores {
			if err := db.View(context.Background(), func(tx kv.Tx) (err error) {
				if before[i], err = LoadConsensusState(tx); err == nil {
					after[i], err = LoadConsensusState(tx)
				}
				return err
			}); err != nil {
				return err
			}
		}
		// The engine is asked outside of a write transaction (newStateHook).
		change := make([]bool, len(stores))
		ce.mu.Lock()
		var first *QuorumCertificate
		own := ce.ownSlot(after)
		for i, st := range after {
			if st == nil {
				continue
			}
			if other := ce.onOwnChain(st, own); other != nil {
				change[i] = true
				if first == nil {
					first = other
				}
			}
		}
		ce.mu.Unlock()
		if first != nil && found != nil {
			found(first)
		}
		for i, db := range stores {
			if !change[i] {
				continue
			}
			done := false
			if err := db.Update(context.Background(), func(tx kv.RwTx) error {
				now, err := LoadConsensusState(tx)
				if err != nil || now == nil || !sameSlots(now, before[i]) {
					return err
				}
				now.UndecidedCommit, now.EntryQC, done = after[i].UndecidedCommit, after[i].EntryQC, true
				return writeConsensusState(tx, now)
			}); err != nil {
				return err
			}
			if done {
				log.Warn("hotstuff: a consensus record holds no certificate of the other chain any more", "voteStore", db != s.db)
			}
			again = again || !done
		}
	}
	return nil
}

// recordStores are the stores with a consensus record, in the order cleanRecords changes them.
func (s *Service) recordStores(voteDB kv.RwDB) []kv.RwDB {
	if voteDB == nil {
		return []kv.RwDB{s.db}
	}
	return []kv.RwDB{voteDB, s.db}
}

// cleanRecordsAtStart does it before the records are merged and anything is taken up from
// them; voteDB is nil without a separate vote store. A certificate of another chain found
// here halts the member, and the file is written before the records.
func (s *Service) cleanRecordsAtStart(voteDB kv.RwDB) error {
	return s.cleanRecords(s.recordStores(voteDB), func(other *QuorumCertificate) {
		log.Error("hotstuff: the consensus record holds a certificate of another chain than the committed one", "view", other.View, "block", other.BlockHash)
		if s.safetyHalted.CompareAndSwap(false, true) {
			metricSafetyHalted.Set(1)
			s.recordSafetyHalt(fmt.Sprintf("source: the consensus record at a start\ncommit of another chain: block %s view %d", other.BlockHash.Hex(), uint64(other.View)))
		}
	})
}

// sameSlots reports whether the slots that cleanRecords changes are equal.
func sameSlots(a, b *ConsensusState) bool {
	same := func(x, y *QuorumCertificate) bool {
		return x == nil && y == nil || x != nil && y != nil && sameQC(x, y)
	}
	return same(a.UndecidedCommit, b.UndecidedCommit) && same(a.EntryQC, b.EntryQC)
}

// cleanRecordSoon has watchRecord clean the record: the fork is found with the engine mutex
// held.
func (s *Service) cleanRecordSoon() {
	select {
	case s.recordDirty <- struct{}{}:
	default:
	}
}

// watchRecord cleans the record when asked, and again until it succeeds. Start and Stop
// do it too.
func (s *Service) watchRecord() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.recordDirty:
		}
		for !s.tryCleanRecord() {
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(haltFileRetry):
			}
		}
	}
}

// tryCleanRecord cleans the record of a halted member and reports whether that is done.
func (s *Service) tryCleanRecord() bool {
	if !s.safetyHalted.Load() {
		return true
	}
	if s.db == nil {
		return true
	}
	err := s.cleanRecords(s.recordStores(s.voteDB), nil)
	if err != nil {
		log.Error("hotstuff: the consensus record still holds a certificate of the other chain, it is tried again", "err", err)
	}
	return err == nil
}
