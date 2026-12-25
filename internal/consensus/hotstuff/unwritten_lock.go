// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The lock of an own commit vote whose record could not be written, profile 1 only.
//
// The vote was not given, but the lock counts in memory. Until a record with that lock, or a
// higher one, is on disk, this member signs nothing: signLocked asks here. Only a failed
// write of the own commit vote sets this. A certificate that was merely learned binds no
// signature and does not. The write is tried again on a timer, so that no event is needed.
// A restart starts from the record on disk, which has the former lock, and nothing was
// signed that this lock was needed for.
//
// A commit learned since the last record is another matter: it stops nothing, but it is on
// disk before the next signature of any kind leaves. Votes, proposals and first Timeouts
// write a record of their own before. For the others, as a view report, the answer to a late
// Timeout, a repeated Timeout or a NewView, signLocked writes one. If that fails nothing is
// signed. The next signature tries again, and so does the timer.

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/log"
)

// Variables for the tests.
var (
	lockRetryEvery = newAtomicDuration(time.Second) // a timer may still run when a test ends
	lockRetrySay   = 10 * time.Second
)

type atomicDuration struct{ atomic.Int64 }

func newAtomicDuration(d time.Duration) *atomicDuration {
	a := new(atomicDuration)
	a.set(d)
	return a
}

func (a *atomicDuration) get() time.Duration  { return time.Duration(a.Load()) }
func (a *atomicDuration) set(d time.Duration) { a.Store(int64(d)) }

var errLockUnwritten = errors.New("hotstuff: nothing is signed, the lock of the own commit vote is not on disk")

var errCommitUnwritten = errors.New("hotstuff: nothing is signed, a commit learned is not on disk")

// unwrittenLock is guarded by the engine mutex.
type unwrittenLock struct {
	qc    *QuorumCertificate // nil: none
	armed bool
	said  time.Time
	// commit: a verified commit was learned since the last record.
	commit bool
	// silent: a signature was refused, as that commit could not be written.
	silent     bool
	silentSaid time.Time
}

// writeRecord writes st to the vote journal. Every record of the engine goes through it.
// Caller must hold e.mu and have a journal.
func (e *ConsensusEngine) writeRecord(st *ConsensusState) error {
	if err := e.voteJournal.JournalVote(st); err != nil {
		return err
	}
	e.unwritten.commit = false
	if e.unwritten.silent {
		e.unwritten.silent, e.unwritten.silentSaid = false, time.Time{}
		log.Warn("hotstuff: the commit learned is written, signing again")
	}
	u, lock := e.unwritten.qc, &st.LockedQC
	if u != nil && (lock.View > u.View || lock.View == u.View && lock.BlockHash == u.BlockHash) {
		e.unwritten.qc = nil
		log.Warn("hotstuff: the lock of the own commit vote is written, signing again", "lockView", lock.View, "blockHash", lock.BlockHash)
	}
	return nil
}

// writeLearned writes the present record if a commit was learned since the last one. Caller
// must hold e.mu.
func (e *ConsensusEngine) writeLearned() error {
	if !e.unwritten.commit || !e.profile1() || e.voteJournal == nil || !e.isMember() {
		return nil
	}
	if err := e.writeRecord(e.snapshotState()); err != nil {
		e.unwritten.silent = true
		e.saySilent(err)
		e.armLockRetry()
		return fmt.Errorf("%w: %w", errCommitUnwritten, err)
	}
	return nil
}

func (e *ConsensusEngine) saySilent(err error) {
	if now := time.Now(); now.Sub(e.unwritten.silentSaid) >= lockRetrySay {
		e.unwritten.silentSaid = now
		log.Error("hotstuff: SIGNING NOTHING, a commit learned could not be written; trying again", "every", lockRetryEvery.get(), "err", err)
	}
}

// noteUnwrittenLock is called when the record of the own commit vote on lock could not be
// written. Caller must hold e.mu.
func (e *ConsensusEngine) noteUnwrittenLock(lock *QuorumCertificate, err error) {
	if !e.profile1() {
		return
	}
	if u := e.unwritten.qc; u == nil || lock.View > u.View {
		c := lock.Clone()
		e.unwritten.qc = &c
	}
	e.sayUnwrittenLock(err)
	e.armLockRetry()
}

func (e *ConsensusEngine) sayUnwrittenLock(err error) {
	if now := time.Now(); now.Sub(e.unwritten.said) >= lockRetrySay {
		e.unwritten.said = now
		log.Error("hotstuff: SIGNING NOTHING, the lock of the own commit vote could not be written; trying again",
			"lockView", e.unwritten.qc.View, "blockHash", e.unwritten.qc.BlockHash, "every", lockRetryEvery.get(), "err", err)
	}
}

func (e *ConsensusEngine) armLockRetry() {
	if e.unwritten.armed {
		return
	}
	e.unwritten.armed = true
	time.AfterFunc(lockRetryEvery.get(), func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.unwritten.armed = false
		e.retryLockWrite()
	})
}

// retryLockWrite writes the present record, which has the lock (raisePersistedLock) and the
// commits learned.
// Caller must hold e.mu.
func (e *ConsensusEngine) retryLockWrite() {
	if e.unwritten.qc == nil && !e.unwritten.silent || e.voteJournal == nil {
		return
	}
	err := e.writeRecord(e.snapshotState())
	if errors.Is(err, context.Canceled) {
		return // the node stops
	}
	if e.unwritten.qc != nil {
		e.sayUnwrittenLock(err)
		e.armLockRetry()
	}
	if e.unwritten.silent {
		e.saySilent(err)
		e.armLockRetry()
	}
}
