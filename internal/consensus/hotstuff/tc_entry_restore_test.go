// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Restart with journalled entry certificates (V14-1) that do not verify:
// the pin binary records a non-advancing TC without verifying it and
// journals it as EntryTC. On recovery such a certificate is dropped: not
// held, not re-sent, not counted in E of the start rule, removed from the
// record on disk and not journalled again.

package hotstuff

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
)

const (
	tcrView     = 14 // the journalled view
	tcrTimedOut = 13 // S of the start rule: Timeout(13) was sent
	tcrTCView   = 12 // the entry TC: VAT(12) = 13 >= S when it counts
)

// tcrSave writes st into the chaindata record as is (as the pin would).
func tcrSave(t *testing.T, base *Service, st *ConsensusState) {
	t.Helper()
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error { return writeConsensusState(tx, st) }); err != nil {
		t.Fatal(err)
	}
}

// tcrRecord is the journal of a node that timed out in tcrTimedOut and
// entered tcrView by tc.
func tcrRecord(tc *TimeoutCertificate) *ConsensusState {
	return &ConsensusState{
		View: tcrView, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(),
		HighestTimeoutView: tcrTimedOut, EntryTC: tc,
	}
}

// tcrStart starts validator 0 on base's store (profile 1 when p1).
func tcrStart(t *testing.T, setup *testSetup, base *Service, p1 bool) (*ConsensusEngine, chan EngineOutput) {
	t.Helper()
	s, e, out := e7aService(t, setup, base)
	if p1 {
		e.EnableH2V4(p1TestIdentity)
		e.SetProfile1(setup.vs)
	}
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	drainOutputs(out)
	return e, out
}

// tcrOwnTimeoutHighTC times the node out and returns the HighTC view of its
// own Timeout (0: none).
func tcrOwnTimeoutHighTC(t *testing.T, e *ConsensusEngine, out chan EngineOutput) ViewNumber {
	t.Helper()
	if err := timeoutNow(e); err != nil {
		t.Fatal(err)
	}
	for _, o := range drainOutputs(out) {
		if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgTimeout {
			if tc := o.Message.Payload.(*TimeoutMessage).HighTC; tc != nil {
				return tc.View
			}
			return 0
		}
	}
	t.Fatal("no own Timeout broadcast")
	return 0
}

func tcrEntryTCView(t *testing.T, base *Service) ViewNumber {
	t.Helper()
	st := am43Load(t, base)
	if st == nil || st.EntryTC == nil {
		return 0
	}
	return st.EntryTC.View
}

// A journalled entry TC that does not verify is dropped on restart; a valid
// one is restored, as before.
func TestRestartDropsUnverifiedEntryTC(t *testing.T) {
	for _, p1 := range []bool{true, false} {
		setup := newTestSetup(t, 4)
		probe, _ := am33bEngine(t, setup, 0, 1, p1)
		msg := probe.timeoutSigningMessage(tcrTCView)
		q := []int{0, 1, 2}
		badAgg := tcvSign(t, setup, tcrTCView, msg, q, nil)
		badAgg.AggregateSignature = tcvSign(t, setup, tcrTCView-1, probe.timeoutSigningMessage(tcrTCView-1), q, nil).AggregateSignature
		cases := map[string]struct {
			tc    *TimeoutCertificate
			valid bool
		}{
			"valid":         {tcvSign(t, setup, tcrTCView, msg, q, nil), true},
			"bad-aggregate": {badAgg, false},
			"wrong-signers": {tcvSign(t, setup, tcrTCView, msg, q, []int{1, 2, 3}), false},
		}
		for name, c := range cases {
			t.Run(name, func(t *testing.T) {
				base, _ := newTestServiceWithDB(t, setup)
				tcrSave(t, base, tcrRecord(c.tc))
				if p1 && JournalEnter(tcrRecord(c.tc), probe.EnterRule()) < tcrTimedOut {
					t.Fatalf("fixture: the entry TC does not lift E to S")
				}
				want := ViewNumber(0)
				if c.valid {
					want = tcrTCView
				}

				e, out := tcrStart(t, setup, base, p1)
				e.mu.Lock()
				held := e.roundState.HighestTC()
				e.mu.Unlock()
				if got := tcvView(held); got != want {
					t.Fatalf("held TC view %d, want %d", got, want)
				}
				if p1 {
					// E without the TC is enter(genesis lock) = 1 < S = 13.
					if withheld := e.ViewReportsWithheld(); withheld == c.valid {
						t.Fatalf("view reports withheld %v, want %v", withheld, !c.valid)
					}
				}
				if got := tcrEntryTCView(t, base); got != want {
					t.Fatalf("record on disk after recovery: EntryTC view %d, want %d", got, want)
				}
				if got := tcrOwnTimeoutHighTC(t, e, out); got != want {
					t.Fatalf("own Timeout HighTC view %d, want %d", got, want)
				}
				if got := tcrEntryTCView(t, base); got != want {
					t.Fatalf("record after the next journal write: EntryTC view %d, want %d", got, want)
				}
			})
		}
	}
}

// A journalled entry QC or JC that does not verify is dropped on restart
// too: not held, removed from the record.
func TestRestartDropsUnverifiedEntryQCAndJC(t *testing.T) {
	setup := newTestSetup(t, 4)
	qc := p1QC(t, setup.keys, setup.vs, tcrTCView, types.Hash{0x12}, SigningMessage(tcrTCView, types.Hash{0x12}), 0, 1, 2)
	qc.AggregateSignature = p1QC(t, setup.keys, setup.vs, tcrTCView, types.Hash{0x13}, SigningMessage(tcrTCView, types.Hash{0x13}), 0, 1, 2).AggregateSignature
	jc, err := FormJC([]*TimeoutMessage{p1FutureTimeout(setup, 1, tcrTimedOut), p1FutureTimeout(setup, 3, tcrTimedOut)})
	if err != nil {
		t.Fatal(err)
	}
	other, err := FormJC([]*TimeoutMessage{p1FutureTimeout(setup, 1, tcrView), p1FutureTimeout(setup, 3, tcrView)})
	if err != nil {
		t.Fatal(err)
	}
	jc.AggregateSignature = other.AggregateSignature

	base, _ := newTestServiceWithDB(t, setup)
	st := tcrRecord(nil)
	st.EntryQC, st.EntryJC = &qc, jc
	tcrSave(t, base, st)

	e, _ := tcrStart(t, setup, base, true)
	e.mu.Lock()
	heldQC, heldJC := e.entryQC, e.joinCert
	e.mu.Unlock()
	if heldQC != nil || heldJC != nil {
		t.Fatalf("unverified entry certificates held: qc %v jc %v", heldQC, heldJC)
	}
	if !e.ViewReportsWithheld() {
		t.Fatal("unverified entry certificates counted in E")
	}
	if got := am43Load(t, base); got.EntryQC != nil || got.EntryJC != nil {
		t.Fatalf("record keeps qc %v jc %v", got.EntryQC, got.EntryJC)
	}
}

// A valid TC is held; an invalid higher one arrives on each carrier and is
// not recorded. An invalid lower one is not even verified (the pre-filter):
// the V14-3 failed-aggregate memo does not grow, while the higher one does
// add a failure, which shows it was verified.
func TestInvalidHigherTCKeepsValidHeld(t *testing.T) {
	for _, p1 := range []bool{true, false} {
		setup := newTestSetup(t, 4)
		_, probe, _ := tcvNode(t, setup, p1)
		valid := tcvSign(t, setup, tcvTCView, probe.timeoutSigningMessage(tcvTCView), []int{0, 1, 2}, nil)
		forge := func(view ViewNumber) *TimeoutCertificate {
			tc := tcvSign(t, setup, view, probe.timeoutSigningMessage(view), []int{0, 1, 2}, nil)
			tc.AggregateSignature = valid.AggregateSignature
			return tc
		}
		higher, lower := forge(tcvTCView+1), forge(tcvTCView-2)
		for carrier, msg := range tcvCarriers(setup, probe, valid) {
			t.Run(carrier, func(t *testing.T) {
				base, e, out := tcvNode(t, setup, p1)
				deliver := func(tc *TimeoutCertificate) {
					m := tcvCarriers(setup, e, tc)[carrier]
					_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: m})
				}
				_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: msg})
				failed := func() int {
					e.mu.Lock()
					defer e.mu.Unlock()
					if e.certCache == nil || e.certCache.failed == nil {
						return -1
					}
					return e.certCache.failed.len()
				}
				f0 := failed()
				if f0 < 0 {
					t.Fatal("no failed-aggregate memo")
				}
				deliver(lower)
				if f := failed(); f != f0 {
					t.Fatalf("a TC below the held one was verified: failed memo %d -> %d", f0, f)
				}
				deliver(higher)
				if f := failed(); f != f0+1 {
					t.Fatalf("the higher TC was not verified: failed memo %d -> %d", f0, f)
				}
				drainOutputs(out)
				tcvCheck(t, base, e, out, p1, tcvTCView)
			})
		}
	}
}

func tcvView(tc *TimeoutCertificate) ViewNumber {
	if tc == nil {
		return 0
	}
	return tc.View
}
