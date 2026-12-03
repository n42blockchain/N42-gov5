// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-1 start rule: E = max enter() over the journalled certificates, S =
// the highest view the vote record says was signed. E < S with a journal
// (the first upgrade from v1.3) keeps signing by the vote record but
// withholds view reports until a certificate with enter() >= S is held.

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

// TestStartRuleFirstUpgradeFromPinRecord: the record the pin 9d2c521a
// wrote (view 9, lock QC(7), committed QC(6), Timeout(9) signed) has
// E = 8 < S = 9. The v1.4 node does not abstain, re-sends Timeout(9),
// refuses view requests, and answers again once TC(9) enters view 10
// (enter 10 >= 9).
func TestStartRuleFirstUpgradeFromPinRecord(t *testing.T) {
	raw, err := os.ReadFile("testdata/v13_pin_journal_record.hex")
	if err != nil {
		t.Fatal(err)
	}
	pin, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	setup := detTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error {
		return tx.Put(modules.HotStuffState, hotstuffStateKey, pin)
	}); err != nil {
		t.Fatal(err)
	}
	st := am43Load(t, base)
	s, e, out := e7aService(t, setup, base)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	rule := e.EnterRule()
	if E, S := JournalEnter(st, rule), JournalSigned(st); E != 8 || S != 9 {
		t.Fatalf("pin record E %d S %d, want 8 < 9", E, S)
	}
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if floor, pending := e.VoteFloor(); pending || floor != 4 {
		t.Fatalf("E < S with a journal abstains: floor %d pending %v", floor, pending)
	}
	if !e.ViewReportsWithheld() {
		t.Fatal("E < S start does not withhold view reports")
	}
	if _, err := e.BuildViewReport(types.Hash{0x09}); !errors.Is(err, ErrViewReportWithheld) {
		t.Fatalf("view request answered at E < S: %v", err)
	}
	if body, ok := NewViewReportServer(e, 0, nil).Serve(types.Hash{0x0a}, "peer"); ok || body != nil {
		t.Fatal("the server answered a view request at E < S")
	}

	// It keeps signing by its vote record: Timeout(9) re-sent.
	e.mu.Lock()
	err = e.sendTimeout(9, "test")
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	resent := false
	for _, o := range drainOutputs(out) {
		if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgTimeout {
			resent = resent || o.Message.Payload.(*TimeoutMessage).View == 9
		}
	}
	if !resent {
		t.Fatal("Timeout(9) not re-sent")
	}

	// Next entry: TC(9) from 1, 2, 3 enters view 10, enter 10 >= S = 9.
	for _, sender := range []int{1, 2, 3} {
		if err := p1Deliver(e, MsgTimeout, p1FutureTimeout(setup, sender, 9)); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.CurrentView(); got != 10 {
		t.Fatalf("view %d after TC(9), want 10", got)
	}
	nonce := types.Hash{0x10}
	body, err := e.BuildViewReport(nonce)
	if err != nil {
		t.Fatalf("no view report after entering view 10 by TC(9): %v", err)
	}
	rep, err := VerifyViewReport(body, nonce, 1, p1TestIdentity, setup.vs, rule)
	if err != nil || rep.Kind != ViewReportKindTC || rep.CertView != 9 || rep.Enter != 10 {
		t.Fatalf("report %+v err %v, want TC(9) enter 10", rep, err)
	}
	if e.ViewReportsWithheld() {
		t.Fatal("still withholding at E >= S")
	}
}

// TestStartRuleConsistentRecordAnswers: a record with E >= S (here the
// downgrade test's state plus a TC(8) entry, E = 9 = S) answers at once.
func TestStartRuleConsistentRecordAnswers(t *testing.T) {
	setup := detTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	st := downgradeState(t, setup)
	tc := p1TC(t, setup, 8, st.LockedQC)
	st.EntryTC = &tc
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error { return SaveConsensusState(tx, st) }); err != nil {
		t.Fatal(err)
	}
	s, e, _ := e7aService(t, setup, base)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if e.ViewReportsWithheld() {
		t.Fatal("E >= S start withholds view reports")
	}
	if _, err := e.BuildViewReport(types.Hash{0x08}); err != nil {
		t.Fatalf("consistent start refuses a view request: %v", err)
	}
}
