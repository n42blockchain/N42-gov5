// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// ulJournal fails while fail is set and keeps the records written.
type ulJournal struct {
	fail    bool
	records []ConsensusState
}

func (j *ulJournal) JournalVote(st *ConsensusState) error {
	if j.fail {
		return errors.New("disk")
	}
	j.records = append(j.records, *st)
	return nil
}

const ulView ViewNumber = 5000

// ulFailed is member idx whose record of the commit vote in ulView could not be written. The
// timer that tries again does not run unless every is short.
func ulFailed(t *testing.T, idx int, every time.Duration) (*aaEnv, *ulJournal) {
	t.Helper()
	was := lockRetryEvery
	lockRetryEvery = every
	t.Cleanup(func() { lockRetryEvery = was })
	a, j := aaNew(t, idx, ulView, 1), &ulJournal{}
	a.e.SetVoteJournal(j)
	a.outs()
	q := a.prepareQC(ulView)
	a.e.mu.Lock()
	defer a.e.mu.Unlock()
	if err := a.e.writeRecord(a.e.snapshotState()); err != nil {
		t.Fatal(err)
	}
	a.e.raiseLockInPlace(&q, adoptSrc{name: "test"})
	if a.e.unwritten.qc != nil {
		t.Fatal("a learned certificate stops the signing")
	}
	j.fail = true
	if err := a.e.journalCommitVote(ulView, q.BlockHash); err == nil || a.e.unwritten.qc == nil {
		t.Fatalf("failed write: err %v, unwritten %v", err, a.e.unwritten.qc)
	}
	return a, j
}

func (a *aaEnv) buildReport() error {
	_, err := a.e.BuildViewReport(types.Hash{1})
	return err
}

// signed counts the messages of typ sent since the last call.
func (a *aaEnv) signed(typ ConsensusMsgType) (n int) {
	for _, o := range a.outs() {
		if o.Message != nil && o.Message.Type == typ {
			n++
		}
	}
	return n
}

func (a *aaEnv) sendTimeout() {
	a.e.mu.Lock()
	defer a.e.mu.Unlock()
	_ = a.e.sendTimeout(ulView, timeoutCauseTimer)
}

// The record of the own commit vote is not written: no report and no Timeout leaves, not even
// a repeated one that needs no record of its own. A good write of a record without that lock
// changes nothing, one with it ends this.
func TestNothingSignedUntilTheLockIsWritten(t *testing.T) {
	a, j := ulFailed(t, 0, time.Hour)
	silent := func(what string) {
		t.Helper()
		if err := a.buildReport(); !errors.Is(err, errLockUnwritten) {
			t.Fatalf("%s: report: %v", what, err)
		}
		a.sendTimeout()
		if n := a.signed(MsgTimeout); n != 0 {
			t.Fatalf("%s: %d Timeouts", what, n)
		}
	}
	silent("the write failed")
	a.e.mu.Lock()
	a.e.journalledTimeoutView = ulView
	a.e.mu.Unlock()
	silent("the record of the Timeout is there")

	j.fail = false
	a.e.mu.Lock()
	other := a.e.snapshotState()
	other.LockedQC = GenesisQC()
	err := a.e.writeRecord(other)
	a.e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	silent("a record without the lock is written")

	a.e.mu.Lock()
	a.e.retryLockWrite()
	a.e.mu.Unlock()
	if last := j.records[len(j.records)-1]; last.LockedQC.View != ulView {
		t.Fatalf("written with the lock of view %d", last.LockedQC.View)
	}
	if err := a.buildReport(); err != nil {
		t.Fatalf("written, report: %v", err)
	}
	a.sendTimeout()
	if n := a.signed(MsgTimeout); n != 1 {
		t.Fatalf("written: %d Timeouts", n)
	}
}

// The entry of the next view is on disk from an entry that was taken back, so entering it
// again writes nothing. The NewView waits for the lock all the same.
func TestNoNewViewUntilTheLockIsWritten(t *testing.T) {
	for _, written := range []bool{false, true} {
		idx := aaNew(t, 0, ulView, 1).leader(ulView + 1)
		a, j := ulFailed(t, idx, time.Hour)
		a.e.mu.Lock()
		a.e.journalledEntryView = ulView + 1
		if written {
			j.fail = false
			a.e.retryLockWrite()
		}
		a.e.mu.Unlock()
		for s := 0; s < 4 && a.e.CurrentView() == ulView; s++ {
			if s != idx {
				_ = am38Deliver(t, a.e, a.timeout(ulView, s, GenesisQC()))
			}
		}
		a.e.mu.Lock()
		if a.e.roundState.CurrentView() == ulView {
			_ = a.e.tryFormTCAndAdvance(ulView, ulView+1)
		}
		a.e.mu.Unlock()
		if v := a.e.CurrentView(); v != ulView+1 {
			t.Fatalf("written %v: view %d", written, v)
		}
		if n := a.signed(MsgNewView); (n == 1) != written {
			t.Fatalf("written %v: %d NewViews", written, n)
		}
	}
}

// The write is tried again without any event.
func TestLockWriteIsTriedAgain(t *testing.T) {
	a, j := ulFailed(t, 0, 5*time.Millisecond)
	time.Sleep(30 * time.Millisecond)
	if err := a.buildReport(); !errors.Is(err, errLockUnwritten) {
		t.Fatalf("still failing: %v", err)
	}
	a.e.mu.Lock()
	j.fail = false
	a.e.mu.Unlock()
	for end := time.Now().Add(10 * time.Second); a.buildReport() != nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never written")
		}
	}
}

// After a restart the member has the lock of the record on disk, the former one, and signs.
func TestRestartWithoutTheUnwrittenLock(t *testing.T) {
	a, j := ulFailed(t, 0, time.Hour)
	rec := j.records[len(j.records)-1]
	e, out := newP1Engine(t, a.setup, 0)
	e.SetVoteJournal(&ulJournal{})
	e.RestoreState(rec.View, rec.LockedQC, rec.LastCommittedQC, rec.ConsecutiveTimeouts)
	e.mu.Lock()
	err := e.sendTimeout(rec.View, timeoutCauseTimer)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range drainOutputs(out) {
		if o.Message == nil || o.Message.Type != MsgTimeout {
			continue
		}
		if tm := o.Message.Payload.(*TimeoutMessage); tm.HighQC.View >= ulView {
			t.Fatalf("the Timeout carries the certificate of view %d", tm.HighQC.View)
		}
		return
	}
	t.Fatal("no Timeout")
}
