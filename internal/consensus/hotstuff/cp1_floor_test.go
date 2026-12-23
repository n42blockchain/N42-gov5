// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// CP1 section 6: on a datadir started from a snapshot bundle the node
// refuses any vote floor below VAT(q + 1) (q: the bundle's highest verified
// certificate view; q + 2 at tenure 1), from the operator or from V14-1.

package hotstuff

import (
	"context"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

func cp1WriteQ(t *testing.T, base *Service, q uint64) {
	t.Helper()
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error { return WriteCP1AnchorView(tx, q) }); err != nil {
		t.Fatal(err)
	}
}

func TestCP1OperatorFloorBelowQPlus2Refused(t *testing.T) {
	setup := newTestSetup(t, 4)
	const q = 100
	for _, op := range []uint64{0, 50, q, q + 1} {
		base, _ := newTestServiceWithDB(t, setup)
		cp1WriteQ(t, base, q)
		s, _, _ := e7aService(t, setup, base)
		if err := s.SetOperatorVoteFloor(op); err != nil {
			t.Fatal(err)
		}
		err := s.recoverState()
		if err == nil || !strings.Contains(err.Error(), "below VAT(q + 1)") {
			t.Fatalf("operator floor %d with q %d: start not refused (%v)", op, q, err)
		}
		if st := am43Load(t, base); st != nil {
			t.Fatalf("operator floor %d: a refused start journalled %+v", op, st)
		}
	}
	// q + 2 and above start, the floor is the operator's.
	for _, op := range []uint64{q + 2, q + 50} {
		base, _ := newTestServiceWithDB(t, setup)
		cp1WriteQ(t, base, q)
		s, e, _ := e7aService(t, setup, base)
		if err := s.SetOperatorVoteFloor(op); err != nil {
			t.Fatal(err)
		}
		if err := s.recoverState(); err != nil {
			t.Fatalf("operator floor %d: %v", op, err)
		}
		if floor, pending := e.VoteFloor(); floor != op || pending {
			t.Fatalf("floor %d pending %v, want %d", floor, pending, op)
		}
	}
	// Without a bundle the operator knob keeps its AM43 meaning (0 valid).
	base, _ := newTestServiceWithDB(t, setup)
	s, e, _ := e7aService(t, setup, base)
	if err := s.SetOperatorVoteFloor(0); err != nil {
		t.Fatal(err)
	}
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if floor, pending := e.VoteFloor(); floor != 0 || pending {
		t.Fatalf("no bundle, operator 0: floor %d pending %v", floor, pending)
	}
}

// Without the operator knob a CP1 start abstains, and the V14-1 floor of a
// genesis-only W0 is q + 2, not 2.
func TestCP1ViewReportFloorAtLeastQPlus2(t *testing.T) {
	setup := newTestSetup(t, 4)
	const q = 100
	base, _ := newTestServiceWithDB(t, setup)
	cp1WriteQ(t, base, q)
	s, e, _ := e7aService(t, setup, base)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if _, pending := e.VoteFloor(); !pending {
		t.Fatal("CP1 start without a floor source does not abstain")
	}
	if s.viewReportMinFloor != q+2 {
		t.Fatalf("view-report minimum floor %d, want %d", s.viewReportMinFloor, q+2)
	}
	if floor, set, err := e.SetViewReportFloor(0, s.viewReportMinFloor); err != nil || !set || floor != q+2 {
		t.Fatalf("floor %d set %v err %v, want q + 2 = %d", floor, set, err, q+2)
	}
	endWithoutCommit(t, e)
	if st := am43Load(t, base); st.VoteFloor != q+2 || st.VoteFloorPending {
		t.Fatalf("journal floor %d pending %v", st.VoteFloor, st.VoteFloorPending)
	}
}

// A damaged q record refuses the start: the bound must not vanish.
func TestCP1DamagedQRecordRefused(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error {
		return tx.Put(modules.HotStuffState, cp1AnchorViewKey, []byte{1, 2, 3})
	}); err != nil {
		t.Fatal(err)
	}
	s, _, _ := e7aService(t, setup, base)
	if err := s.recoverState(); err == nil {
		t.Fatal("damaged CP1 q record accepted")
	}
}

// At tenure 8 (rotation from view 0, no epochs) the CP1 minimum is
// VAT(q + 1) = 104 for q = 100, not q + 2 = 102: an operator floor of 102
// is refused, 104 starts, and an abstaining start's V14-1 floor of a
// genesis-only round is 104.
func TestCP1MinFloorIsVATOfQPlus1AtTenure8(t *testing.T) {
	setup := newTestSetup(t, 4)
	const q = 100
	tenure8 := func(e *ConsensusEngine) {
		e.mu.Lock()
		e.leaderTenure = 8
		e.mu.Unlock()
		e.SetRotateOnTimeout(true, 0)
	}
	if got := CP1MinFloor(q, EnterRule{Tenure: 8, Rotate: true}); got != 104 {
		t.Fatalf("CP1MinFloor(100) at tenure 8 = %d, want 104", got)
	}
	for _, c := range []struct {
		op uint64
		ok bool
	}{{q + 2, false}, {103, false}, {104, true}} {
		base, _ := newTestServiceWithDB(t, setup)
		cp1WriteQ(t, base, q)
		s, e, _ := e7aService(t, setup, base)
		tenure8(e)
		if err := s.SetOperatorVoteFloor(c.op); err != nil {
			t.Fatal(err)
		}
		err := s.recoverState()
		if c.ok != (err == nil) {
			t.Fatalf("operator floor %d at tenure 8: err %v, want ok %v", c.op, err, c.ok)
		}
	}
	base, _ := newTestServiceWithDB(t, setup)
	cp1WriteQ(t, base, q)
	s, e, _ := e7aService(t, setup, base)
	tenure8(e)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if s.viewReportMinFloor != 104 {
		t.Fatalf("view-report minimum floor %d, want 104", s.viewReportMinFloor)
	}
	if floor, set, err := e.SetViewReportFloor(1, s.viewReportMinFloor); err != nil || !set || floor != 104 {
		t.Fatalf("floor %d set %v err %v, want 104", floor, set, err)
	}
}
