// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A forged non-advancing TC piggybacked on a carrier that is itself
// invalid, or arriving while a real TC is held, or journalled by the pin
// binary (which records it unverified), changes nothing: not the highest
// TC, not the view report, not E of the V14-1 start rule.

package hotstuff

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// forgedTC is a TC for view with a well-formed but wrong aggregate (a real
// signature by key 1 over an unrelated message) and a genesis high QC.
func forgedTC(setup *testSetup, view ViewNumber) *TimeoutCertificate {
	return &TimeoutCertificate{
		View:               view,
		AggregateSignature: setup.keys[1].Sign([]byte("not a timeout")).Marshal(),
		Signers:            []bool{true, true, true, false},
		HighQC:             GenesisQC(),
	}
}

// pinRecordBase is a store holding the v1.3 pin journal record (E 8 < S 9),
// its view raised to view when non-zero.
func pinRecordBase(t *testing.T, setup *testSetup, view ViewNumber) *Service {
	t.Helper()
	raw, err := os.ReadFile("testdata/v13_pin_journal_record.hex")
	if err != nil {
		t.Fatal(err)
	}
	pin, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	base, _ := newTestServiceWithDB(t, setup)
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error {
		return tx.Put(modules.HotStuffState, hotstuffStateKey, pin)
	}); err != nil {
		t.Fatal(err)
	}
	if view != 0 {
		st := am43Load(t, base)
		st.View = view
		if err := base.db.Update(context.Background(), func(tx kv.RwTx) error { return SaveConsensusState(tx, st) }); err != nil {
			t.Fatal(err)
		}
	}
	return base
}

func pinRecordStart(t *testing.T, setup *testSetup, base *Service) (*ConsensusEngine, chan EngineOutput) {
	t.Helper()
	return tcrStart(t, setup, base, true)
}

// Carriers that are themselves invalid (bad signature, non-member sender,
// far-future view, no signature) carrying a forged TC below the view: the
// TC is not recorded.
func TestInvalidCarrierForgedTCNotRecorded(t *testing.T) {
	bad := func(s *testSetup) []byte { return s.keys[2].Sign([]byte("garbage")).Marshal() }
	carriers := []struct {
		name string
		typ  ConsensusMsgType
		mk   func(s *testSetup, tc *TimeoutCertificate) interface{}
	}{
		{"vote-badsig", MsgVote, func(s *testSetup, tc *TimeoutCertificate) interface{} {
			return &Vote{View: 9, BlockHash: types.Hash{1}, Voter: 3, Signature: bad(s), HighTC: tc}
		}},
		{"vote-nonmember", MsgVote, func(s *testSetup, tc *TimeoutCertificate) interface{} {
			return &Vote{View: 9, BlockHash: types.Hash{1}, Voter: 99, Signature: []byte{1, 2, 3}, HighTC: tc}
		}},
		{"commitvote-badsig-farfuture", MsgCommitVote, func(s *testSetup, tc *TimeoutCertificate) interface{} {
			return &CommitVote{View: 1 << 40, BlockHash: types.Hash{1}, Voter: 2, Signature: bad(s), HighTC: tc}
		}},
		{"timeout-nonmember-nosig", MsgTimeout, func(s *testSetup, tc *TimeoutCertificate) interface{} {
			return &TimeoutMessage{View: 9, HighQC: GenesisQC(), Sender: 77, HighTC: tc}
		}},
	}
	for _, c := range carriers {
		t.Run(c.name, func(t *testing.T) {
			setup := detTestSetup(t, 4)
			e, _ := pinRecordStart(t, setup, pinRecordBase(t, setup, 0))
			tc := forgedTC(setup, 8)
			e.mu.Lock()
			verr := e.verifySyncInfoTC(tc)
			e.mu.Unlock()
			if verr == nil {
				t.Fatal("forged TC verifies")
			}
			_ = p1Deliver(e, c.typ, c.mk(setup, tc))
			e.mu.Lock()
			held := e.roundState.HighestTC()
			e.mu.Unlock()
			if held != nil {
				t.Fatalf("forged TC(%d) recorded via %s", held.View, c.name)
			}
		})
	}
}

// Tenure 8: a member that entered view 48 by TC(40) reports TC(40), enter
// 48. A forged TC(45) (non-advancing) on a bad-signature vote leaves the
// held TC and the view report as they were.
func TestForgedHigherTCKeepsHeldTCAndReport(t *testing.T) {
	f := loadV14Fixture(t)
	h39 := v14Keccak("n42-v14-vector-block-39")
	lock := f.voteQC(39, h39, h39, 0, 1, 3)
	tc40 := f.timeoutCert(40, lock, 0, 2, 3)
	e := f.v14T8Engine(t, 1, 48, lock, &tc40)
	report := func() *VerifiedViewReport {
		t.Helper()
		nonce := types.Hash{0x77}
		body, err := e.BuildViewReport(nonce)
		if err != nil {
			t.Fatalf("report refused: %v", err)
		}
		rep, err := VerifyViewReport(body, nonce, 0, f.id, f.vs, v14T8Rule)
		if err != nil {
			t.Fatalf("report does not verify: %v", err)
		}
		return rep
	}
	before := report()
	if before.Kind != ViewReportKindTC || before.CertView != 40 || before.Enter != 48 {
		t.Fatalf("fixture: report kind %d cert %d enter %d, want TC(40) enter 48", before.Kind, before.CertView, before.Enter)
	}

	forged := f.timeoutCert(45, GenesisQC(), 0, 2, 3)
	forged.AggregateSignature = f.aggregate([]byte("not a timeout"), 0, 2, 3)
	v := &Vote{View: 48, BlockHash: types.Hash{1}, Voter: 2, Signature: f.aggregate([]byte("x"), 2), HighTC: &forged}
	_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgVote, Payload: v}})

	e.mu.Lock()
	held, view := e.roundState.HighestTC(), e.roundState.CurrentView()
	e.mu.Unlock()
	if held == nil || held.View != 40 || view != 48 {
		t.Fatalf("after the forged TC: held %v view %d, want TC(40) view 48", held, view)
	}
	after := report()
	if after.Kind != before.Kind || after.CertView != before.CertView || after.Enter != before.Enter || after.VM != before.VM {
		t.Fatalf("view report changed: kind %d cert %d enter %d vm %d, was kind %d cert %d enter %d vm %d",
			after.Kind, after.CertView, after.Enter, after.VM, before.Kind, before.CertView, before.Enter, before.VM)
	}
}

// The pin record (E 8 < S 9) withholds view reports. A forged TC(11) that
// would lift E to S, planted at runtime by a bad-signature vote or found
// journalled as EntryTC (as the pin writes it), does not lift it: after a
// real restart E is what the verified certificates give, the node still
// withholds, and the restart matches a clean one.
func TestRestartForgedTCKeepsWithhold(t *testing.T) {
	type outcome struct {
		enter, signed   ViewNumber
		entryTC         bool
		withheld        bool
		reportWithheld  bool
		view, timeoutAt ViewNumber
	}
	run := func(t *testing.T, plant string) outcome {
		setup := detTestSetup(t, 4)
		base := pinRecordBase(t, setup, 12)
		e, out := pinRecordStart(t, setup, base)
		if !e.ViewReportsWithheld() {
			t.Fatal("fixture: the pin record does not withhold")
		}
		switch plant {
		case "runtime":
			v := &Vote{View: 9, BlockHash: types.Hash{1}, Voter: 3,
				Signature: setup.keys[2].Sign([]byte("x")).Marshal(), HighTC: forgedTC(setup, 11)}
			_ = p1Deliver(e, MsgVote, v)
			e.mu.Lock()
			held := e.roundState.HighestTC()
			e.mu.Unlock()
			if held != nil {
				t.Fatalf("forged TC(%d) recorded", held.View)
			}
		case "journal":
			st := am43Load(t, base)
			st.EntryTC = forgedTC(setup, 11)
			tcrSave(t, base, st)
			if JournalEnter(st, e.EnterRule()) < JournalSigned(st) {
				t.Fatal("fixture: the planted EntryTC does not lift E to S")
			}
		}
		// A journal write: re-send the Timeout of the current view.
		e.mu.Lock()
		err := e.sendTimeout(12, "test")
		e.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range drainOutputs(out) {
			if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgTimeout {
				if tm := o.Message.Payload.(*TimeoutMessage); tm.HighTC != nil {
					t.Fatalf("Timeout(%d) carries HighTC(%d)", tm.View, tm.HighTC.View)
				}
			}
		}

		// Real restart on the same store.
		e2, _ := pinRecordStart(t, setup, base)
		st := am43Load(t, base)
		_, berr := e2.BuildViewReport(types.Hash{0x42})
		e2.mu.Lock()
		o := outcome{
			enter: JournalEnter(st, e2.enterRuleLocked()), signed: JournalSigned(st),
			entryTC: st.EntryTC != nil, view: e2.roundState.CurrentView(),
			timeoutAt: e2.roundState.HighestTimeoutView(),
		}
		e2.mu.Unlock()
		o.withheld = e2.ViewReportsWithheld()
		o.reportWithheld = errors.Is(berr, ErrViewReportWithheld)
		return o
	}
	clean := run(t, "")
	if !clean.withheld || !clean.reportWithheld || clean.enter >= clean.signed || clean.entryTC {
		t.Fatalf("clean restart: %+v, want withheld with E < S and no EntryTC", clean)
	}
	for _, plant := range []string{"runtime", "journal"} {
		t.Run(plant, func(t *testing.T) {
			if got := run(t, plant); got != clean {
				t.Fatalf("restart after a %s forged TC: %+v, clean restart %+v", plant, got, clean)
			}
		})
	}
}
