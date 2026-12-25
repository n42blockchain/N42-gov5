// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The sources of the committed head on profile 1: the committed-head marker, the
// CommitQCs of the vote record, and the CommitQCs in stored headers. Of all
// verified commits the highest counts (waiting_commits.go keeps the others). A
// source that cannot be read is reported once and does not make the member wait
// while another one is here.
//
// A member that has no source on a chain with blocks waits for a CommitQC from its
// peers. That one may be old, so it ends the wait only when the member's lock is
// not above it, or when the lock's block is its block or a descendant.

package hotstuff

import (
	"errors"
	"slices"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// commitSources is guarded by the engine mutex.
type commitSources struct {
	// known is the verified commit of the highest view, view 0 when there is none.
	// It is kept when the marker reaches it: it stands in if the marker is lost.
	known struct {
		hash types.Hash
		view ViewNumber
	}
	// stored is the last commit taken from this node's own stores.
	stored types.Hash
	// waitsForCommit: the member found no source and may not vote until a CommitQC
	// passes endsWait.
	waitsForCommit bool
	// conflict: a verified commit and the lock are on different chains.
	conflict *consensus.ConflictingCommitError
	// unproven: they seem to be, but it is not proven. The votes wait, and each round
	// of commit_ask.go looks again.
	unproven bool
	// noBase says why no block can be taken for the missing marker (missing_marker.go). No
	// vote is given and no commit carried out until an operator has decided.
	noBase string
	// genesisErr says why it is not known whether genesis is the last commit.
	genesisErr error
	// markerErr and storedErr are the errors logged of the marker and of the stored
	// commit, empty while the source can be used.
	markerErr, storedErr string
}

// readMarker reads the committed-head marker. Off profile 1 an unreadable one
// counts as the plain reader has it. Caller must hold e.mu.
func (e *ConsensusEngine) readMarker() (num uint64, hash types.Hash, present bool, err error) {
	num, hash, present, err = e.ch.chain.CommittedHead()
	if !e.profile1() && errors.Is(err, errMarkerUnreadable) {
		err = nil
	}
	return num, hash, present, err
}

// noteSource takes a verified CommitQC into the vote rule. Caller must hold e.mu.
func (e *ConsensusEngine) noteSource(qc *QuorumCertificate) {
	if e.ch.commits.widens(qc.BlockHash, qc.View) {
		e.noteViews(qc)
		e.keepCommit(qc)
		e.completeEvidence()
	}
	e.compareOneView(qc)
	for _, cert := range []*QuorumCertificate{e.roundState.LockedQC(), e.entryQC} {
		if cert != nil && cert.View == qc.View {
			e.commitAgainstCert(qc.BlockHash, qc.View, cert, qc)
		}
	}
	e.noteUnplacedCommit(qc)
	if k := &e.ch.src.known; qc.View > k.view {
		k.hash, k.view = qc.BlockHash, qc.View
	}
	e.noteVerifiedCommit(qc.BlockHash, qc.View)
}

// noteViews keeps the view of a verified CommitQC for the comparison with later certificates.
// Caller must hold e.mu.
func (e *ConsensusEngine) noteViews(qc *QuorumCertificate) {
	marker := types.Hash{}
	if e.ch.chain != nil {
		marker = e.canonicalHeadHash()
	}
	e.ch.commits.note(qc.BlockHash, qc.View, func(h types.Hash) bool { return h == marker || e.heldCommit(h) })
	if l := &e.ch.later; len(l.fresh) < maxLaterFresh {
		l.fresh = append(l.fresh, qc.BlockHash)
	}
}

// compareOneView compares a verified certificate with the verified commits of its view.
// One view has one certified block, so another block is proof of two chains, and no
// header is needed to see it. Caller must hold e.mu.
func (e *ConsensusEngine) compareOneView(qc *QuorumCertificate) {
	if !e.profile1() || qc.View == 0 {
		return
	}
	if e.besideKnownCommit(qc) {
		e.commitAgainstCert(e.ch.src.known.hash, qc.View, qc)
	}
	if e.ch.aboveMarker != (types.Hash{}) && e.ch.aboveOwn == qc.View {
		e.commitAgainstCert(e.ch.aboveMarker, qc.View, qc)
	}
	w := e.ch.waiting.list // by rising view
	for i := len(w) - 1; i >= 0 && w[i].view >= qc.View; i-- {
		if w[i].view == qc.View {
			e.commitAgainstCert(w[i].hash, qc.View, qc)
		}
	}
}

// besideKnownCommit reports whether qc is of the view of the highest verified commit and
// for another block. Its signatures need not be checked yet. Caller must hold e.mu.
func (e *ConsensusEngine) besideKnownCommit(qc *QuorumCertificate) bool {
	k := &e.ch.src.known
	return e.profile1() && e.ch.src.conflict == nil && k.view != 0 && qc.View == k.view && qc.BlockHash != k.hash
}

// commitAgainstCert keeps the verified commit of view for c and cert, of that view for another
// block, as a conflict: they are proof of two chains (commitBesideLock). cert and more may be
// held nowhere else, so they are given to the evidence. Caller must hold e.mu.
func (e *ConsensusEngine) commitAgainstCert(c types.Hash, view ViewNumber, cert *QuorumCertificate, more ...*QuorumCertificate) bool {
	f := &e.ch.fork
	if e.ch.chain == nil || e.ch.src.conflict != nil || f.named != nil || cert.BlockHash == c || cert.View != view {
		return false
	}
	before := f.certs
	for _, qc := range append(more, cert) {
		f.certs = append(slices.Clip(f.certs), qc.Clone())
	}
	if !e.commitBesideLock(c, view, cert) {
		f.certs = before
		return false
	}
	cNum, _, _ := e.headerOrLink(c)
	num, _, _ := e.headerOrLink(cert.BlockHash)
	e.ch.src.conflict = &consensus.ConflictingCommitError{Target: c, TargetNumber: cNum, Height: min(num, cNum),
		Committed: cert.BlockHash, Incoming: c, CommittedHead: cert.BlockHash, CommittedHeadNumber: num}
	log.Error("ALARM hotstuff: a verified commit and another certificate of its view are for two blocks; no block gets a vote",
		"committedBlock", c, "view", view, "certified", cert.BlockHash)
	return true
}

// sourceOfCommits reports whether the member has a source of the committed head or
// needs none, being at genesis. present and unreadable say what the marker is.
// Caller must hold e.mu.
func (e *ConsensusEngine) sourceOfCommits(present, unreadable bool) bool {
	s := &e.ch.src
	if s.conflict != nil || s.unproven || s.noBase != "" {
		return false
	}
	if !present && s.known.view == 0 {
		// Without a marker only a chain at genesis allows a vote, and one that
		// cannot be read is not the same as none.
		isCommit, err := false, error(nil)
		if !unreadable {
			isCommit, err = e.genesisIsLastCommit()
		}
		s.genesisErr = err
		s.waitsForCommit = !isCommit
		return isCommit
	}
	if !present && e.ch.aboveMarker != s.known.hash {
		e.noteVerifiedCommit(s.known.hash, s.known.view) // the marker had reached it
	}
	if s.waitsForCommit && (present || e.endsWait(s.known.hash, s.known.view)) {
		s.waitsForCommit = false
		log.Info("hotstuff: the committed head is known, the votes go on", "view", s.known.view, "block", s.known.hash)
	}
	return !s.waitsForCommit
}

// endsWait reports whether the CommitQC of view for block c lets a member without
// another source vote again: its lock is not above it, or the lock's block is c or a
// descendant. Two chains are kept as a conflict. Caller must hold e.mu.
func (e *ConsensusEngine) endsWait(c types.Hash, view ViewNumber) bool {
	e.ch.src.unproven = false
	lock := e.highestLock()
	if view > lock.View || lock.BlockHash == c {
		return true
	}
	cNum, _, placed := e.ch.chain.HeaderInfo(c)
	num, _, lockPlaced := e.ch.chain.HeaderInfo(lock.BlockHash)
	other := view == lock.View
	if !other {
		if !placed || !lockPlaced {
			return false
		}
		low, lowNum, high, highNum := c, cNum, lock.BlockHash, num
		if num < cNum {
			low, lowNum, high, highNum = high, highNum, low, lowNum
		}
		if e.canonicalAt(low, lowNum) && e.canonicalAt(high, highNum) {
			return num >= cNum
		}
		at, known := e.ancestorAt(high, highNum, low, lowNum)
		if !known {
			return false
		}
		if at == low {
			return num >= cNum
		}
	}
	if other && (e.ch.src.conflict != nil || e.commitAgainstCert(c, view, lock)) {
		return false
	}
	found := laterNothing
	if !other {
		left := chMaxWalk
		found = e.judgeLater(c, commitViews{view, view}, laterCert{hash: lock.BlockHash, view: lock.View, qc: lock}, &left)
	}
	switch found {
	case laterHeld:
		return false // heldByLater holds the votes, sayLater names it
	case laterNothing:
		e.ch.src.unproven = true
		log.Warn("hotstuff: a verified commit and the lock are not shown to be on one chain, a signature or a header is missing; the votes wait",
			"committedBlock", c, "committedView", view, "lock", lock.BlockHash, "lockView", lock.View)
		return false
	}
	e.ch.src.conflict = &consensus.ConflictingCommitError{Target: c, TargetNumber: cNum, Height: min(num, cNum),
		Committed: lock.BlockHash, Incoming: c, CommittedHead: lock.BlockHash, CommittedHeadNumber: num}
	log.Error("ALARM hotstuff: a verified commit and the lock are on different chains; no block gets a vote",
		"committedBlock", c, "committedView", view, "lock", lock.BlockHash, "lockView", lock.View)
	return false
}

// lockBesideCommit compares the last commit with a lock of the same view, which came since or
// was there first. One of a later view is compared by askLater. Caller must hold e.mu.
func (e *ConsensusEngine) lockBesideCommit() {
	s, last, lock := &e.ch.src, e.roundState.LastCommittedQC(), e.highestLock()
	if s.conflict != nil || e.ch.forked != (types.Hash{}) || last.View == 0 || lock.View != last.View || lock.BlockHash == last.BlockHash {
		return
	}
	e.commitAgainstCert(last.BlockHash, last.View, lock)
}

// highestLock is the lock, or the entry certificate if that is higher and its block
// is here. Without its block it is no lock: the block may be lost everywhere, and
// whoever signed for it in the second round has a lock of its own on disk. Caller
// must hold e.mu.
func (e *ConsensusEngine) highestLock() *QuorumCertificate {
	lock := e.roundState.LockedQC()
	if e.entryQC != nil && e.entryQC.View > lock.View {
		if _, _, ok := e.ch.chain.HeaderInfo(e.entryQC.BlockHash); ok {
			return e.entryQC
		}
	}
	return lock
}

// commitAgainstLock compares the highest verified commit with the lock, as endsWait
// does, for a member that need not wait. It returns the conflict of two chains.
func (e *ConsensusEngine) commitAgainstLock() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := &e.ch.src
	if !e.profile1() || e.ch.chain == nil {
		return nil
	}
	e.askLater(true) // what the record holds is compared before anything is signed
	if s.known.view == 0 {
		return nil
	}
	if s.conflict == nil {
		e.endsWait(s.known.hash, s.known.view)
	}
	if s.conflict == nil {
		return nil
	}
	return s.conflict
}

// WaitsForCommit reports whether the member waits for a CommitQC, the blocks whose
// headers it needs, also while it does not wait, and a conflict that was found.
func (e *ConsensusEngine) WaitsForCommit() (waits bool, need []types.Hash, conflict error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() || e.ch.chain == nil {
		return false, nil, nil
	}
	s := &e.ch.src
	if s.unproven {
		e.endsWait(s.known.hash, s.known.view)
	}
	e.committedHead()
	e.lockBesideCommit()
	e.askLater(true)
	missing := e.belowTheLock()
	if missing != (types.Hash{}) {
		need = e.askForHeader(need, missing, 0)
	}
	e.notesUnknownMarker()
	e.sayHold(missing)
	e.sayLater()
	e.proveFork()
	if s.conflict != nil {
		return true, nil, s.conflict
	}
	if (s.waitsForCommit || s.unproven) && s.known.view != 0 {
		for _, h := range []types.Hash{s.known.hash, e.highestLock().BlockHash} {
			if _, _, ok := e.ch.chain.HeaderInfo(h); !ok {
				need = append(need, h)
			}
		}
	}
	// The highest commit is above the marker as far as known: votes are held for it.
	if rc := e.ch.aboveMarker; rc != (types.Hash{}) && !slices.Contains(need, rc) {
		if _, _, ok := e.headerOrLink(rc); !ok || e.onlyLinked(rc) {
			need = e.askForHeader(need, rc, 0)
		}
		if m := e.missingLink(rc); m != (types.Hash{}) && !slices.Contains(need, m) {
			need = e.askForHeader(need, m, 0)
		}
	}
	if e.ch.gap != (types.Hash{}) {
		if _, _, ok := e.headerOrLink(e.ch.gap); ok {
			e.ch.gap = types.Hash{}
		} else {
			need = e.askForHeader(need, e.ch.gap, e.ch.gapNum)
		}
	}
	if h, num := e.lateGap(); h != (types.Hash{}) && !slices.Contains(need, h) {
		need = e.askForHeader(need, h, num)
	}
	return s.waitsForCommit || s.unproven || s.noBase != "", need, nil
}

// holdLogEvery is the time between two lines about a commit that the votes wait for.
const holdLogEvery = time.Minute

// sayHold names the lowest known commit without a header, as long as there is one. missing
// is the block that is not here below the lock, if any. Caller must hold e.mu.
func (e *ConsensusEngine) sayHold(missing types.Hash) {
	if time.Since(e.ch.holdSaid) < holdLogEvery {
		return
	}
	if s := &e.ch.src; s.noBase != "" {
		e.ch.holdSaid = time.Now()
		log.Error("hotstuff: the committed-head marker is missing and the sources for it are on two chains; no vote is given and no commit carried out, an operator has to decide", "evidence", s.noBase)
		return
	} else if s.waitsForCommit {
		e.ch.holdSaid = time.Now()
		log.Error("hotstuff: no committed head is known here: no marker that can be read, not at genesis, and no commit in the record or the stored headers can be used; no vote is given until a verified commit comes, the peers are asked",
			"voteFloor", e.voteFloor, "err", s.genesisErr)
		return
	}
	if e.sayUnknownMarker() {
		e.ch.holdSaid = time.Now()
		return
	}
	for _, c := range e.openCommits(types.Hash{}, e.canonicalHeadHash()) {
		if _, _, here := e.headerOrLink(c.hash); !here && !c.late {
			e.ch.holdSaid = time.Now()
			log.Warn("hotstuff: the votes wait for the header of a verified commit, it is asked for", "view", c.view, "block", c.hash, "missingBelowTheLock", missing)
			return
		}
	}
	if rc := e.ch.aboveMarker; rc != (types.Hash{}) && e.gapBelowHighest() {
		e.ch.holdSaid = time.Now()
		log.Warn("hotstuff: the votes wait for a header between the committed head and a verified commit, it is asked for", "view", e.ch.aboveView, "block", rc, "missing", e.missingLink(rc))
	}
}

// lockMissing reports whether h is the block of the lock, or of the entry
// certificate above it, and its header is not here.
func (e *ConsensusEngine) lockMissing(h types.Hash) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	lock := e.roundState.LockedQC()
	entry := e.entryQC != nil && e.entryQC.View > lock.View && h == e.entryQC.BlockHash
	if e.ch.chain == nil || !entry && h != lock.BlockHash {
		return false
	}
	_, _, ok := e.ch.chain.HeaderInfo(h)
	return !ok
}

// reportSource logs an unusable source once for each change of reported, its state.
// Caller must hold e.mu.
func (e *ConsensusEngine) reportSource(reported *string, what string, ctx ...interface{}) {
	s := &e.ch.src
	if *reported == what {
		return
	}
	*reported = what
	metricCommitSourceUnusable.Inc()
	log.Error("hotstuff: a source of the committed head cannot be used; the highest verified commit counts, and without one the votes wait",
		append(ctx, "knownCommitView", s.known.view, "knownCommit", s.known.hash)...)
}

// TakeCommitQC takes a CommitQC that came by another road than a consensus
// message: once verified, it raises the lock, moves the view and commits as any
// other (adoptQC). Profile 1 only.
func (e *ConsensusEngine) TakeCommitQC(qc *QuorumCertificate, source string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.takeCommitQCLocked(qc, source)
}

// CheckCommitQC verifies qc as TakeCommitQC does.
func (e *ConsensusEngine) CheckCommitQC(qc *QuorumCertificate) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.checkCommitQCLocked(qc)
}

// takeWhileWaiting takes qc if the member waits for a CommitQC and it verifies.
func (e *ConsensusEngine) takeWhileWaiting(qc *QuorumCertificate, source string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ch.src.waitsForCommit && e.takeCommitQCLocked(qc, source) == nil
}

func (e *ConsensusEngine) takeCommitQCLocked(qc *QuorumCertificate, source string) error {
	if err := e.checkCommitQCLocked(qc); err != nil {
		return err
	}
	e.eventsStarted = true
	_, err := e.adoptQC(qc, adoptSrc{name: source})
	if err == nil {
		e.noteCommitted(qc) // also when it is no news to adoptQC
	}
	return err
}

// takeStoredCommit is TakeCommitQC for one of this node's own stores, a source by
// itself. Below the current view and with its carrier canonical it only raises the
// lock and is kept until its link is shown.
func (e *ConsensusEngine) takeStoredCommit(qc *QuorumCertificate, lockOnly bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.checkCommitQCLocked(qc); err != nil {
		return err
	}
	e.noteRestartCommitted(qc)
	if e.committedHead(); e.foundBeside(qc.BlockHash) {
		return errCommitOtherChain
	}
	src := adoptSrc{name: "stored-header"}
	if lockOnly && qc.View < e.roundState.CurrentView() {
		e.raiseLockInPlace(qc, src)
		return nil
	}
	_, err := e.adoptQC(qc, src)
	return err
}

var errNoCommitQC = errors.New("hotstuff: no CommitQC of this chain")

func (e *ConsensusEngine) checkCommitQCLocked(qc *QuorumCertificate) error {
	if !e.profile1() || qc == nil || qc.View == 0 || !certViewValid(qc.View) || qc.BlockHash == (types.Hash{}) {
		return errNoCommitQC
	}
	return e.verifyCommitQCWithSet(qc, e.p1Set)
}

// noteHeaderCommit makes a verified CommitQC of a stored header known to the vote
// rule before its block becomes canonical, which can take a while, and raises the
// lock to it. One of the current view or above raises no lock: that needs the entry
// of its next view, and headers of a catch-up move no view. Profile 1 only.
func (e *ConsensusEngine) noteHeaderCommit(qc *QuorumCertificate) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.noteHeaderCommitLocked(qc)
}

func (e *ConsensusEngine) noteHeaderCommitLocked(qc *QuorumCertificate) {
	if !e.profile1() {
		return
	}
	if e.takesCommit(qc) && qc.View < e.roundState.CurrentView() {
		e.raiseLockInPlace(qc, adoptSrc{name: "imported-header", quiet: true})
	}
}

// offerHeaderCommit is noteHeaderCommit for a CommitQC in the header of an imported block
// that commits nothing here: its block is missing, or a canonical row is at its height. It
// is verified first, which the header's own check did before. One that the rule holds, or
// that is placed close below the marker, as the usual import has it, is passed over, unless
// its view is news for a commit that is known.
func (e *ConsensusEngine) offerHeaderCommit(qc *QuorumCertificate) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() || e.ch.chain == nil {
		return
	}
	_, known := e.ch.commits.views[qc.BlockHash]
	news := known && e.ch.commits.widens(qc.BlockHash, qc.View)
	if !news && (e.holdsCommit(qc.BlockHash) || e.placedNearMarker(qc.BlockHash)) ||
		e.verifyCommitQCWithSet(qc, e.resolveQCValidatorSet(qc.View, len(qc.Signers))) != nil {
		return
	}
	e.noteHeaderCommitLocked(qc)
}

// holdsCommit reports whether h is a commit the vote rule holds. Caller must hold e.mu.
func (e *ConsensusEngine) holdsCommit(h types.Hash) bool {
	_, waits := e.ch.waiting.index[h]
	return waits || h == e.ch.aboveMarker || h == e.ch.src.known.hash
}

// placedNearMarker reports whether h is the marker or one of the walkNear blocks below it,
// by their headers. Caller must hold e.mu.
func (e *ConsensusEngine) placedNearMarker(h types.Hash) bool {
	at := e.canonicalHeadHash()
	for range walkNear {
		if at == h || at == (types.Hash{}) {
			break
		}
		at, _ = e.headParentOrStored(at)
	}
	return at == h
}

func (e *ConsensusEngine) isProfile1() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.profile1()
}

// lockBlocks are the blocks of the lock and of the entry certificate.
func (e *ConsensusEngine) lockBlocks() []types.Hash {
	e.mu.Lock()
	defer e.mu.Unlock()
	blocks := []types.Hash{e.roundState.LockedQC().BlockHash}
	if e.entryQC != nil {
		blocks = append(blocks, e.entryQC.BlockHash)
	}
	return blocks
}

// takeStoredCommits takes the highest verified CommitQC in the headers of the
// execution head, the canonical head and the lock's block. It runs at the start,
// before anything is signed and after the vote journal is in place. Profile 1 only.
func (s *Service) takeStoredCommits() {
	ce := s.consensusEngine()
	if ce == nil || s.db == nil || !ce.isProfile1() {
		return
	}
	type found struct {
		qc      *QuorumCertificate
		carrier uint64 // height of the block whose header has it
	}
	var (
		certs     []found
		markerNum uint64
		marked    bool
	)
	heads := []types.Hash{s.appliedHeadBlock().hash}
	locks := ce.lockBlocks()
	if err := s.db.View(s.ctx, func(tx kv.Tx) error {
		heads = append(heads, rawdb.ReadHeadBlockHash(tx))
		if raw, err := rawdb.ReadHotStuffCommittedHeadRaw(tx); err == nil && len(raw) == types.HashLength {
			if n := rawdb.ReadHeaderNumber(tx, types.BytesToHash(raw)); n != nil {
				markerNum, marked = *n, true
			}
		}
		seen := map[types.Hash]bool{{}: true}
		for i, h := range append(heads, locks...) {
			if seen[h] {
				continue
			}
			seen[h] = true
			var hdr *block.Header
			n := rawdb.ReadHeaderNumber(tx, h)
			if n != nil {
				hdr = rawdb.ReadHeader(tx, h, *n)
			}
			if hdr == nil {
				if i < len(heads) {
					log.Error("hotstuff: the header of the execution head is missing, its CommitQC is no source", "block", h)
				} else {
					log.Info("hotstuff: the header of the lock's block is not here, it is fetched for the commits in the headers up to it", "block", h)
					s.commitAsk.missing = append(s.commitAsk.missing, h)
				}
				continue
			}
			if *n == 0 {
				continue
			}
			qc, err := ExtractHeaderQC(hdr.Extra)
			switch {
			case err != nil:
				log.Error("hotstuff: the CommitQC of a stored header cannot be read", "number", *n, "block", h, "err", err)
			case !isEmptyHeaderQC(qc) && qc.View > 0:
				certs = append(certs, found{qc, *n})
			}
		}
		return nil
	}); err != nil {
		log.Error("hotstuff: the stored headers cannot be read as a source of the committed head", "err", err)
	}
	for len(certs) > 0 {
		best := 0
		for i := range certs {
			if certs[i].qc.View > certs[best].qc.View {
				best = i
			}
		}
		c := certs[best]
		certs = append(certs[:best], certs[best+1:]...)
		// The carrier at or below the marker: its commit needs no new output.
		lockOnly := marked && c.carrier <= markerNum
		err := ce.takeStoredCommit(c.qc, lockOnly)
		if lc, ok := s.blockProducer.(CommitLineageChecker); ok && lockOnly && err == nil {
			_, lerr := lc.CommitLineage(c.qc.BlockHash)
			s.handleCommitConflict(lerr, c.qc.View, c.qc.BlockHash, "stored header")
		}
		if err == nil {
			return
		}
		log.Error("hotstuff: the CommitQC of a stored header is not taken", "carrier", c.carrier, "view", c.qc.View, "err", err)
	}
}
