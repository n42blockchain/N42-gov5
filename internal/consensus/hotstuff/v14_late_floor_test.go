// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A floor that comes after a certificate brought the abstaining member back to
// a view it may have signed in. testdata/v14_lost_records_late_floor.json is
// the cross-client vector file "n42-v14-lost-records-late-floor".

package hotstuff

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

const lateFloorSHA256 = "2880ffba027e48c05727f2db22fdd6f0c3704a08c43ccee11360293967eccccc"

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

func TestV14LateFloorVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/v14_lost_records_late_floor.json")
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
	if file.Schema != "n42-v14-lost-records-late-floor" || len(file.Vectors) != 1 || len(file.Vectors[0].Steps) != 5 {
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
			in24 := c.In24Taken
			if err := n.start(1, db, &c.Floor); err != nil {
				if !c.MayRefuse || !strings.Contains(err.Error(), "view 16") {
					t.Fatalf("floor %d: %v", c.Floor, err)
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
	// Control: the engine alone takes such a floor and votes B in view 16.
	for _, floor := range last.WithoutTheRule.Floors {
		n, _ := back(t)
		n.engines[1].SetOperatorVoteFloor(ViewNumber(floor))
		if !n.offer(1, "B") {
			t.Fatalf("control, floor %d: no second vote in view 16", floor)
		}
	}
}
