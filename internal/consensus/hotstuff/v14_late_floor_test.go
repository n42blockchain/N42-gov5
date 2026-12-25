// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A floor that is given while a member abstains covers the views that the
// member can enter by then. testdata/v14_lost_records_late_floor_6.json is the
// cross-client vector file "n42-v14-lost-records-late-floor-6".

package hotstuff

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
)

const lateFloorSHA256 = "285d32cb4ef851e2dbdbf563f9f601b3237c1cea509f4614f9d75cd567ebf342"

// start starts member i over db as a node start does; floor nil is a start
// without --consensus.vote-floor.
func (n *lostNet) start(i int, db kv.RwDB, floor *uint64) error {
	n.t.Helper()
	return n.startFrom(i, db, floor, nil)
}

// startFrom is start with --consensus.first-start-head, nil for none.
func (n *lostNet) startFrom(i int, db kv.RwDB, floor *uint64, head *types.Hash) error {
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
	if head != nil {
		if err := s.SetFirstStartHead(NamedHead{Number: 1, Hash: *head}); err != nil {
			n.t.Fatal(err)
		}
	}
	return s.recoverState()
}

// roundVotes counts the votes of the two rounds of a view.
type roundVotes struct {
	First  int `json:"first_round"`
	Second int `json:"second_round"`
}

// votesAt offers member i block name of view, on P, and then its PrepareQC. It
// returns the number of votes of each round.
func (n *lostNet) votesAt(i int, name string, view ViewNumber, leader int) roundVotes {
	n.t.Helper()
	e, ch, h := n.engines[i], n.outs[i], n.blocks[name]
	n.setup.signsLast(i)
	drainOutputs(ch)
	_ = p1Deliver(e, MsgProposal, p1Proposal(n.setup, p1TestIdentity, view, h, n.qc8, leader)) // may be refused
	e.noteProfile1HeaderView(h, view)
	p1Event(n.t, e, EventBlockImported, n.blocks["P"], types.Hash{})
	p1Executed(n.t, e, h, n.blocks["P"])
	p1Event(n.t, e, EventBlockChecked, h, n.blocks["P"])
	votes := roundVotes{First: p1Votes(ch, MsgVote)}
	_ = p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: view, BlockHash: h, QC: p1VoteQC(n.t, n.setup, p1TestIdentity, view, h)})
	votes.Second = p1Votes(ch, MsgCommitVote)
	return votes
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

// lateFloorCases decodes into cases the list named field in the last step of
// the vector.
func lateFloorCases(t *testing.T, vector, field string, cases any) {
	t.Helper()
	raw := readPinned(t, "testdata/v14_lost_records_late_floor_6.json", lateFloorSHA256)
	var file struct {
		Schema  string `json:"schema"`
		Vectors []struct {
			Name  string                       `json:"name"`
			Steps []map[string]json.RawMessage `json:"steps"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if file.Schema != "n42-v14-lost-records-late-floor-6" || len(file.Vectors) != 7 {
		t.Fatalf("schema %q, %d vectors", file.Schema, len(file.Vectors))
	}
	for _, v := range file.Vectors {
		if v.Name == vector {
			if err := json.Unmarshal(v.Steps[len(v.Steps)-1][field], cases); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("no vector %q", vector)
}

func TestV14LateFloorVectors(t *testing.T) {
	type floorCase struct {
		Floor     uint64                 `json:"operator_floor"`
		MayRefuse bool                   `json:"may_be_refused"`
		Abstains  bool                   `json:"abstains"`
		In16      *roundVotes            `json:"votes_in_view_16"`
		In24      map[string]*roundVotes `json:"votes_in_view_24"`
	}
	var floors [2][]floorCase
	lateFloorCases(t, "a_floor_that_comes_after_the_certificate", "floors", &floors[0])
	lateFloorCases(t, "a_floor_that_comes_while_the_view_is_being_entered", "floors", &floors[1])
	if len(floors[0]) != 4 || len(floors[1]) != 4 {
		t.Fatalf("%d and %d floors", len(floors[0]), len(floors[1]))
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
	// count offers B in view 16 and C in view 24. In the course "restarted" the
	// member restarts between them and is offered B once more.
	count := func(t *testing.T, n *lostNet, db kv.RwDB, c floorCase, course string) {
		want := c.In24[course]
		if c.In16 == nil || want == nil {
			t.Fatalf("floor %d: no votes in the file", c.Floor)
		}
		check := func() {
			if _, pending := n.engines[1].VoteFloor(); pending != c.Abstains {
				t.Fatalf("abstains %v, want %v", pending, c.Abstains)
			}
		}
		in16 := func() {
			check()
			if got := n.votesAt(1, "B", 16, 2); got != *c.In16 {
				t.Fatalf("votes in view 16: %+v, want %+v", got, *c.In16)
			}
		}
		in16()
		if course == "restarted" {
			if err := n.start(1, db, nil); err != nil {
				t.Fatal(err)
			}
			in16()
		}
		n.receive(1, "TC", 16)
		if view := n.engines[1].CurrentView(); view != 24 {
			t.Fatalf("view %d, want 24", view)
		}
		if got := n.votesAt(1, "C", 24, 3); got != *want {
			t.Fatalf("votes in view 24: %+v, want %+v", got, *want)
		}
		check()
	}
	courses := []string{"running", "restarted"}
	each := func(prefix string, cases []floorCase, run func(*testing.T, floorCase, string)) {
		for _, c := range cases {
			for _, course := range courses {
				t.Run(fmt.Sprintf("%s%d/%s", prefix, c.Floor, course), func(t *testing.T) { run(t, c, course) })
			}
		}
	}
	each("", floors[0], func(t *testing.T, c floorCase, course string) {
		n, db := back(t)
		before := floorRaw(t, db)
		if err := n.start(1, db, &c.Floor); err != nil {
			if !c.MayRefuse || !strings.Contains(err.Error(), "view 16") {
				t.Fatalf("floor %d: %v", c.Floor, err)
			}
			if !bytes.Equal(floorRaw(t, db), before) {
				t.Fatal("a refused floor changed the record")
			}
			if err := n.start(1, db, nil); err != nil {
				t.Fatal(err)
			}
		}
		count(t, n, db, c, course)
	})
	// The second vector: the floor comes while the entry into view 16 is being
	// written. In gov5 only the floor from reports can come then; its lower
	// bound stands for the vector's floor.
	each("entering/", floors[1], func(t *testing.T, c floorCase, course string) {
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
		if st := journalDecode(t, floorRaw(t, db)); st.LeastVoteFloor != ViewNumber(max(c.Floor, 16)) || !st.VoteFloorPending {
			t.Fatalf("on disk: floor %d pending %v", st.LeastVoteFloor, st.VoteFloorPending)
		}
		count(t, n, db, c, course)
	})
}

// backInView16 is member 1 without its record: it abstains on a new database
// and is in view 16 again by TC(9).
func backInView16(t *testing.T) (*lostNet, kv.RwDB) {
	t.Helper()
	n, db := newLostNet(t), memdb.NewTestDB(t)
	if err := n.start(1, db, nil); err != nil {
		t.Fatal(err)
	}
	n.receive(1, "TC", 9)
	if view := n.engines[1].CurrentView(); view != 16 {
		t.Fatalf("back in view %d, want 16", view)
	}
	return n, db
}

// votesIn17 brings member i to view 17 by PrepareQC(16) for A, offers it block
// D of view 17 on A and then its PrepareQC, and returns its votes of both
// rounds.
func (n *lostNet) votesIn17(i int) int {
	n.t.Helper()
	e, ch, a, d := n.engines[i], n.outs[i], n.blocks["A"], types.Hash{0x44, 17}
	qc16 := p1VoteQC(n.t, n.setup, p1TestIdentity, 16, a)
	e.mu.Lock()
	e.timerEndedView = 16 // the own timer of view 16 has ended
	e.mu.Unlock()
	if err := e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCVote, CertView: 16, QC: &qc16}); err != nil {
		n.t.Fatal(err)
	}
	if view := e.CurrentView(); view != 17 {
		n.t.Fatalf("view %d, want 17", view)
	}
	drainOutputs(ch)
	_ = p1Deliver(e, MsgProposal, p1Proposal(n.setup, p1TestIdentity, 17, d, qc16, 2)) // may be refused
	e.noteProfile1HeaderView(d, 17)
	p1Event(n.t, e, EventBlockImported, n.blocks["P"], types.Hash{})
	p1Executed(n.t, e, a, n.blocks["P"])
	p1Event(n.t, e, EventBlockImported, a, n.blocks["P"])
	p1Executed(n.t, e, d, a)
	p1Event(n.t, e, EventBlockChecked, d, a)
	votes := p1Votes(ch, MsgVote)
	_ = p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: 17, BlockHash: d, QC: p1VoteQC(n.t, n.setup, p1TestIdentity, 17, d)})
	return votes + p1Votes(ch, MsgCommitVote)
}

// TestLateFloorCoversTheCertificateOfTheOwnView is the third vector: the
// member holds PrepareQC(16) in view 16, handled or in a message for view 17
// that waits. The floor comes from the operator at a restart or from reports.
func TestLateFloorCoversTheCertificateOfTheOwnView(t *testing.T) {
	roads := map[string]func(n *lostNet){
		"handled": func(n *lostNet) {
			a := n.blocks["A"]
			_ = p1Deliver(n.engines[1], MsgPrepareQC, &PrepareQCMsg{View: 16, BlockHash: a, QC: p1VoteQC(t, n.setup, p1TestIdentity, 16, a)})
		},
		"waiting": func(n *lostNet) {
			qc16 := p1VoteQC(t, n.setup, p1TestIdentity, 16, n.blocks["A"])
			_ = p1Deliver(n.engines[1], MsgProposal, p1Proposal(n.setup, p1TestIdentity, 17, types.Hash{0x44, 17}, qc16, 2))
			if len(n.engines[1].futureMsgBuffer) != 1 {
				t.Fatal("the proposal of view 17 does not wait")
			}
		},
	}
	for road, bring := range roads {
		for _, floor := range []uint64{0, 15, 16} {
			t.Run(fmt.Sprintf("%s/operator/%d", road, floor), func(t *testing.T) {
				n, db := backInView16(t)
				bring(n)
				if view := n.engines[1].CurrentView(); view != 16 {
					t.Fatalf("view %d, want 16", view)
				}
				if err := n.start(1, db, &floor); err == nil || !strings.Contains(err.Error(), "can enter view 17") {
					t.Fatalf("floor %d: %v, want refused for view 17", floor, err)
				}
				if err := n.start(1, db, nil); err != nil {
					t.Fatal(err)
				}
				if got := n.votesIn17(1); got != 0 {
					t.Fatalf("%d votes in view 17", got)
				}
			})
			t.Run(fmt.Sprintf("%s/reports/%d", road, floor), func(t *testing.T) {
				n, db := backInView16(t)
				bring(n)
				if got, set, err := n.engines[1].SetViewReportFloor(0, ViewNumber(floor)); err != nil || !set || got != 17 {
					t.Fatalf("floor %d set %v err %v, want 17", got, set, err)
				}
				for range 2 { // at once, and after a restart
					if got := n.votesIn17(1); got != 0 {
						t.Fatalf("%d votes in view 17", got)
					}
					if err := n.start(1, db, nil); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
		t.Run(road+"/17 is taken", func(t *testing.T) {
			n, db := backInView16(t)
			bring(n)
			floor := uint64(17)
			if err := n.start(1, db, &floor); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestLateFloorCoversAJoinedView: f + 1 Timeouts brought the abstaining member
// to view 20. No certificate of a quorum leads there.
func TestLateFloorCoversAJoinedView(t *testing.T) {
	join := func(t *testing.T) (*lostNet, kv.RwDB) {
		n, db := backInView16(t)
		// Of two views: with the member's own, two Timeouts of view 20 are a TC.
		for sender, view := range map[int]ViewNumber{0: 20, 2: 21} {
			_ = p1Deliver(n.engines[1], MsgTimeout, p1FutureTimeout(n.setup, sender, view))
		}
		if view := n.engines[1].CurrentView(); view != 20 {
			t.Fatalf("view %d, want 20", view)
		}
		return n, db
	}
	for floor, refused := range map[uint64]bool{16: true, 19: true, 20: false} {
		n, db := join(t)
		if err := n.start(1, db, &floor); (err != nil) != refused {
			t.Fatalf("floor %d: %v, want refused %v", floor, err, refused)
		}
	}
	n, _ := join(t)
	if floor, set, err := n.engines[1].SetViewReportFloor(0, 0); err != nil || !set || floor != 20 {
		t.Fatalf("floor %d set %v err %v, want 20", floor, set, err)
	}
}

// TestLateFloorCoversAStoredHeader is the fourth vector: block A of view 16 is
// on the disk of a member that lost its vote record only.
func TestLateFloorCoversAStoredHeader(t *testing.T) {
	for _, floor := range []uint64{0, 15, 16} {
		t.Run(fmt.Sprintf("operator/%d", floor), func(t *testing.T) {
			n, db := newLostNet(t), memdb.NewTestDB(t)
			if err := n.start(1, db, nil); err != nil {
				t.Fatal(err)
			}
			storeHeader(t, &Service{db: db, ctx: context.Background()}, 1, 16, 1) // found after the start
			if err := n.start(1, db, &floor); err == nil || !strings.Contains(err.Error(), "blocks up to view 16") {
				t.Fatalf("floor %d: %v, want refused", floor, err)
			}
			if err := n.start(1, db, nil); err != nil {
				t.Fatal(err)
			}
			n.receive(1, "TC", 9)
			if got := n.votesAt(1, "B", 16, 2); got != (roundVotes{}) {
				t.Fatalf("%+v votes in view 16", got)
			}
		})
	}
	// The floor from reports: three members that hold genesis only answer.
	t.Run("reports", func(t *testing.T) {
		n, db := newLostNet(t), memdb.NewTestDB(t)
		if err := n.start(1, db, nil); err != nil {
			t.Fatal(err)
		}
		s := &Service{db: db, ctx: context.Background()}
		storeHeader(t, s, 1, 16, 1)
		net := newV14Net("p1")
		for _, i := range []int{0, 2, 3} {
			net.addServer(fmt.Sprintf("p%d", i), func(x types.Hash) ([]byte, error) { return n.genesisReport(i, x), nil })
		}
		cfg := v14Cfg()
		cfg.StoredView = func() (ViewNumber, error) { view, _, err := s.storedHeaderView(); return view, err }
		v14Collect(t, n.engines[1], net, cfg, 2*time.Second)
		if floor, pending := n.engines[1].VoteFloor(); pending || floor < 16 {
			t.Fatalf("floor %d pending %v, want at least 16", floor, pending)
		}
		n.receive(1, "TC", 9)
		if got := n.votesAt(1, "B", 16, 2); got != (roundVotes{}) {
			t.Fatalf("%+v votes in view 16", got)
		}
	})
	t.Run("not readable", func(t *testing.T) {
		n := newLostNet(t)
		if err := n.start(1, memdb.NewTestDB(t), nil); err != nil {
			t.Fatal(err)
		}
		net := newV14Net("p1")
		for _, i := range []int{0, 2, 3} {
			net.addServer(fmt.Sprintf("p%d", i), func(x types.Hash) ([]byte, error) { return n.genesisReport(i, x), nil })
		}
		cfg := v14Cfg()
		cfg.StoredView = func() (ViewNumber, error) { return 0, errors.New("no read") }
		v14Collect(t, n.engines[1], net, cfg, 200*time.Millisecond)
		if _, pending := n.engines[1].VoteFloor(); !pending {
			t.Fatal("a floor was set without a look at the stored headers")
		}
	})
}

// TestLateFloorAfterAPulledChild is the last step of the sixth vector: the
// member restarts with an operator floor after it pulled Q and, where the vector
// says so, stored its parent R. The floor is taken and stays far below the view of
// an R that was not stored. Which R is stored: TestHeaderViewVectors in internal/sync.
func TestLateFloorAfterAPulledChild(t *testing.T) {
	raw := readPinned(t, "testdata/v14_lost_records_late_floor_6.json", lateFloorSHA256)
	var file struct {
		Vectors []struct {
			Name  string `json:"name"`
			Steps []struct {
				View   uint64 `json:"view"`
				Enters uint64 `json:"enters"`
				Floor  uint64 `json:"operator_floor"`
				Below  uint64 `json:"floor_below"`
				Pulls  []struct {
					Q      *uint64 `json:"view_of_Q"`
					R      uint64  `json:"view_of_R"`
					Stores bool    `json:"stores_R"`
				} `json:"pulls"`
			} `json:"steps"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	last := file.Vectors[5]
	if last.Name != "a_child_without_a_view_lifts_no_bound" || len(last.Steps) != 4 || len(last.Steps[2].Pulls) != 4 {
		t.Fatalf("vector %q with %d steps", last.Name, len(last.Steps))
	}
	cert, floor, below := last.Steps[1], last.Steps[3].Floor, ViewNumber(last.Steps[3].Below)
	if floor == 0 || below <= ViewNumber(floor) {
		t.Fatalf("floor %d below %d", floor, below)
	}
	for i, p := range last.Steps[2].Pulls {
		for _, storesR := range []bool{p.Stores, true} {
			n, db := newLostNet(t), memdb.NewTestDB(t)
			if err := n.start(1, db, nil); err != nil {
				t.Fatal(err)
			}
			qc := p1VoteQC(t, n.setup, p1TestIdentity, cert.View, types.Hash{0x51, 9})
			if err := n.engines[1].AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCVote, CertView: cert.View, QC: &qc}); err != nil {
				t.Fatal(err)
			}
			if view := n.engines[1].CurrentView(); view != cert.Enters {
				t.Fatalf("view %d, want %d", view, cert.Enters)
			}
			s := &Service{db: db, ctx: context.Background()}
			if storesR {
				storeHeader(t, s, 1, p.R, 1)
			}
			if p.Q != nil {
				storeHeader(t, s, 2, *p.Q, 2)
			} else if err := db.Update(context.Background(), func(tx kv.RwTx) error {
				rawdb.WriteHeader(tx, &block.Header{Number: uint256.NewInt(2), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(0)})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			err := n.start(1, db, &floor)
			if storesR && p.R >= floor { // not the vector's: R here would stop the floor
				if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("blocks up to view %d", p.R)) {
					t.Fatalf("pull %d with R stored: %v, want refused", i, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("pull %d: %v", i, err)
			}
			if st := loadState(t, db); !st.VoteFloorPending || !st.VoteFloorGiven || st.LeastVoteFloor != ViewNumber(floor) || st.LeastVoteFloor >= below {
				t.Fatalf("pull %d: floor %d given %v pending %v, want %d", i, st.LeastVoteFloor, st.VoteFloorGiven, st.VoteFloorPending, floor)
			}
		}
	}
}

// TestHigherFloorStopsARecordedVote is the fifth vector. In gov5 a vote is
// recorded and handed out in one step under the engine lock, and an established
// floor rises only at a restart. So no floor comes in between while the member
// runs, and after the restart a recorded vote is not sent. The record is
// complete, so the member does not abstain: it votes above the floor.
func TestHigherFloorStopsARecordedVote(t *testing.T) {
	var cases []struct {
		Floor    uint64      `json:"operator_floor"`
		Abstains bool        `json:"abstains"`
		In16     *roundVotes `json:"votes_in_view_16"`
		In24     *roundVotes `json:"votes_in_view_24"`
	}
	lateFloorCases(t, "a_higher_floor_stops_what_is_on_its_way", "floors", &cases)
	if len(cases) != 2 {
		t.Fatalf("%d floors", len(cases))
	}
	for i := range 2 * len(cases) {
		c, above, floor := cases[i/2], i%2 == 1, cases[i/2].Floor
		t.Run(fmt.Sprintf("%d/above=%v", floor, above), func(t *testing.T) {
			if c.In16 == nil || c.In24 == nil {
				t.Fatal("no votes in the file")
			}
			n, db, zero := newLostNet(t), memdb.NewTestDB(t), uint64(0)
			n.blocks["C"] = types.Hash{0x43, 24}
			if err := n.start(1, db, &zero); err != nil {
				t.Fatal(err)
			}
			n.receive(1, "TC", 9)
			e := n.engines[1]
			j := &blockingJournal{VoteJournal: e.voteJournal, view: 16, writing: make(chan struct{}), release: make(chan struct{})}
			e.SetVoteJournal(j)
			voted, floored := make(chan bool, 1), make(chan bool, 1)
			go func() { voted <- n.offer(1, "B") }()
			<-j.writing // the vote for B is being recorded
			go func() {
				_, set, _ := e.SetViewReportFloor(0, ViewNumber(floor))
				floored <- set
			}()
			select {
			case <-floored:
				t.Fatal("a floor was looked at while a vote was being recorded")
			case <-time.After(50 * time.Millisecond):
			}
			close(j.release)
			if !<-voted {
				t.Fatal("no vote for B")
			}
			if <-floored {
				t.Fatal("an established floor was raised without a restart")
			}
			// The stop came between the record and the sending. The PrepareQC of view
			// 16 comes only now, so the vote of the second round is still open.
			if err := n.start(1, db, &floor); err != nil {
				t.Fatal(err)
			}
			if _, pending := n.engines[1].VoteFloor(); pending != c.Abstains {
				t.Fatalf("abstains %v, want %v", pending, c.Abstains)
			}
			if above {
				n.receive(1, "TC", 16)
				if got := n.votesAt(1, "C", 24, 3); got != *c.In24 {
					t.Fatalf("votes in view 24: %+v, want %+v", got, *c.In24)
				}
				return
			}
			if got := n.votesAt(1, "B", 16, 2); got != *c.In16 {
				t.Fatalf("votes in view 16: %+v, want %+v", got, *c.In16)
			}
			if e := n.engines[1]; e.ProductionRefused(16) == "" {
				t.Fatal("a block of view 16 may be produced")
			}
		})
	}
}

// TestRunningMemberKeepsItsLock is the seventh vector: a member that keeps
// running after PrepareQC(16) gives C on QC(8) no vote in the first round. It
// votes in the second one, on the verified PrepareQC(24).
func TestRunningMemberKeepsItsLock(t *testing.T) {
	var cases []struct {
		Votes bool `json:"votes_for_B"`
		Has   bool `json:"has_block_B"`
		In24  struct {
			First  int   `json:"first_round"`
			Second []int `json:"second_round_one_of"`
		} `json:"votes_in_view_24"`
		Lock ViewNumber `json:"lock_at_the_end"`
	}
	lateFloorCases(t, "a_running_member_with_a_lock_keeps_it", "cases", &cases)
	if len(cases) != 3 {
		t.Fatalf("%d cases", len(cases))
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("votes=%v/has=%v", c.Votes, c.Has), func(t *testing.T) {
			n, zero := newLostNet(t), uint64(0)
			n.blocks["C"] = types.Hash{0x43, 24}
			if err := n.start(1, memdb.NewTestDB(t), &zero); err != nil {
				t.Fatal(err)
			}
			n.hasBlock(1, "P")
			n.receive(1, "TC", 9)
			e, b := n.engines[1], n.blocks["B"]
			if c.Votes {
				if !n.offer(1, "B") {
					t.Fatal("no vote for B")
				}
			} else if c.Has {
				p1Executed(t, e, b, n.blocks["P"])
			}
			_ = p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: 16, BlockHash: b, QC: p1VoteQC(t, n.setup, p1TestIdentity, 16, b)})
			n.hasBlock(1, "C")
			n.receive(1, "TC", 16)
			if view := e.CurrentView(); view != 24 {
				t.Fatalf("view %d, want 24", view)
			}
			got := n.votesAt(1, "C", 24, 3)
			if want := (roundVotes{c.In24.First, 1}); got != want || !slices.Contains(c.In24.Second, got.Second) {
				t.Fatalf("votes in view 24: %+v, want %+v, in the file %+v", got, want, c.In24)
			}
			if lock := e.LockedQC().View; lock != c.Lock {
				t.Fatalf("lock %d at the end, want %d", lock, c.Lock)
			}
		})
	}
}

// TestMergeKeepsAbstentionAboveAnOlderFloor: an older vote store is put back
// beside the record of a member that abstains in view 16. Its floor 5 does not
// end the abstention; one that covers view 16 does.
func TestMergeKeepsAbstentionAboveAnOlderFloor(t *testing.T) {
	rec := func(view, floor ViewNumber, pending bool) *ConsensusState {
		return &ConsensusState{View: view, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloor: floor, VoteFloorPending: pending}
	}
	withQC := func(st *ConsensusState, view ViewNumber) *ConsensusState {
		st.EntryQC = &QuorumCertificate{View: view}
		return st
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
		{withQC(rec(16, 0, true), 16), rec(16, 16, false), true}, // PrepareQC(16) leads to 17
		{withQC(rec(16, 0, true), 16), rec(16, 17, false), false},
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
	if got := n.votesAt(1, "B", 16, 2); got != (roundVotes{}) {
		t.Fatalf("%+v votes in view 16", got)
	}
	// PrepareQC(16) came with the offer above: 17 is the least floor now.
	low, high := uint64(16), uint64(17)
	if err := n.start(1, db, &low); err == nil {
		t.Fatal("floor 16 taken with PrepareQC(16) held")
	}
	if err := n.start(1, db, &high); err != nil {
		t.Fatal(err)
	}
	if floor, pending := n.engines[1].VoteFloor(); floor != 0 || !pending {
		t.Fatalf("floor %d pending %v, want abstaining with floor 17 given", floor, pending)
	}
	endWithoutCommit(t, n.engines[1])
	if err := n.start(1, db, nil); err != nil {
		t.Fatal(err)
	}
	if floor, pending := n.engines[1].VoteFloor(); floor != 17 || pending {
		t.Fatalf("floor %d pending %v, want 17", floor, pending)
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
	endWithoutCommit(t, e)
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

// TestOlderVoteStoreNeverEndsAbstention: as above with floors that cover view
// 16, from a store that is behind the chaindata or ahead of it. A block of a later
// view may be on the disk, so only a floor given after the loss ends the
// abstention, in both stores. That the operator's 40 passes after a dropped 50
// is a known limit: the log names the 50, the record does not.
func TestOlderVoteStoreNeverEndsAbstention(t *testing.T) {
	setup := newTestSetup(t, 4)
	for _, c := range []struct {
		floor int64
		view  ViewNumber // of the vote store
	}{{16, 1}, {18, 1}, {50, 1}, {16, 16}, {25, 30}} {
		floor := c.floor
		path := filepath.Join(t.TempDir(), "votes")
		db := memdb.NewTestDB(t)
		start := func(db kv.RwDB, floor int64) (ViewNumber, bool) {
			s, e := floorVoteStoreService(t, setup, db, path, floor)
			if err := s.seedVoteStore(); err != nil {
				t.Fatal(err)
			}
			s.cancel()
			s.closeVoteStore()
			return e.VoteFloor()
		}
		old := memdb.NewTestDB(t)
		restartSaveJournal(t, &Service{db: old}, &ConsensusState{View: c.view, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()})
		start(old, floor)
		restartSaveJournal(t, &Service{db: db}, &ConsensusState{View: 16, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloorPending: true})
		for range 2 { // and again at the next start
			if got, pending := start(db, -1); got != 0 || !pending {
				t.Fatalf("floor %d of the older store: floor %d pending %v, want abstaining", floor, got, pending)
			}
		}
		for _, given := range []int64{40, -1} {
			// The floor that was dropped stays the least value of the operator's.
			want := ViewNumber(max(40, floor))
			if got, pending := start(db, given); got != want || pending {
				t.Fatalf("floor %d pending %v, want %d", got, pending, want)
			}
		}
	}
}

// TestReportFloorReachesChaindata: a floor from view reports is in the vote
// store first. After a crash before the write to chaindata the member abstains
// again; after it the floor stays, also when a snapshot of the state from before
// the floor is written later.
func TestReportFloorReachesChaindata(t *testing.T) {
	setup := newTestSetup(t, 4)
	for _, written := range []bool{false, true} {
		path, db := filepath.Join(t.TempDir(), "votes"), memdb.NewTestDB(t)
		abstaining := func() *ConsensusState {
			return &ConsensusState{View: 16, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), VoteFloorPending: true}
		}
		restartSaveJournal(t, &Service{db: db}, abstaining())
		s, _ := floorVoteStoreService(t, setup, db, path, -1)
		if err := s.seedVoteStore(); err != nil {
			t.Fatal(err)
		}
		if err := s.voteDB.Update(context.Background(), func(tx kv.RwTx) error { return RaiseJournalledVoteFloor(tx, 20) }); err != nil {
			t.Fatal(err)
		}
		if written {
			s.journalReportFloor(20)
			restartSaveJournal(t, &Service{db: db}, abstaining())
		}
		s.cancel()
		s.closeVoteStore()
		s, e := floorVoteStoreService(t, setup, db, path, -1)
		floor, pending := e.VoteFloor()
		s.cancel()
		s.closeVoteStore()
		if pending == written || (written && floor != 20) {
			t.Fatalf("written %v: floor %d pending %v", written, floor, pending)
		}
	}
}

// TestCertificateKeptForTheFloorIsNoCommit: a CommitQC in a message for a later
// view is kept for the floor. A restart in the earlier view does not take it as
// this member's committed block or lock.
func TestCertificateKeptForTheFloorIsNoCommit(t *testing.T) {
	n, db := backInView16(t)
	a := n.blocks["A"]
	qc := p1CommitQC(t, n.setup, p1TestIdentity, 16, a)
	_ = p1Deliver(n.engines[1], MsgProposal, p1Proposal(n.setup, p1TestIdentity, 17, types.Hash{0x44, 17}, qc, 2))
	if err := n.start(1, db, nil); err != nil {
		t.Fatal(err)
	}
	e := n.engines[1]
	if e.entryQC == nil || e.entryQC.View != 16 {
		t.Fatal("the certificate is not in the record")
	}
	if lock, committed := e.roundState.LockedQC().View, e.roundState.LastCommittedQC().View; e.CurrentView() != 16 || lock >= 16 || committed >= 16 {
		t.Fatalf("view %d, lock %d, committed %d", e.CurrentView(), lock, committed)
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
