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

package hotstuff

import (
	"context"
	"errors"
	"time"

	"github.com/n42blockchain/N42/log"
)

// Variables for the tests.
var (
	lockRetryEvery = time.Second
	lockRetrySay   = 10 * time.Second
)

var errLockUnwritten = errors.New("hotstuff: nothing is signed, the lock of the own commit vote is not on disk")

// unwrittenLock is guarded by the engine mutex.
type unwrittenLock struct {
	qc    *QuorumCertificate // nil: none
	armed bool
	said  time.Time
}

// writeRecord writes st to the vote journal. Every record of the engine goes through it.
// Caller must hold e.mu and have a journal.
func (e *ConsensusEngine) writeRecord(st *ConsensusState) error {
	if err := e.voteJournal.JournalVote(st); err != nil {
		return err
	}
	u, lock := e.unwritten.qc, &st.LockedQC
	if u != nil && (lock.View > u.View || lock.View == u.View && lock.BlockHash == u.BlockHash) {
		e.unwritten.qc = nil
		log.Warn("hotstuff: the lock of the own commit vote is written, signing again", "lockView", lock.View, "blockHash", lock.BlockHash)
	}
	return nil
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
			"lockView", e.unwritten.qc.View, "blockHash", e.unwritten.qc.BlockHash, "every", lockRetryEvery, "err", err)
	}
}

func (e *ConsensusEngine) armLockRetry() {
	if e.unwritten.armed {
		return
	}
	e.unwritten.armed = true
	time.AfterFunc(lockRetryEvery, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.unwritten.armed = false
		e.retryLockWrite()
	})
}

// retryLockWrite writes the present record, which has the lock (raisePersistedLock).
// Caller must hold e.mu.
func (e *ConsensusEngine) retryLockWrite() {
	if e.unwritten.qc == nil || e.voteJournal == nil {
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
}
