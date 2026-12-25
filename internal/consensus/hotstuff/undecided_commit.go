// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A verified CommitQC for a block this member cannot place is undecided.
//
// Such a certificate raises the view, the lock and the committed QC in
// memory (AM38, AM48): a higher lock only makes this member refuse more. The
// durable record is different. A member that met a fork of the others wrote
// their lock and committed QC to disk while its own chain stayed behind, and
// a restart then resumed on a branch it never applied. So on profile 1 the
// record takes a committed QC, and the lock it implies, only once the block
// is known to be on the own chain: it was executed here (an import never
// reverts a committed block), or the service found it canonical. Until then
// the record keeps the last pair that was, the state is logged, counted and
// alarmed, and a certificate that proves to conflict halts the member.
//
// The lock under an own commit vote is not affected: its block was imported
// here, and journalCommitVote writes it in full.
//
// The undecided certificate itself is written beside that pair, so a restart
// takes it up again (restoreUndecidedCommit): same lock, same refusal
// to vote until the block is placed, same alarm. A committed QC restored from
// the record is checked the same way, since an older binary may have written
// a foreign one.

package hotstuff

import (
	"cmp"
	"slices"
	"time"

	prometheus "github.com/n42blockchain/N42/common/metrics"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

const (
	undecidedCommitPoll = 2 * time.Second
	// undecidedCommitAlarm is the age from which an undecided commit is
	// reported as an error, again at every interval of the same length.
	undecidedCommitAlarm = 3 * time.Minute
)

var (
	metricUndecidedCommit      = prometheus.GetOrCreateCounter("hotstuff_undecided_commit", true)
	metricUndecidedCommitTotal = prometheus.GetOrCreateCounter("hotstuff_undecided_commit_total", false)
)

// CommitLineageChecker is optionally implemented by the block producer.
// CommitLineage places a block named by a verified CommitQC: onChain when it
// is on the committed chain, a *consensus.ConflictingCommitError when it does
// not extend it, neither while the ancestry is not known here.
type CommitLineageChecker interface {
	CommitLineage(hash types.Hash) (onChain bool, err error)
}

// persistableCommitted is the committed QC snapshotState may write. Outside
// profile 1 it is the in-memory one. Caller must hold e.mu.
func (e *ConsensusEngine) persistableCommitted() QuorumCertificate {
	qc := e.roundState.LastCommittedQC()
	if !e.profile1() {
		return qc.Clone()
	}
	if !e.commitUndecided(qc) {
		e.raisePersistedCommitted(qc)
	}
	return e.persistedCommitted.Clone()
}

// commitUndecided reports whether qc's block is not known to be on this
// node's chain. A QC already in the record is decided. Caller must hold e.mu.
func (e *ConsensusEngine) commitUndecided(qc *QuorumCertificate) bool {
	return qc.View > e.persistedCommitted.View && e.commitUnplaced(qc)
}

// commitUnplaced reports whether nothing here proves that qc's block is on
// this node's chain. An early executed notice is no proof: its write may
// still fail. Caller must hold e.mu.
func (e *ConsensusEngine) commitUnplaced(qc *QuorumCertificate) bool {
	h := qc.BlockHash
	return e.profile1() && qc.View > 0 && e.ownCommitted != h && (!e.importedBlocks[h] || e.notDurable[h])
}

// verifiedCommitQC reports whether qc is a CommitQC of the set of its view.
// Caller must hold e.mu.
func (e *ConsensusEngine) verifiedCommitQC(qc *QuorumCertificate) bool {
	vs, exact := e.exactSetForViewLocked(qc.View)
	return exact && e.verifyRestoreCommittedQCLocked(qc, vs) == nil
}

// restoreUndecidedCommit takes up the undecided CommitQC of the record: it is
// the lock and committed QC in memory again, and the floor the vote rule waits
// on. The record is not raised. recorded is the record's own slot; a record
// written before that slot existed holds the certificate as its entry QC, if
// no higher QC replaced it there. The high QC of the entry TC is taken too when
// it is a CommitQC (ruling 49 (b)). A certificate of another kind changes
// nothing; a recorded one that does not verify is reported as dropped. Must
// only be called before the engine starts processing events.
func (e *ConsensusEngine) restoreUndecidedCommit(recorded *QuorumCertificate) (dropped bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() {
		return false
	}
	if recorded != nil && !e.verifiedCommitQC(recorded) {
		log.Warn("hotstuff: journalled undecided commit dropped, it does not verify", "view", recorded.View)
		recorded, dropped = nil, true
	}
	if recorded != nil && e.ch.chain != nil && recorded.View <= e.roundState.LastCommittedQC().View {
		// A later commit was carried out before this one had a place: it is only compared.
		e.ch.slot = recorded.Clone()
		e.noteCommitted(recorded)
	}
	candidates := []*QuorumCertificate{recorded, e.entryQC}
	if tc := e.roundState.HighestTC(); tc != nil {
		candidates = append(candidates, &tc.HighQC)
	}
	e.takeLowerCommits(append(slices.Clone(candidates), e.roundState.LockedQC()))
	for _, qc := range candidates {
		// An entry QC of the own view or a later one entered no view: it came
		// while this member abstained and is kept for the floor only.
		if qc != recorded && qc != nil && qc.View >= e.roundState.CurrentView() {
			continue
		}
		if qc == nil || qc.View <= e.roundState.LastCommittedQC().View || !e.verifiedCommitQC(qc) {
			continue
		}
		e.undecidedSlot()
		e.noteRestartCommitted(qc)
		if e.ch.chain != nil {
			if e.committedHead(); e.foundBeside(qc.BlockHash) {
				log.Error("hotstuff: the record holds a commit of another chain than one known here, it is not taken up", "view", qc.View, "block", qc.BlockHash)
				continue // the record is put right before the engine starts (cleanRecord)
			}
		}
		e.roundState.UpdateLockedQC(qc)
		e.roundState.setLastCommittedQC(qc)
		log.Warn("hotstuff: the record holds an undecided commit above its committed QC; "+
			"until its header is here, a vote waits unless its block is shown to extend it", "view", qc.View, "block", qc.BlockHash)
	}
	return dropped
}

// takeLowerCommits gives the vote rule the CommitQCs of the record whose block has no header
// here, by rising view: a higher commit in another place does not set a lower one aside. The
// lowest goes to the slot, so that the record goes on naming it. Caller must hold e.mu.
func (e *ConsensusEngine) takeLowerCommits(certs []*QuorumCertificate) {
	if e.ch.chain == nil {
		return
	}
	certs = append(certs, e.roundState.LastCommittedQC())
	certs = slices.DeleteFunc(certs, func(qc *QuorumCertificate) bool {
		if qc == nil || qc.View == 0 {
			return true
		}
		_, _, here := e.headerOrLink(qc.BlockHash)
		return here
	})
	slices.SortStableFunc(certs, func(a, b *QuorumCertificate) int { return cmp.Compare(a.View, b.View) })
	for _, qc := range certs {
		if e.heldCommit(qc.BlockHash) && e.ch.slot.View != 0 || !e.verifiedCommitQC(qc) {
			continue
		}
		if e.ch.slot.View == 0 {
			e.ch.slot = qc.Clone()
		}
		if num, marker, present, err := e.readMarker(); err == nil && present && e.ch.from == (types.Hash{}) {
			e.ch.from, e.ch.fromNum, e.ch.fromStart = marker, num, true
		}
		log.Warn("hotstuff: the record holds a commit without its header, the votes wait for it", "view", qc.View, "block", qc.BlockHash)
		e.noteCommitted(qc)
	}
}

func (e *ConsensusEngine) raisePersistedCommitted(qc *QuorumCertificate) {
	if qc != nil && qc.View > e.persistedCommitted.View {
		e.persistedCommitted = qc.Clone()
	}
}

// UndecidedCommit returns the last committed QC while its block is not placed,
// whether or not the record already names it.
func (e *ConsensusEngine) UndecidedCommit() (QuorumCertificate, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	qc := e.roundState.LastCommittedQC()
	return qc.Clone(), e.commitUnplaced(qc)
}

// NoteCommittedOnOwnChain records that the committed block hash was found on
// this node's committed chain.
func (e *ConsensusEngine) NoteCommittedOnOwnChain(hash types.Hash) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ownCommitted = hash
	e.persistableCommitted()
	e.tryEndAbstentionLocked()
}

// undecidedCommitWatch is the state of checkUndecidedCommit, used by one
// goroutine at a time.
type undecidedCommitWatch struct {
	since, alarmed time.Time
	view           ViewNumber
	executionAgain time.Time // no question to the own execution before
	heldLogged     time.Time // the last line of endExecutionHold
	unknownLogged  time.Time // and of a comparison that is not possible yet
}

// checkUndecidedCommit tries to place an undecided committed QC: it becomes
// durable, halts the member, or stays undecided and is reported.
func (s *Service) checkUndecidedCommit(w *undecidedCommitWatch, now time.Time) {
	ce := s.engine.Engine()
	if ce == nil {
		return
	}
	if s.safetyHalted.Load() { // decided: it conflicts
		if !w.since.IsZero() {
			metricUndecidedCommit.Set(0)
			*w = undecidedCommitWatch{}
		}
		return
	}
	s.endExecutionHold(w, now)
	qc, undecided := ce.UndecidedCommit()
	if undecided {
		if lc, ok := s.blockProducer.(CommitLineageChecker); ok {
			onChain, err := lc.CommitLineage(qc.BlockHash)
			if s.handleCommitConflict(err, qc.View, qc.BlockHash, "undecided commit") {
				return
			}
			if onChain {
				ce.NoteCommittedOnOwnChain(qc.BlockHash)
				s.persistState()
				undecided = false
			}
		}
	}
	if (undecided || s.executionHeld.Load() != nil) && s.checkOwnExecution(w, ce, qc, now) {
		return
	}
	if !undecided {
		ce.commitsPlaced(&qc)
		if !w.since.IsZero() {
			log.Info("hotstuff: the committed block is on the own chain again, the record follows it", "view", qc.View, "block", qc.BlockHash)
			metricUndecidedCommit.Set(0)
			*w = undecidedCommitWatch{}
		}
		return
	}
	if qc.View != w.view {
		w.view = qc.View
		metricUndecidedCommitTotal.Inc()
	}
	if w.since.IsZero() {
		w.since, w.alarmed = now, now
		metricUndecidedCommit.Set(1)
		log.Warn("hotstuff: UNDECIDED COMMIT: a verified CommitQC names a block whose ancestry is not known here; "+
			"it is not written as the own committed QC until it is. Normal for a moment while this member catches up", "view", qc.View, "block", qc.BlockHash)
	}
	if now.Sub(w.alarmed) >= undecidedCommitAlarm {
		w.alarmed = now
		log.Error("hotstuff: UNDECIDED COMMIT, STILL: this member cannot tell whether the committed blocks of the others extend its own chain: "+
			"it is far behind, or the chain has forked. Operator action: compare its committed head with another member before any restart.",
			"for", now.Sub(w.since).Round(time.Second).String(), "view", qc.View, "block", qc.BlockHash)
	}
}

func (s *Service) watchUndecidedCommit(w *undecidedCommitWatch) {
	defer s.wg.Done()
	t := time.NewTicker(undecidedCommitPoll)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-t.C:
			s.checkUndecidedCommit(w, now)
			s.retryDuePendingCommits(now)
		case <-s.executionAsked:
			s.checkUndecidedCommit(w, time.Now())
		}
	}
}
