// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A floor that comes after a certificate brought the abstaining member back to
// a view it may have signed in. testdata/v14_lost_records_late_floor_2.json is
// the cross-client vector file "n42-v14-lost-records-late-floor-2".

package hotstuff

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

const lateFloorSHA256 = "0f079d709fc9638b0f8d6396c9e111ea4939c5ca0f6249fcde69f9152b02ec1d"

// start starts member i over db as a node start does; floor nil is a start
// without --consensus.vote-floor.
func (n *lostNet) start(i int, db kv.RwDB, floor *uint64) error {
	n.t.Helper()
	e := n.fresh(i)
	ctx, cancel := context.WithCancel(context.Background())
	n.t.Cleanup(cancel)
	s := &Service{engine: &HotStuff{engine: e}, db: db, ctx: ctx}
	e.SetVoteJournal(s)
	if floor != nil {
		if err := s.SetOperatorVoteFloor(*floor); err != nil {
			n.t.Fatal(err)
		}
	}
	return s.recoverState()
}

// votesAt offers member i block name of view, on P, and then its PrepareQC. It
// returns the number of votes of both rounds.
func (n *lostNet) votesAt(i int, name string, view ViewNumber, leader int) int {
	n.t.Helper()
	e, ch, h := n.engines[i], n.outs[i], n.blocks[name]
	drainOutputs(ch)
	_ = p1Deliver(e, MsgProposal, p1Proposal(n.setup, p1TestIdentity, view, h, n.qc8, leader)) // may be refused
	e.noteProfile1HeaderView(h, view)
	p1Event(n.t, e, EventBlockImported, n.blocks["P"], types.Hash{})
	p1Executed(n.t, e, h, n.blocks["P"])
	p1Event(n.t, e, EventBlockChecked, h, n.blocks["P"])
	votes := p1Votes(ch, MsgVote)
	_ = p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: view, BlockHash: h, QC: p1VoteQC(n.t, n.setup, p1TestIdentity, view, h)})
	return votes + p1Votes(ch, MsgCommitVote)
}

// blockingJournal holds the first write of a record in view until release.
type blockingJournal struct {
	VoteJournal
	view             ViewNumber
	once             sync.Once
	writing, release chan struct{}
}

func (j *blockingJournal) JournalVote(st *ConsensusState) error {
	if st.View == j.view {
		j.once.Do(func() { close(j.writing); <-j.release })
	}
	return j.VoteJournal.JournalVote(st)
}

func TestV14LateFloorVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/v14_lost_records_late_floor_2.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != lateFloorSHA256 {
		t.Fatalf("vector file sha256 %x, want %s", sum, lateFloorSHA256)
	}
	type floorCase struct {
		Floor       uint64 `json:"operator_floor"`
		In16        int    `json:"votes_in_view_16"`
		MayRefuse   bool   `json:"may_be_refused"`
		In24Taken   int    `json:"votes_in_view_24_if_taken"`
		In24Refused int    `json:"votes_in_view_24_if_refused"`
	}
	var file struct {
		Schema  string `json:"schema"`
		Vectors []struct {
			Steps []struct {
				Floors         []floorCase `json:"floors"`
				WithoutTheRule struct {
					Floors []uint64 `json:"floors"`
				} `json:"without_the_rule"`
			} `json:"steps"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if file.Schema != "n42-v14-lost-records-late-floor-2" || len(file.Vectors) != 2 ||
		len(file.Vectors[0].Steps) != 5 || len(file.Vectors[1].Steps) != 5 {
		t.Fatalf("schema %q, %d vectors", file.Schema, len(file.Vectors))
	}
	last := file.Vectors[0].Steps[4]
	if len(last.Floors) != 4 || len(last.WithoutTheRule.Floors) != 2 {
		t.Fatalf("%d floors, control %v", len(last.Floors), last.WithoutTheRule.Floors)
	}

	// back is member 1 after the loss: it voted A in view 16 with its old
	// record, abstains on the new database db and is in view 16 again.
	back := func(t *testing.T) (*lostNet, kv.RwDB) {
		n, zero := newLostNet(t), uint64(0)
		n.blocks["C"] = types.Hash{0x43, 24}
		if err := n.start(1, memdb.NewTestDB(t), &zero); err != nil {
			t.Fatal(err)
		}
		if !n.offer(1, "A") {
			t.Fatal("no first vote in view 16")
		}
		db := memdb.NewTestDB(t)
		if err := n.start(1, db, nil); err != nil {
			t.Fatal(err)
		}
		n.receive(1, "TC", 9)
		if view := n.engines[1].CurrentView(); view != 16 {
			t.Fatalf("back in view %d, want 16", view)
		}
		return n, db
	}
	for _, c := range last.Floors {
		t.Run(fmt.Sprint(c.Floor), func(t *testing.T) {
			n, db := back(t)
			in24, before := c.In24Taken, floorRaw(t, db)
			if err := n.start(1, db, &c.Floor); err != nil {
				if !c.MayRefuse || !strings.Contains(err.Error(), "view 16") {
					t.Fatalf("floor %d: %v", c.Floor, err)
				}
				if !bytes.Equal(floorRaw(t, db), before) {
					t.Fatal("a refused floor changed the record")
				}
				in24 = c.In24Refused
				if err := n.start(1, db, nil); err != nil {
					t.Fatal(err)
				}
				if _, pending := n.engines[1].VoteFloor(); !pending {
					t.Fatal("a refused floor ended the abstention")
				}
			}
			for _, when := range []string{"at once", "after a restart"} {
				if got := n.votesAt(1, "B", 16, 2); got != c.In16 {
					t.Fatalf("%s: %d votes in view 16, want %d", when, got, c.In16)
				}
				if err := n.start(1, db, nil); err != nil {
					t.Fatal(err)
				}
			}
			n.receive(1, "TC", 16)
			if view := n.engines[1].CurrentView(); view != 24 {
				t.Fatalf("view %d, want 24", view)
			}
			if got := n.votesAt(1, "C", 24, 3); got != in24 {
				t.Fatalf("%d votes in view 24, want %d", got, in24)
			}
		})
	}
	// The second vector: the floor comes while the entry into view 16 is being
	// written. In gov5 only the floor from reports can come then; its lower
	// bound stands for the vector's floor.
	entering := file.Vectors[1].Steps[4]
	if len(entering.Floors) != 4 {
		t.Fatalf("%d floors while entering", len(entering.Floors))
	}
	for _, c := range entering.Floors {
		t.Run(fmt.Sprintf("entering/%d", c.Floor), func(t *testing.T) {
			n, db := newLostNet(t), memdb.NewTestDB(t)
			n.blocks["C"] = types.Hash{0x43, 24}
			if err := n.start(1, db, nil); err != nil {
				t.Fatal(err)
			}
			e := n.engines[1]
			j := &blockingJournal{VoteJournal: e.voteJournal, view: 16, writing: make(chan struct{}), release: make(chan struct{})}
			e.SetVoteJournal(j)
			entered, floored := make(chan error, 1), make(chan error, 1)
			tc := p1TC(t, n.setup, 9, n.qc8)
			go func() {
				entered <- e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindTC, CertView: 9, TC: &tc})
			}()
			<-j.writing // TC(9) is accepted, the entry into view 16 is not on disk
			go func() {
				_, set, err := e.SetViewReportFloor(0, ViewNumber(c.Floor))
				if err == nil && !set {
					err = errors.New("the floor was not set")
				}
				floored <- err
			}()
			select {
			case err := <-floored:
				t.Fatalf("a floor was set during the entry: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			close(j.release)
			if err := <-entered; err != nil {
				t.Fatal(err)
			}
			if err := <-floored; err != nil {
				t.Fatal(err)
			}
			if floor, pending := floorOf(t, db); floor != ViewNumber(max(c.Floor, 16)) || pending {
				t.Fatalf("on disk: floor %d pending %v", floor, pending)
			}
			for _, when := range []string{"at once", "after a restart"} {
				if got := n.votesAt(1, "B", 16, 2); got != c.In16 {
					t.Fatalf("%s: %d votes in view 16, want %d", when, got, c.In16)
				}
				if err := n.start(1, db, nil); err != nil {
					t.Fatal(err)
				}
			}
			n.receive(1, "TC", 16)
			if got := n.votesAt(1, "C", 24, 3); got != c.In24Taken {
				t.Fatalf("%d votes in view 24, want %d", got, c.In24Taken)
			}
		})
	}
	// Control: the engine alone takes such a floor and votes B in view 16.
	for _, floor := range last.WithoutTheRule.Floors {
		n, _ := back(t)
		n.engines[1].SetOperatorVoteFloor(ViewNumber(floor))
		if !n.offer(1, "B") {
			t.Fatalf("control, floor %d: no second vote in view 16", floor)
		}
	}
}

// TestMergeKeepsAbstentionAboveAnOlderFloor: an older vote store is put back
// beside the record of a member that abstains in view 16. Its floor 5 does not
// end the abstention; one that covers view 16 does.
func TestMergeKeepsAbstentionAboveAnOlderFloor(t *testing.T) {
	rec := func(view, floor ViewNumber, pending bool) *ConsensusState {
		return &ConsensusState{View: view, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloor: floor, VoteFloorPending: pending}
	}
	for _, c := range []struct {
		a, b    *ConsensusState
		pending bool
	}{
		{rec(16, 0, true), rec(7, 5, false), true},
		{rec(16, 0, true), rec(7, 15, false), true},
		{rec(16, 0, true), rec(7, 16, false), false},
		{rec(16, 0, true), rec(7, 0, false), true},
		{rec(16, 0, true), rec(3, 0, true), true},
		{rec(16, 5, false), rec(7, 5, false), false},
	} {
		for _, pair := range [][2]*ConsensusState{{c.a, c.b}, {c.b, c.a}} {
			m, err := mergeConsensusStates(pair[0], pair[1])
			if err != nil {
				t.Fatal(err)
			}
			want := max(c.a.VoteFloor, c.b.VoteFloor)
			if c.pending {
				want = 0
			}
			if m.VoteFloor != want || m.VoteFloorPending != c.pending {
				t.Errorf("floor %d pending %v, want %d %v (a view %d, b floor %d)", m.VoteFloor, m.VoteFloorPending, want, c.pending, c.a.View, c.b.VoteFloor)
			}
		}
	}

	// On disk and in the engine: abstaining until a floor that covers the view
	// comes. The record is the plain abstaining one, floor 0 with the mark, so
	// an older binary abstains on it too (testdata/v14_abstain_record.hex).
	n, db := newLostNet(t), memdb.NewTestDB(t)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := SaveConsensusState(tx, rec(16, 0, true)); err != nil {
			return err
		}
		return SaveConsensusState(tx, rec(7, 5, false))
	}); err != nil {
		t.Fatal(err)
	}
	golden, err := os.ReadFile("testdata/v14_abstain_record.hex")
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(floorRaw(t, db)); got != strings.TrimSpace(string(golden)) {
		t.Fatalf("record %s, want %s", got, golden)
	}
	if err := n.start(1, db, nil); err != nil {
		t.Fatal(err)
	}
	if floor, pending := n.engines[1].VoteFloor(); floor != 0 || !pending {
		t.Fatalf("floor %d pending %v, want 0 and abstaining", floor, pending)
	}
	if got := n.votesAt(1, "B", 16, 2); got != 0 {
		t.Fatalf("%d votes in view 16", got)
	}
	low, high := uint64(15), uint64(16)
	if err := n.start(1, db, &low); err == nil {
		t.Fatal("floor 15 taken in view 16")
	}
	if err := n.start(1, db, &high); err != nil {
		t.Fatal(err)
	}
	if err := n.start(1, db, nil); err != nil {
		t.Fatal(err)
	}
	if floor, pending := n.engines[1].VoteFloor(); floor != 16 || pending {
		t.Fatalf("floor %d pending %v, want 16", floor, pending)
	}
}

// TestReportFloorCoversAJournalledEntry: the entry into view 24 is on disk but
// the member did not get there. The floor covers it, so the abstention ends on
// disk too.
func TestReportFloorCoversAJournalledEntry(t *testing.T) {
	n, db := newLostNet(t), memdb.NewTestDB(t)
	if err := n.start(1, db, nil); err != nil {
		t.Fatal(err)
	}
	n.receive(1, "TC", 9)
	e := n.engines[1]
	e.mu.Lock()
	err := e.journalEntryAhead(24)
	e.mu.Unlock()
	if err != nil || e.CurrentView() != 16 {
		t.Fatalf("view %d: %v", e.CurrentView(), err)
	}
	if floor, set, err := e.SetViewReportFloor(0, 0); err != nil || !set || floor != 24 {
		t.Fatalf("floor %d set %v err %v, want 24", floor, set, err)
	}
	if floor, pending := floorOf(t, db); floor != 24 || pending {
		t.Fatalf("on disk: floor %d pending %v, want 24", floor, pending)
	}
}

// TestOlderVoteStoreKeepsAbstention: chaindata was lost, the member abstains
// in view 16 on a new one, and then an older vote store with floor 5 is put
// back beside it.
func TestOlderVoteStoreKeepsAbstention(t *testing.T) {
	setup := newTestSetup(t, 4)
	path := filepath.Join(t.TempDir(), "votes")
	s, _ := floorVoteStoreService(t, setup, memdb.NewTestDB(t), path, 5)
	if err := s.seedVoteStore(); err != nil {
		t.Fatal(err)
	}
	s.cancel()
	s.closeVoteStore()

	db := memdb.NewTestDB(t)
	restartSaveJournal(t, &Service{db: db}, &ConsensusState{View: 16, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloorPending: true})
	s, e := floorVoteStoreService(t, setup, db, path, -1)
	if floor, pending := e.VoteFloor(); floor != 0 || !pending {
		t.Fatalf("floor %d pending %v, want 0 and abstaining", floor, pending)
	}
	s.cancel()
	s.closeVoteStore()
	_, e = floorVoteStoreService(t, setup, db, path, 16)
	if floor, pending := e.VoteFloor(); floor != 16 || pending {
		t.Fatalf("floor %d pending %v, want 16", floor, pending)
	}
}

// TestFloorBelowAnEpochBoundaryRefused: the vote record is lost, the epoch
// record is not, and it raises the start view to the first view of the epoch.
func TestFloorBelowAnEpochBoundaryRefused(t *testing.T) {
	setup := newTestSetup(t, 4)
	for floor, refused := range map[uint64]bool{0: true, 200: true, 201: false} {
		base, _ := newTestServiceWithDB(t, setup)
		if err := base.db.Update(context.Background(), func(tx kv.RwTx) error {
			return SaveActiveEpoch(tx, 1, setup.validators, setup.f)
		}); err != nil {
			t.Fatal(err)
		}
		s, e, _ := e7aService(t, setup, base)
		e.epochManager.epochLength = 200
		if err := s.SetOperatorVoteFloor(floor); err != nil {
			t.Fatal(err)
		}
		if err := s.recoverState(); (err != nil) != refused || (refused && !strings.Contains(err.Error(), "view 201")) {
			t.Fatalf("floor %d: %v, want refused %v", floor, err, refused)
		}
	}
}
