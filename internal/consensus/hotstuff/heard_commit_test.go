// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// A verified commit that the service was not told of, as its queue was full, or that came in
// the header of an imported block: the record of the next Timeout names it as the undecided
// one, not as the lock. A start from that record gives back the hold and the lock in memory.
func TestEveryVerifiedCommitIsInTheNextRecord(t *testing.T) {
	for _, road := range []string{"the queue is full", "the header of an imported block"} {
		t.Run(road, func(t *testing.T) {
			r, j := newWaitingRig(t), &ulJournal{}
			e := r.a.e
			e.SetVoteJournal(j)
			k := r.a.commitQC(4990)
			if road == "the queue is full" {
				k = r.a.commitQC(5000)
				e.mu.Lock()
				queue := e.outputCh
				e.outputCh = make(chan EngineOutput)
				e.mu.Unlock()
				_ = e.TakeCommitQC(&k, "test")
				e.mu.Lock()
				e.outputCh = queue
				e.mu.Unlock()
			} else {
				e.noteHeaderCommit(&k)
			}
			e.mu.Lock()
			last, view := e.roundState.LastCommittedQC().View, e.roundState.CurrentView()
			err := e.sendTimeout(view, timeoutCauseTimer)
			e.mu.Unlock()
			if err != nil || last == k.View {
				t.Fatalf("Timeout: %v; the last commit is of view %d", err, last)
			}
			rec := j.records[len(j.records)-1]
			if u := rec.UndecidedCommit; u == nil || u.BlockHash != k.BlockHash || rec.LockedQC.View == k.View {
				t.Fatalf("the record has the undecided commit %+v and the lock of view %d", u, rec.LockedQC.View)
			}

			again, _ := newP1Engine(t, r.a.setup, 0)
			again.SetCommittedChain(r.chain)
			again.RestoreState(rec.View, rec.LockedQC, rec.LastCommittedQC, rec.ConsecutiveTimeouts)
			if again.restoreUndecidedCommit(rec.UndecidedCommit) {
				t.Fatal("dropped")
			}
			again.mu.Lock()
			lock := again.roundState.LockedQC().View
			again.mu.Unlock()
			if v := chVerdict(again, wcBlock(0xA0, 2)); v != headWait || lock != k.View {
				t.Fatalf("after the start: verdict %v, lock of view %d", v, lock)
			}
		})
	}
}

// A commit is learned without its header and the process is killed, after one Timeout or at
// once. After the start no block beside it gets a vote. It is carried by the undecided commit
// in the record, which gives back the hold and the lock in memory, not by the lock on disk.
func TestLearnedCommitOutlivesAKill(t *testing.T) {
	for _, timeout := range []bool{true, false} {
		t.Run(fmt.Sprintf("a Timeout before=%v", timeout), func(t *testing.T) {
			m := newFFMember(t, false, 19)
			m.record(26, m.commits[4])
			m.start()
			defer func() { m.stop(false) }()
			k, qc := m.chain[5].Hash(), m.commits[5] // of view 27
			m.decide(27, k, qc)
			if timeout {
				if err := timeoutNow(m.e); err != nil {
					t.Fatal(err)
				}
				m.wait("the Timeout", func() bool { return m.net.has(MsgTimeout) })
			}
			m.stop(true)
			m.start()
			beside := func(view ViewNumber) bool {
				return m.propose(ffHeader(t, 5, m.chain[4].Hash(), view, nil), func(ViewNumber) QuorumCertificate { return m.commits[4] })
			}
			if timeout && beside(60) {
				t.Fatal("a vote beside the commit")
			}
			if err := m.e.TakeCommitQC(&qc, "test"); err != nil { // it comes again
				t.Fatal(err)
			}
			if beside(61) {
				t.Fatal("a vote beside the commit that came again")
			}
			if v := m.verdicts(ffHeader(t, 5, m.chain[4].Hash(), 62, nil).Hash()); v != ([3]headVerdict{headWait, headWait, headWait}) {
				t.Fatalf("verdicts %v", v)
			}
		})
	}
}

// All members start without a source of the committed head: the views change by Timeouts, and
// nobody votes or proposes.
func TestMembersWithoutASourceChangeViews(t *testing.T) {
	const first ViewNumber = 21
	setup := newTestSetup(t, 4)
	var (
		all  []*ConsensusEngine
		outs []chan EngineOutput
	)
	for i := range 4 {
		e, out := newP1Engine(t, setup, i)
		e.SetVoteJournal(&ulJournal{})
		e.SetCommittedChain(csChain())
		e.mu.Lock()
		err := e.advanceToView(first)
		e.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		all, outs = append(all, e), append(outs, out)
	}
	for round := ViewNumber(0); round < 3; round++ {
		for i, e := range all {
			if err := timeoutNow(e); err != nil {
				t.Fatalf("member %d in view %d: %v", i, first+round, err)
			}
		}
		for range 3 { // the messages, and the answers to them
			for i, out := range outs {
				for _, o := range drainOutputs(out) {
					if o.Message == nil {
						continue
					}
					switch o.Message.Type {
					case MsgVote, MsgCommitVote, MsgProposal:
						t.Fatalf("member %d sent %v", i, o.Message.Type)
					}
					for to, e := range all {
						if to != i {
							_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: *o.Message})
						}
					}
				}
			}
		}
		for i, e := range all {
			if v := e.CurrentView(); v != first+round+1 || !waitsForCommit(t, e) {
				t.Fatalf("member %d is in view %d after round %d", i, v, round)
			}
		}
	}
}

// The Timeout's own record is not written: no Timeout leaves.
func TestNoTimeoutWithoutItsRecord(t *testing.T) {
	a, j := aaNew(t, 0, ulView, 1), &ulJournal{fail: true}
	a.e.SetVoteJournal(j)
	a.outs()
	a.sendTimeout()
	if n := a.signed(MsgTimeout); n != 0 {
		t.Fatalf("%d Timeouts", n)
	}
	j.fail = false
	a.sendTimeout()
	if n := a.signed(MsgTimeout); n != 1 || len(j.records) == 0 {
		t.Fatalf("written: %d Timeouts, %d records", n, len(j.records))
	}
}

// The view is reserved for the block already, so releasing it again needs no write of its
// own. It does not leave all the same while the lock of a commit vote is not on disk.
func TestReservedBlockWaitsForTheUnwrittenLock(t *testing.T) {
	a, j := ulFailed(t, 0, time.Hour)
	own := types.Hash{0xB1}
	a.e.mu.Lock()
	a.e.sealReservedView, a.e.sealReservedHash = ulView, own
	a.e.mu.Unlock()
	if r := a.e.ReserveSealedBlock(ulView, own); r != "seal_reservation_failed" {
		t.Fatalf("the write fails again: %q", r)
	}
	j.fail = false
	if r := a.e.ReserveSealedBlock(ulView, own); r != "" {
		t.Fatalf("a good write: %q", r)
	}
	if last := j.records[len(j.records)-1]; last.LockedQC.View != ulView || last.SealReservedHash != own {
		t.Fatalf("written with the lock of view %d, for %x", last.LockedQC.View, last.SealReservedHash)
	}
	n := len(j.records)
	if r := a.e.ReserveSealedBlock(ulView, own); r != "" || len(j.records) != n {
		t.Fatalf("once more: %q, %d records more", r, len(j.records)-n)
	}
}
