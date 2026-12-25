// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
)

// collected is the floor that e collected from view reports, 0 for none.
func (e *ConsensusEngine) collected() ViewNumber {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.collectedFloor
}

// endWithoutCommit ends the abstention of e at its collected or given floor although no
// commit above it is here. It is for tests of the floor itself: it has to
// protect the member after the end too.
func endWithoutCommit(t *testing.T, e *ConsensusEngine) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.floorPending || !e.hasFloorLocked() {
		return
	}
	floor := e.collectedFloor
	if e.floorGiven {
		floor = max(floor, e.leastFloor)
	}
	e.voteFloor, e.floorPending, e.floorLocked = max(e.voteFloor, floor), false, true
	if e.voteJournal == nil {
		return
	}
	if err := e.voteJournal.JournalVote(e.snapshotState()); err != nil {
		t.Error(err)
	}
}

// commitTo gives e a CommitQC of view for block on parent, and the block itself.
func commitTo(t *testing.T, setup *testSetup, e *ConsensusEngine, view ViewNumber, block, parent types.Hash) {
	t.Helper()
	p1Executed(t, e, block, parent)
	setup.signsLast(int(e.MyIndex()))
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
	if floor, pending := e.VoteFloor(); pending || floor != 14 { // the own view
		t.Fatalf("floor %d pending %v, want 14", floor, pending)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 1 {
		t.Fatalf("%d Timeouts after the end, want 1", n)
	}
	if st := j.load(t); st.VoteFloorPending || st.VoteFloor != 14 || st.LockedQC.View != 13 || st.LastCommittedQC.View != 13 {
		t.Fatalf("record: pending %v floor %d lock %d commit %d", st.VoteFloorPending, st.VoteFloor, st.LockedQC.View, st.LastCommittedQC.View)
	}
}

// An operator floor below one that this member collected before, also before a
// restart, is refused, floor 0 too: the key did sign. A commit has to be above both.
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
			if op < 32 {
				db := n.dbs[1]
				before := floorRaw(t, db)
				if err := n.start(1, db, &op); err == nil || !strings.Contains(err.Error(), "holds the floor 32") {
					t.Fatalf("floor %d: %v, want refused", op, err)
				}
				if !bytes.Equal(floorRaw(t, db), before) {
					t.Fatal("a refused floor changed the record")
				}
				return
			}
			n.restart(1, &op)
			want := max(ViewNumber(op), 32)
			for _, when := range []string{"at once", "after another restart"} {
				e := n.engines[1]
				if _, pending := e.VoteFloor(); !pending || e.leastFloor != want || !e.floorGiven {
					t.Fatalf("%s: pending %v least %d given %v, want %d", when, pending, e.leastFloor, e.floorGiven, want)
				}
				n.restart(1, nil)
			}
			commitTo(t, n.setup, n.engines[1], want, types.Hash{0x61}, types.Hash{})
			if _, pending := n.engines[1].VoteFloor(); !pending {
				t.Fatalf("ended by a commit at the floor %d", want)
			}
			commitTo(t, n.setup, n.engines[1], want+1, types.Hash{0x62}, types.Hash{0x61})
			if floor, pending := n.engines[1].VoteFloor(); pending || floor < want {
				t.Fatalf("after a commit above %d: floor %d pending %v", want, floor, pending)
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

// A snapshot of the state from before the end, written after it, does not bring
// the abstention back, on disk or after a restart.
func TestOldSnapshotDoesNotReopenAbstention(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	s, e := v14P1Service(t, setup, base, newV14Net("p0"))
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if floor, set, err := e.SetViewReportFloor(21, 0); err != nil || !set || floor != 22 {
		t.Fatalf("floor %d set %v err %v", floor, set, err)
	}
	block := types.Hash{0x23}
	qc := p1CommitQC(t, setup, p1TestIdentity, 23, block)
	if err := p1Deliver(e, MsgDecide, &Decide{View: 23, BlockHash: block, CommitQC: qc}); err != nil {
		t.Fatal(err)
	}
	hook := s.newStateHook() // the commit's snapshot; its block is not here yet
	if _, pending := e.VoteFloor(); !pending {
		t.Fatal("ended without the block")
	}
	p1Executed(t, e, block, types.Hash{0x20})
	floor, pending := e.VoteFloor()
	if pending || floor != 24 {
		t.Fatalf("floor %d pending %v, want 24", floor, pending)
	}
	if err := s.db.Update(context.Background(), func(tx kv.RwTx) error { return hook.run(tx) }); err != nil {
		t.Fatal(err)
	}
	if st := am43Load(t, base); st.VoteFloorPending || st.VoteFloor != floor {
		t.Fatalf("after the old snapshot: floor %d pending %v, want %d", st.VoteFloor, st.VoteFloorPending, floor)
	}
	s2, e2 := v14P1Service(t, setup, base, newV14Net("p0"))
	if err := s2.recoverState(); err != nil {
		t.Fatal(err)
	}
	if got, pending := e2.VoteFloor(); pending || got != floor {
		t.Fatalf("after a restart: floor %d pending %v, want %d", got, pending, floor)
	}
}

// A second collection after a restart does not go below the floor of the first.
func TestLaterCollectionIsNotBelowTheRecord(t *testing.T) {
	n := newLostNet(t)
	n.fresh(1)
	n.restart(1, nil)
	if _, _, err := n.engines[1].SetViewReportFloor(0, 32); err != nil {
		t.Fatal(err)
	}
	n.restart(1, nil)
	e := n.engines[1]
	if _, _, err := e.SetViewReportFloor(0, 20); err != nil {
		t.Fatal(err)
	}
	commitTo(t, n.setup, e, 21, types.Hash{21}, types.Hash{20})
	if floor, pending := e.VoteFloor(); !pending {
		t.Fatalf("ended with floor %d by a commit below 32", floor)
	}
	commitTo(t, n.setup, e, 33, types.Hash{33}, types.Hash{21})
	if floor, pending := e.VoteFloor(); pending || floor < 32 {
		t.Fatalf("floor %d pending %v after a commit above 32", floor, pending)
	}
}

// The CommitQC can come by another road than a Decide of the own view; it is
// the lock only then, and ends the abstention once its block is here.
func TestAbstentionEndsByACommitQCInALock(t *testing.T) {
	setup, block := newTestSetup(t, 4), types.Hash{13}
	for _, commit := range []bool{true, false} {
		e, _, _ := v14Requester(t, setup, 3)
		if _, _, err := e.SetViewReportFloor(11, 0); err != nil {
			t.Fatal(err)
		}
		qc, kind := p1CommitQC(t, setup, p1TestIdentity, 13, block), byte(ViewReportKindQCCommit)
		if !commit { // the control: a PrepareQC ends nothing
			qc, kind = p1VoteQC(t, setup, p1TestIdentity, 13, block), ViewReportKindQCVote
		}
		if err := e.AdoptViewReport(&VerifiedViewReport{Kind: kind, CertView: 13, QC: &qc}); err != nil {
			t.Fatal(err)
		}
		if _, pending := e.VoteFloor(); !pending {
			t.Fatal("ended without the block")
		}
		p1Executed(t, e, block, types.Hash{12})
		if floor, pending := e.VoteFloor(); pending == commit || commit && floor != 14 {
			t.Fatalf("commit %v: floor %d pending %v", commit, floor, pending)
		}
	}
}

// A CommitQC that the record holds as the lock only, not as the committed QC,
// ends the abstention too. From then on votes are held against it.
func TestAbstentionEndTellsTheVoteRuleItsCommit(t *testing.T) {
	n, block := newOpNode(t, false), types.Hash{13}
	st := givenRecord(14, 11, true)
	st.LockedQC = p1CommitQC(t, n.setup, p1TestIdentity, 13, block)
	saveState(t, n.db, st)
	n.mustStart(nil)
	defer n.stop()
	if _, pending := n.e.VoteFloor(); !pending || n.e.ch.aboveMarker != (types.Hash{}) {
		t.Fatalf("pending %v, vote rule at %x before the block is here", pending, n.e.ch.aboveMarker)
	}
	p1Executed(t, n.e, block, types.Hash{12})
	if n.e.ch.aboveMarker != (types.Hash{}) {
		t.Fatal("the vote rule has the commit before the end is written")
	}
	n.answer()
	if _, pending := n.e.VoteFloor(); pending || n.e.ch.aboveMarker != block {
		t.Fatalf("pending %v, vote rule at %x, want %x", pending, n.e.ch.aboveMarker, block)
	}
}

// The record can name a view that the engine does not know of, here by a
// committed QC that does not verify. The end is written all the same.
func TestEndIsWrittenOverAHigherRecord(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	bad := p1VoteQC(t, setup, p1TestIdentity, 50, types.Hash{0x50}) // no CommitQC
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error {
		return SaveConsensusState(tx, &ConsensusState{View: 5, LockedQC: GenesisQC(), LastCommittedQC: bad, VoteFloorPending: true})
	}); err != nil {
		t.Fatal(err)
	}
	s, e := v14P1Service(t, setup, base, newV14Net("p0"))
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.SetViewReportFloor(21, 0); err != nil {
		t.Fatal(err)
	}
	commitTo(t, setup, e, 23, types.Hash{0x23}, types.Hash{0x20})
	floor, pending := e.VoteFloor()
	if pending || floor != 24 {
		t.Fatalf("floor %d pending %v, want 24", floor, pending)
	}
	if st := am43Load(t, base); st.VoteFloorPending || st.VoteFloor != floor {
		t.Fatalf("record: floor %d pending %v, want %d", st.VoteFloor, st.VoteFloorPending, floor)
	}
}

// The CommitQC that ends the abstention is the lock of the same record, also
// when its block is known only as the committed one.
func TestEndRecordHoldsItsCommitAsLock(t *testing.T) {
	setup, block := newTestSetup(t, 4), types.Hash{0x20}
	e, _, j := v14Requester(t, setup, 3)
	if err := p1Deliver(e, MsgDecide, &Decide{View: 20, BlockHash: block, CommitQC: p1CommitQC(t, setup, p1TestIdentity, 20, block)}); err != nil {
		t.Fatal(err)
	}
	e.NoteCommittedOnOwnChain(block)
	if _, _, err := e.SetViewReportFloor(21, 0); err != nil {
		t.Fatal(err)
	}
	qc := p1CommitQC(t, setup, p1TestIdentity, 25, block)
	if err := e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCCommit, CertView: 25, QC: &qc}); err != nil {
		t.Fatal(err)
	}
	if floor, pending := e.VoteFloor(); pending || floor != 26 {
		t.Fatalf("floor %d pending %v, want 26", floor, pending)
	}
	if st := j.load(t); st.VoteFloorPending || st.LockedQC.View != 25 {
		t.Fatalf("record: pending %v lock %d, want 25", st.VoteFloorPending, st.LockedQC.View)
	}
}

// A restart between the collected floor and the first commit above it: the member
// abstains anew and needs a new collection. Meanwhile it gives no vote above the floor
// for a proposal whose justify is below the lock that the reports had shown.
func TestRestartBeforeTheCommitStillAbstains(t *testing.T) {
	const floor = 15
	n := newLostNet(t)
	n.fresh(1)
	n.restart(1, nil)
	e := n.engines[1]
	shown := p1VoteQC(t, n.setup, p1TestIdentity, 12, types.Hash{0x12}) // its block is not here
	if err := e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCVote, CertView: 12, QC: &shown}); err != nil {
		t.Fatal(err)
	}
	if got, set, err := e.SetViewReportFloor(0, floor); err != nil || !set || got != floor || e.LockedQC().View != 12 {
		t.Fatalf("floor %d set %v err %v, lock %d", got, set, err, e.LockedQC().View)
	}
	record := loadState(t, n.dbs[1])

	n.restart(1, nil)
	if got, pending := n.engines[1].VoteFloor(); !pending || got != 0 {
		t.Fatalf("after the restart: floor %d pending %v", got, pending)
	}
	if n.offer(1, "B") { // view 16, justify in view 8
		t.Fatal("voted before a commit above the collected floor")
	}
	commitTo(t, n.setup, n.engines[1], 16, n.blocks["B"], n.blocks["P"])
	if _, pending := n.engines[1].VoteFloor(); !pending {
		t.Fatal("the restarted member ended its abstention without a new collection")
	}
	if _, _, err := n.engines[1].SetViewReportFloor(0, floor); err != nil {
		t.Fatal(err)
	}
	commitTo(t, n.setup, n.engines[1], 25, types.Hash{0x25}, n.blocks["B"])
	n.restart(1, nil)
	if got, pending := n.engines[1].VoteFloor(); pending || got < floor || n.engines[1].LockedQC().View != 25 {
		t.Fatalf("after the end and a restart: floor %d pending %v lock %d", got, pending, n.engines[1].LockedQC().View)
	}

	// The same record with the floor in force: only the abstention held the vote back.
	record.VoteFloor, record.VoteFloorPending, record.VoteFloorLocked = floor, false, true
	n = newLostNet(t)
	n.fresh(1)
	if err := n.dbs[1].Update(t.Context(), func(tx kv.RwTx) error { return writeConsensusState(tx, record) }); err != nil {
		t.Fatal(err)
	}
	n.restart(1, nil)
	if !n.offer(1, "B") {
		t.Fatal("no vote: the proposal of this test does not show anything")
	}
}
