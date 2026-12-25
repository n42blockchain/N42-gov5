// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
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

// A commit learned since the last record is written before the next signature of any kind, once.
// While the write fails nothing is signed.
func TestLearnedCommitIsWrittenBeforeASignature(t *testing.T) {
	defer func(d time.Duration) { lockRetryEvery = d }(lockRetryEvery)
	lockRetryEvery = time.Hour
	r, j := newWaitingRig(t), &ulJournal{}
	e := r.a.e
	e.SetVoteJournal(j)
	if _, err := e.signLockedForTest(); err != nil || len(j.records) != 0 {
		t.Fatalf("no commit: %v, %d records", err, len(j.records))
	}
	k := r.a.commitQC(4990)
	e.noteHeaderCommit(&k)
	j.fail = true
	for range 2 {
		if _, err := e.signLockedForTest(); !errors.Is(err, errCommitUnwritten) {
			t.Fatalf("the write fails: %v", err)
		}
	}
	j.fail = false
	for range 2 {
		if _, err := e.signLockedForTest(); err != nil || len(j.records) != 1 {
			t.Fatalf("%v, %d records", err, len(j.records))
		}
	}
	if u := j.records[0].UndecidedCommit; u == nil || u.BlockHash != k.BlockHash {
		t.Fatalf("the record has the undecided commit %+v", u)
	}
}

// The write of a learned commit fails while a signature is asked for: the log says once in
// lockRetrySay why the member is silent, however often it is asked. Once the write succeeds, by
// the timer and without any event, the log says that too, and the member signs.
func TestMemberSaysWhyItIsSilentAndGoesOn(t *testing.T) {
	r, j := newWaitingRig(t), &ulJournal{fail: true}
	e := r.a.e
	// The timer reads the variable under the engine's lock.
	defer func(d time.Duration) {
		e.mu.Lock()
		defer e.mu.Unlock()
		lockRetryEvery = d
	}(lockRetryEvery)
	lockRetryEvery = 5 * time.Millisecond
	e.SetVoteJournal(j)
	k := r.a.commitQC(4990)
	e.noteHeaderCommit(&k)
	lines := testlog.Lines(t, "a commit learned could not be written", func() {
		for range 5 {
			if _, err := e.signLockedForTest(); !errors.Is(err, errCommitUnwritten) {
				t.Errorf("the write fails: %v", err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	if len(lines) != 1 || !strings.Contains(lines[0], "SIGNING NOTHING") {
		t.Fatalf("the log says %q", lines)
	}
	lines = testlog.Lines(t, "the commit learned is written", func() {
		e.mu.Lock()
		j.fail = false
		e.mu.Unlock()
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			e.mu.Lock()
			silent, n := e.unwritten.silent, len(j.records)
			e.mu.Unlock()
			if !silent && n == 1 {
				return
			}
			if time.Now().After(end) {
				t.Errorf("not written: silent %v, %d records", silent, n)
				return
			}
		}
	})
	if len(lines) != 1 {
		t.Fatalf("the log says %q", lines)
	}
	if _, err := e.signLockedForTest(); err != nil || len(j.records) != 1 {
		t.Fatalf("%v, %d records", err, len(j.records))
	}
}

// The Timeout of the view is on disk, a commit is learned from a header, a view report is
// signed and the process is killed. The start knows the commit.
func TestCommitLearnedBeforeAViewReportOutlivesAKill(t *testing.T) {
	m := newFFMember(t, false, 19)
	m.record(28, m.commits[4])
	m.start()
	defer func() { m.stop(false) }()
	if err := timeoutNow(m.e); err != nil {
		t.Fatal(err)
	}
	m.wait("the Timeout", func() bool { return m.net.has(MsgTimeout) })
	k, qc := m.chain[5].Hash(), m.commits[5] // of view 27
	m.e.noteHeaderCommit(&qc)
	if _, err := m.e.BuildViewReport(types.Hash{1}); err != nil {
		t.Fatal(err)
	}
	m.stop(true)
	m.start()
	m.e.mu.Lock()
	held := m.e.heldCommit(k)
	m.e.mu.Unlock()
	if v := m.verdicts(ffHeader(t, 5, m.chain[4].Hash(), 62, nil).Hash()); !held || v != ([3]headVerdict{headWait, headWait, headWait}) {
		t.Fatalf("the commit is held %v, verdicts %v", held, v)
	}
}

// A certificate that was noted and written when it raised no lock raises one later: the lock is
// on disk before the next signature too. A lock of a block without a known commit writes nothing.
func TestLockRaisedByANotedCommitIsWritten(t *testing.T) {
	for _, noted := range []bool{true, false} {
		r, j := newWaitingRig(t), &ulJournal{}
		e := r.a.e
		e.SetVoteJournal(j)
		k := r.a.commitQC(4990)
		e.mu.Lock()
		if noted {
			e.noteCommitted(&k)
		}
		err := e.writeRecord(e.snapshotState())
		e.raiseLockInPlace(&k, adoptSrc{name: "test"})
		lock := e.roundState.LockedQC().View
		e.mu.Unlock()
		if err != nil || lock != k.View {
			t.Fatalf("%v, lock of view %d", err, lock)
		}
		n := len(j.records)
		if _, err := e.signLockedForTest(); err != nil {
			t.Fatal(err)
		}
		if got := len(j.records) - n; got != map[bool]int{true: 1}[noted] {
			t.Fatalf("noted %v: %d records before the signature", noted, got)
		}
	}
}
