// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"fmt"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// collected is the floor that e collected from view reports, 0 for none.
func (e *ConsensusEngine) collected() ViewNumber {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.collectedFloor
}

// endWithoutCommit ends the abstention of e at its collected floor although no
// commit above it is here. It is for tests of the floor itself: it has to
// protect the member after the end too.
func endWithoutCommit(t *testing.T, e *ConsensusEngine) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.floorPending || e.collectedFloor == 0 {
		return
	}
	e.voteFloor, e.floorPending = max(e.voteFloor, e.collectedFloor), false
	st := e.snapshotState()
	st.endsAbstention = true
	if err := e.voteJournal.JournalVote(st); err != nil {
		t.Error(err)
	}
}

// commitTo gives e a CommitQC of view for block on parent, and the block itself.
func commitTo(t *testing.T, setup *testSetup, e *ConsensusEngine, view ViewNumber, block, parent types.Hash) {
	t.Helper()
	p1Executed(t, e, block, parent)
	qc := p1CommitQC(t, setup, p1TestIdentity, view, block)
	if err := p1Deliver(e, MsgDecide, &Decide{View: view, BlockHash: block, CommitQC: qc}); err != nil {
		t.Fatal(err)
	}
}

func (e *ConsensusEngine) signLockedForTest() (any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.signLocked([]byte("any message"))
}

type journalFunc func(*ConsensusState) error

func (f journalFunc) JournalVote(st *ConsensusState) error { return f(st) }

// The end is written before anything is signed: while the record cannot be
// written the member goes on abstaining, and it ends with the next event.
func TestAbstentionEndIsJournalledFirst(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, j := v14Requester(t, setup, 3)
	if floor, set, err := e.SetViewReportFloor(11, 0); err != nil || !set || floor != 12 {
		t.Fatalf("floor %d set %v err %v", floor, set, err)
	}
	commitTo(t, setup, e, 12, types.Hash{12}, types.Hash{11}) // at the floor
	if _, pending := e.VoteFloor(); !pending {
		t.Fatal("a commit at the floor ended the abstention")
	}
	ended := 0
	e.SetVoteJournal(journalFunc(func(st *ConsensusState) error {
		if !st.VoteFloorPending {
			ended++
			return errors.New("disk full")
		}
		return j.JournalVote(st)
	}))
	commitTo(t, setup, e, 13, types.Hash{13}, types.Hash{12})
	if floor, pending := e.VoteFloor(); !pending || floor != 0 || ended == 0 {
		t.Fatalf("floor %d pending %v after %d failed writes", floor, pending, ended)
	}
	drainOutputs(out)
	if err := timeoutNow(e); err != nil {
		t.Fatal(err)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 0 {
		t.Fatal("signed a Timeout before the end was written")
	}
	e.SetVoteJournal(j)
	if err := timeoutNow(e); err != nil {
		t.Fatal(err)
	}
	if floor, pending := e.VoteFloor(); pending || floor != 12 {
		t.Fatalf("floor %d pending %v, want 12", floor, pending)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 1 {
		t.Fatalf("%d Timeouts after the end, want 1", n)
	}
	if st := j.load(t); st.VoteFloorPending || st.VoteFloor != 12 || st.LockedQC.View != 13 || st.LastCommittedQC.View != 13 {
		t.Fatalf("record: pending %v floor %d lock %d commit %d", st.VoteFloorPending, st.VoteFloor, st.LockedQC.View, st.LastCommittedQC.View)
	}
}

// An operator floor below one that this member collected before, also before a
// restart, is raised to it.
func TestOperatorFloorIsNotBelowACollectedOne(t *testing.T) {
	for _, op := range []uint64{0, 31, 32, 40} {
		t.Run(fmt.Sprint(op), func(t *testing.T) {
			n := newLostNet(t)
			n.fresh(1)
			n.restart(1, nil)
			if _, _, err := n.engines[1].SetViewReportFloor(0, 32); err != nil {
				t.Fatal(err)
			}
			n.restart(1, nil)
			if floor, pending := n.engines[1].VoteFloor(); floor != 0 || !pending || n.engines[1].collected() != 0 {
				t.Fatalf("after the restart: floor %d pending %v", floor, pending)
			}
			n.restart(1, &op)
			want := max(ViewNumber(op), 32)
			for _, when := range []string{"at once", "after another restart"} {
				if floor, pending := n.engines[1].VoteFloor(); floor != want || pending {
					t.Fatalf("%s: floor %d pending %v, want %d", when, floor, pending, want)
				}
				n.restart(1, nil)
			}
		})
	}
}

// An abstaining member follows f + 1 Timeouts of a later view and the TC of the
// others there, and sends nothing itself.
func TestAbstainingMemberFollowsSilently(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out, _ := v14Requester(t, setup, 3)
	drainOutputs(out)
	for i, want := range []ViewNumber{1, 5, 6} {
		if err := am38Deliver(t, e, am38Timeout(setup, e, 5, i, GenesisQC())); err != nil {
			t.Fatal(err)
		}
		if got := e.CurrentView(); got != want {
			t.Fatalf("view %d after %d Timeouts, want %d", got, i+1, want)
		}
	}
	for _, o := range drainOutputs(out) {
		if o.Message != nil {
			t.Fatalf("sent a message of type %v", o.Message.Type)
		}
	}
	if got := e.roundState.HighestTimeoutView(); got != 0 {
		t.Fatalf("recorded Timeout(%d)", got)
	}
	if _, err := e.BuildViewReport(types.Hash{1}); !errors.Is(err, ErrViewReportWithheld) {
		t.Fatalf("answered a view request: %v", err)
	}
}
