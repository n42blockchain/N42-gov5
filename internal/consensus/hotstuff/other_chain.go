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
// header comes. A commit that stands on the marker does not wait for another one whose
// place is not known: that one is kept and asked for, and compared once it has a place. If
// it is on another chain then, the halt says what was carried out here; the marker is not
// taken back.
//
// A certificate can have been adopted before its chain was found to be another one. Then
// the last commit goes back to the highest one on the own chain and, after the evidence,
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
	"github.com/n42blockchain/N42/modules"
)

var errCommitOtherChain = errors.New("hotstuff: the commit is on another chain than one known here")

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
		if qc.View > e.ch.heard.View {
			e.ch.heard = qc.Clone()
		}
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

// commitPlace compares the commit of h with the known ones before it is carried out here:
// nil, or errCommitOtherChain.
func (e *ConsensusEngine) commitPlace(h types.Hash) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() || e.ch.chain == nil {
		return nil
	}
	said := e.ch.fork.said
	e.committedHead() // the headers that came since
	e.askLater(false) // also while the member waits for a source
	e.proveFork()
	// A fork found without comparing the two by their headers does not show which chain is the
	// own one: neither of the two is carried out.
	f := &e.ch.fork
	if e.foundBeside(h) || e.ch.src.noBase != "" || f.said != said || f.said != "" && (h == f.a || h == f.b) {
		return errCommitOtherChain
	}
	num, marker, present, err := e.readMarker()
	if err != nil || !present || h == marker {
		return nil
	}
	// A late one without a header holds nothing (late_commits.go).
	open := slices.DeleteFunc(e.openCommits(h, marker), func(c waitingCommit) bool { return c.late && !c.placed })
	other, noPlace, whole := e.notOnOneChain(h, marker, num, open)
	if whole && len(other) > 0 {
		n, _, _ := e.headerOrLink(other[0].hash)
		e.noteForkedCommit(other[0].hash, n, h, h)
		return errCommitOtherChain
	}
	if c := &e.ch; !noPlace {
		c.from, c.fromNum, c.fromStart = types.Hash{}, 0, false
	} else if c.from == (types.Hash{}) {
		c.from, c.fromNum = marker, num
		log.Warn("hotstuff: the committed head moves while a verified commit of a later view has no place, that one is compared once its header is here",
			"block", h, "from", marker, "fromNumber", num)
	}
	return nil
}

// lastForRecord is the last commit for the record's slot: an undecided one of a view before the
// current one counts also when the service was not told of it (its queue was full) or when it
// came in the header of an imported block. One of the current view counts once it is the lock,
// which the next signature may rest on. Any other needs the entry first. Caller must hold e.mu.
func (e *ConsensusEngine) lastForRecord() *QuorumCertificate {
	last, h, view := e.roundState.LastCommittedQC(), &e.ch.heard, e.roundState.CurrentView()
	taken := h.View < view || h.View == view && e.roundState.LockedQC().BlockHash == h.BlockHash
	if e.profile1() && e.ch.chain != nil && h.View > last.View && taken && e.commitUndecided(h) {
		return h
	}
	return last
}

// undecidedSlot is the certificate for the record's slot of an undecided commit, nil for
// none: the last commit, but an earlier one stays while the vote rule holds it, also when a
// later commit was carried out. The rule lets go of it once a later one is shown to stand
// on it. Caller must hold e.mu.
func (e *ConsensusEngine) undecidedSlot() *QuorumCertificate {
	last, slot := e.lastForRecord(), &e.ch.slot
	if slot.View != 0 && slot.View < last.View && e.heldCommit(slot.BlockHash) {
		return slot
	}
	if !e.commitUndecided(last) {
		return nil
	}
	*slot = last.Clone()
	return slot
}

// heldCommit reports whether the vote rule holds h as a commit without a place on the own
// chain. Caller must hold e.mu.
func (e *ConsensusEngine) heldCommit(h types.Hash) bool {
	_, waits := e.ch.waiting.index[h]
	return e.profile1() && e.ch.chain != nil && (waits || h == e.ch.aboveMarker)
}

// standsOn reports whether the known links lead from h down to low above the marker. Caller
// must hold e.mu.
func (e *ConsensusEngine) standsOn(h, low types.Hash) bool {
	if h == low || e.ch.chain == nil {
		return h == low
	}
	num, _, _, err := e.readMarker()
	return err == nil && len(e.followDown(h, []waitingCommit{{hash: low}}, num)) == 0
}

// onOtherChain reports whether the headers show h beside the marker or beside the commit
// of the slot, which was known before it. Caller must hold e.mu.
func (e *ConsensusEngine) onOtherChain(h types.Hash) bool { return e.besideOwn(h, &e.ch.slot) }

// besideOwn is onOtherChain for the slot s. Caller must hold e.mu.
func (e *ConsensusEngine) besideOwn(h types.Hash, s *QuorumCertificate) bool {
	if h == (types.Hash{}) || slices.Contains(e.ch.refused, h) {
		return h != (types.Hash{})
	}
	if _, marker, present, err := e.readMarker(); err == nil && present && e.compareWhole(h, marker).beside() {
		return true
	}
	return s.View != 0 && !slices.Contains(e.ch.refused, s.BlockHash) && s.BlockHash != h && e.compareWhole(h, s.BlockHash).beside()
}

// leaveOtherChain takes the last commit back to the highest one on the own chain after two
// chains were found, and gives up an entry certificate of the other one. Caller must hold e.mu.
func (e *ConsensusEngine) leaveOtherChain() {
	e.noteOthers(e.otherBlocks())
	if e.onOtherChain(e.ch.heard.BlockHash) {
		e.ch.heard = QuorumCertificate{}
	}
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

// otherBlocks are the blocks held or named here as commits, or by the lock or the entry
// certificate, that the headers show on the other chain. Caller must hold e.mu.
func (e *ConsensusEngine) otherBlocks() (others []types.Hash) {
	c := &e.ch
	named := append([]types.Hash{c.forked, c.fork.b, c.aboveMarker, c.src.known.hash, c.slot.BlockHash,
		e.roundState.LockedQC().BlockHash, e.roundState.LastCommittedQC().BlockHash}, c.refused...)
	if e.entryQC != nil {
		named = append(named, e.entryQC.BlockHash)
	}
	for _, w := range c.waiting.list {
		named = append(named, w.hash)
	}
	for _, h := range named {
		if !slices.Contains(others, h) && e.onOtherChain(h) {
			others = append(others, h)
		}
	}
	return others
}

// noteOthers tells the writers of the consensus record the blocks of the other chain, in
// addition to those they know. Caller must hold e.mu.
func (e *ConsensusEngine) noteOthers(others []types.Hash) {
	var all []types.Hash
	if known := e.others.Load(); known != nil {
		all = slices.Clone(*known)
	}
	n := len(all)
	for _, h := range others {
		if !slices.Contains(all, h) {
			all = append(all, h)
		}
	}
	if len(all) > n || e.others.Load() == nil {
		e.others.Store(&all)
	}
}

// recordStores are the stores with a consensus record. At a start the vote store is
// authoritative: it is merged into chaindata and never the other way round. So it is put
// right first, and after a stop between the two only chaindata still names the other chain.
// It is not taken up from there: a start puts both right before the merge.
func (s *Service) recordStores(voteDB kv.RwDB) []kv.RwDB {
	if voteDB == nil {
		return []kv.RwDB{s.db}
	}
	return []kv.RwDB{voteDB, s.db}
}

// cleanRecordsAtStart takes certificates of another chain out of the records before these
// are merged and anything is taken up from them; voteDB is nil without a separate vote
// store. One found here halts the member, and the evidence and the file are written before the
// records. Only the slot of an undecided commit and the entry change, lock and votes stay. The
// evidence of a fork found before halts the member first of all.
func (s *Service) cleanRecordsAtStart(voteDB kv.RwDB) error {
	stores := s.recordStores(voteDB)
	if err := s.restoreForkEvidence(stores); err != nil {
		return err
	}
	ce := s.consensusEngine()
	if ce == nil || !ce.isProfile1() || ce.ch.chain == nil {
		return nil
	}
	var records []*ConsensusState
	var certs []QuorumCertificate // all that the stores have
	for _, db := range stores {
		if err := db.View(s.ctx, func(tx kv.Tx) error {
			st, err := LoadConsensusState(tx)
			if err != nil {
				return err
			}
			if st != nil {
				records = append(records, st)
				certs = append(certs, st.LastCommittedQC, st.LockedQC)
				for _, qc := range []*QuorumCertificate{st.UndecidedCommit, st.EntryQC} {
					if qc != nil {
						certs = append(certs, *qc)
					}
				}
			}
			v, err := tx.GetOne(modules.HotStuffState, keptCommitsKey)
			if kept, bad := decodeKeptCommits(v); bad == nil { // loadKeptCommits says if not
				certs = append(certs, kept...)
			}
			return err
		}); err != nil {
			return err
		}
	}
	if a, b := ce.twoOfOneView(records); a != nil {
		log.Error("hotstuff: the consensus record holds verified certificates of one view for two blocks", "view", a.View, "block", a.BlockHash, "other", b.BlockHash)
		s.haltAtStart(ce, stores, fmt.Sprintf("source: the consensus record at a start\ntwo certificates of view %d: block %s and block %s",
			uint64(a.View), a.BlockHash.Hex(), b.BlockHash.Hex()), []namedCert{{a.BlockHash, a.View}, {b.BlockHash, b.View}}, certs)
	}
	others := ce.othersInRecords(records)
	if len(others) == 0 {
		return nil
	}
	log.Error("hotstuff: the consensus record holds a certificate of another chain than the committed one", "blocks", others)
	marker := ce.committedMarker()
	s.haltAtStart(ce, stores, fmt.Sprintf("source: the consensus record at a start\ncommit of another chain: block %s\ncommitted head: block %s",
		others[0].Hex(), marker.Hex()), []namedCert{{hash: others[0]}, {hash: marker}}, certs)
	for _, db := range stores {
		if err := db.Update(s.ctx, func(tx kv.RwTx) error {
			st, err := LoadConsensusState(tx)
			if err != nil || st == nil || !st.dropSlots(others) {
				return err
			}
			return writeConsensusState(tx, st)
		}); err != nil {
			return err
		}
	}
	return nil
}

// haltAtStart halts the member for two named certificates and writes that before it returns.
func (s *Service) haltAtStart(ce *ConsensusEngine, stores []kv.RwDB, evidence string, named []namedCert, from []QuorumCertificate) {
	s.haltRecording.Add(1)
	defer s.haltRecording.Add(-1)
	first := s.haltOnTwoChains()
	ce.mu.Lock()
	certs := ce.forkCertificates(named, from)
	r := s.newHalt(first, s.engine.DataDir(), evidence, ce.certificateLines(named, certs)+ce.haltLinks(), certs, stores)
	if r != nil {
		ce.ch.fork.evidence, ce.ch.fork.named, ce.ch.fork.certs = evidence, named, certs
	}
	ce.mu.Unlock()
	s.writeHalt(r, true)
}

func (e *ConsensusEngine) committedMarker() types.Hash {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.canonicalHeadHash()
}

// twoOfOneView returns two certificates of the records that are of one view, name two blocks
// and both verify, whatever their kinds: more than f members signed twice.
func (e *ConsensusEngine) twoOfOneView(records []*ConsensusState) (a, b *QuorumCertificate) {
	e.mu.Lock()
	defer e.mu.Unlock()
	first := make(map[ViewNumber]*QuorumCertificate)
	verified := func(qc *QuorumCertificate) bool {
		vs, exact := e.exactSetForViewLocked(qc.View)
		return exact && e.verifyRestoreQCLocked(qc, vs) == nil
	}
	for _, st := range records {
		for _, qc := range []*QuorumCertificate{&st.LastCommittedQC, st.UndecidedCommit, &st.LockedQC, st.EntryQC} {
			if qc == nil || qc.View == 0 {
				continue
			}
			if o := first[qc.View]; o == nil {
				first[qc.View] = qc
			} else if o.BlockHash != qc.BlockHash && verified(qc) {
				if verified(o) {
					return o, qc
				}
				first[qc.View] = qc
			}
		}
	}
	return nil, nil
}

// othersInRecords are the blocks of verified CommitQCs in the records' two slots, or their
// lock, that the headers show beside the marker, or beside the own chain above it: the first known of the
// undecided commits stands for that, which is the one of the lowest view.
func (e *ConsensusEngine) othersInRecords(records []*ConsensusState) (others []types.Hash) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var own QuorumCertificate
	for _, st := range records {
		if u := st.UndecidedCommit; u != nil && (own.View == 0 || u.View < own.View) && !e.onOtherChain(u.BlockHash) && e.verifiedCommitQC(u) {
			own = *u
		}
	}
	for _, st := range records {
		for _, qc := range []*QuorumCertificate{st.UndecidedCommit, st.EntryQC, &st.LockedQC} {
			// Entry certificate and lock are mostly of the first round. Their block beside a
			// committed one is an ordinary end of a view, no second chain.
			if qc != nil && !slices.Contains(others, qc.BlockHash) && e.besideOwn(qc.BlockHash, &own) && e.verifiedCommitQC(qc) {
				others = append(others, qc.BlockHash)
			}
		}
	}
	if len(others) > 0 {
		e.noteOthers(others)
	}
	return others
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

// tryCleanRecord writes the record of a halted member again and reports whether that is
// done: a write leaves out what lies on the other chain (offOtherChain).
func (s *Service) tryCleanRecord() bool {
	ce := s.consensusEngine()
	if s.db == nil || ce == nil {
		return true
	}
	state := ce.SnapshotState() // waits until the engine has let go of the other chain
	if state.seen == nil {
		return true // no fork was found
	}
	for _, db := range s.recordStores(s.voteDB) {
		if err := db.Update(context.Background(), func(tx kv.RwTx) error { return SaveConsensusState(tx, state) }); err != nil {
			log.Error("hotstuff: the consensus record still holds a certificate of the other chain, it is tried again", "err", err)
			return false
		}
	}
	return true
}
