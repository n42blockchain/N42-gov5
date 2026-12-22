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
// The undecided certificate itself is written as the entry certificate, so a
// restart takes it up again (restoreUndecidedCommit): same lock, same refusal
// to vote until the block is placed, same alarm. A committed QC restored from
// the record is checked the same way, since an older binary may have written
// a foreign one.

package hotstuff

import (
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

// restoreUndecidedCommit takes up the undecided CommitQC a restart finds as
// the entry certificate above the record's committed QC: it is the lock and
// committed QC in memory again, and the floor the vote rule waits on. The
// record is not raised. A certificate of another kind changes nothing. Must
// only be called before the engine starts processing events.
func (e *ConsensusEngine) restoreUndecidedCommit() {
	e.mu.Lock()
	defer e.mu.Unlock()
	qc := e.entryQC
	if !e.profile1() || qc == nil || qc.View <= e.roundState.LastCommittedQC().View {
		return
	}
	vs, exact := e.exactSetForViewLocked(qc.View)
	if !exact || e.verifyRestoreCommittedQCLocked(qc, vs) != nil {
		return
	}
	e.roundState.UpdateLockedQC(qc)
	e.roundState.setLastCommittedQC(qc)
	e.noteRestartCommitted(qc)
	log.Warn("hotstuff: the record's entry certificate is a CommitQC above its committed QC; "+
		"restored as an undecided commit, block votes wait until its block is placed", "view", qc.View, "block", qc.BlockHash)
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
}

// undecidedCommitWatch is the state of checkUndecidedCommit, used by one
// goroutine at a time.
type undecidedCommitWatch struct {
	since, alarmed time.Time
	view           ViewNumber
}

// checkUndecidedCommit tries to place an undecided committed QC: it becomes
// durable, halts the member, or stays undecided and is reported.
func (s *Service) checkUndecidedCommit(w *undecidedCommitWatch, now time.Time) {
	ce := s.engine.Engine()
	if ce == nil || s.safetyHalted.Load() {
		return
	}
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
	if !undecided {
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
			"it stays out of the durable lock and committed QC until it is. Normal for a moment while this member catches up", "view", qc.View, "block", qc.BlockHash)
	}
	if now.Sub(w.alarmed) >= undecidedCommitAlarm {
		w.alarmed = now
		log.Error("hotstuff: UNDECIDED COMMIT, STILL: this member cannot tell whether the committed blocks of the others extend its own chain: "+
			"it is far behind, or the chain has forked. Operator action: compare its committed head with another member before any restart.",
			"for", now.Sub(w.since).Round(time.Second), "view", qc.View, "block", qc.BlockHash)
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
		}
	}
}
