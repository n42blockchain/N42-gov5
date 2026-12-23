// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-1 JC amendment on the engine: the weak-sync join journals its join
// certificate with the view entry, before the Timeout(w) record and before
// the Timeout is sent; a restart recovers the JC and reports it; a
// journal-less node times out only the view it is in, always holding a
// QC, TC or JC of view >= w - 1.

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

// jcJournalRec is one journal write as the JC tests see it.
type jcJournalRec struct {
	view, timeoutView ViewNumber
	enter             ViewNumber // maximal enter() of the QC, TC and JC in the record
	jc                *JoinCertificate
	outputs           int // engine outputs emitted before the write
}

// jcRecorder wraps a journal and records every write with the number of
// engine outputs already emitted (the output channel is drained only after
// the action under test).
type jcRecorder struct {
	inner VoteJournal
	out   chan EngineOutput
	rule  EnterRule // the engine's view-entry rule (zero: tenure 1)
	recs  []jcJournalRec
}

func (r *jcRecorder) JournalVote(st *ConsensusState) error {
	enter := r.rule.Enter(ViewReportKindQCVote, max(st.LockedQC.View, st.LastCommittedQC.View))
	if st.EntryTC != nil {
		enter = max(enter, r.rule.Enter(ViewReportKindTC, st.EntryTC.View))
	}
	if st.EntryJC != nil {
		enter = max(enter, r.rule.Enter(ViewReportKindJC, st.EntryJC.View()))
	}
	r.recs = append(r.recs, jcJournalRec{
		view: st.View, timeoutView: st.HighestTimeoutView, enter: enter,
		jc: st.EntryJC.Clone(), outputs: len(r.out),
	})
	return r.inner.JournalVote(st)
}

// p1FutureTimeout is a signed profile-1 Timeout(view) from sender.
func p1FutureTimeout(setup *testSetup, sender int, view ViewNumber) *TimeoutMessage {
	return &TimeoutMessage{
		View: view, HighQC: GenesisQC(), Sender: ValidatorIndex(sender),
		Signature: setup.keys[sender].Sign(H2V4TimeoutSigningMessage(p1TestIdentity, view)).Marshal(),
	}
}

// jcJournalLessNode is validator 0 started without a journal (AM43
// abstention) on a kv-backed journal, profile 1, with a recorder.
func jcJournalLessNode(t *testing.T, setup *testSetup, base *Service) (*Service, *ConsensusEngine, chan EngineOutput, *jcRecorder) {
	t.Helper()
	s, e, out := e7aService(t, setup, base)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	rec := &jcRecorder{inner: s, out: out}
	e.SetVoteJournal(rec)
	return s, e, out, rec
}

// checkSignedTimeouts checks every Timeout(w) this node broadcast in outs:
// a journal write before it holds the Timeout(w) record and a QC, TC or JC
// with enter(cert) >= w (the tenure amendment's invariant). It returns the
// views timed out, in order.
func checkSignedTimeouts(t *testing.T, outs []EngineOutput, rec *jcRecorder, firstOutput int) []ViewNumber {
	t.Helper()
	var views []ViewNumber
	for i, o := range outs {
		if o.Type != OutputBroadcast || o.Message == nil || o.Message.Type != MsgTimeout {
			continue
		}
		tm := o.Message.Payload.(*TimeoutMessage)
		if tm.Sender != 0 {
			continue
		}
		w := tm.View
		views = append(views, w)
		durable := false
		for _, r := range rec.recs {
			if r.outputs <= firstOutput+i && r.view >= w && r.timeoutView >= w && r.enter >= w {
				durable = true
				break
			}
		}
		if !durable {
			t.Errorf("Timeout(%d) sent with no journal record before it holding a certificate with enter() >= %d: %+v", w, w, rec.recs)
		}
	}
	return views
}

// TestJCWeakJoinJournalsJCBeforeTimeout: f + 1 = 2 verified future Timeouts
// at views 5 and 7 make node 0 join view 5 (the (f+1)-th highest). Its JC
// {(1,5),(3,7)} of view 4 is in the view-entry record and in every
// Timeout(5) record, all written before Timeout(5) is sent, and V14-1
// reports it (kind 4, view 4, v_m 5).
func TestJCWeakJoinJournalsJCBeforeTimeout(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	_, e, out, rec := jcJournalLessNode(t, setup, base)
	if _, pending := e.VoteFloor(); !pending {
		t.Fatal("journal-less start does not abstain")
	}

	for _, tm := range []*TimeoutMessage{p1FutureTimeout(setup, 1, 5), p1FutureTimeout(setup, 3, 7)} {
		if err := p1Deliver(e, MsgTimeout, tm); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.CurrentView(); got != 5 {
		t.Fatalf("view %d after the weak-sync join, want 5", got)
	}
	outs := drainOutputs(out)
	if views := checkSignedTimeouts(t, outs, rec, 0); fmt.Sprint(views) != "[5]" {
		t.Fatalf("timed out %v, want [5]", views)
	}
	entry := -1
	for i, r := range rec.recs {
		if r.view >= 5 {
			entry = i
			break
		}
	}
	if entry < 0 || rec.recs[entry].jc == nil || rec.recs[entry].jc.View() != 4 {
		t.Fatalf("view-entry record %d does not carry the JC of view 4: %+v", entry, rec.recs)
	}
	for i, r := range rec.recs {
		if r.timeoutView >= 5 && (i < entry || r.jc == nil || r.jc.View() < 4) {
			t.Fatalf("Timeout(5) record %d before the JC record %d or without it: %+v", i, entry, rec.recs)
		}
	}
	jc := rec.recs[entry].jc
	if fmt.Sprint(jc.Entries) != "[{1 5} {3 7}]" {
		t.Fatalf("JC entries %v, want the top f+1 senders", jc.Entries)
	}
	b, err := EncodeJC(jc)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := DecodeJC(b, 4)
	if err != nil || VerifyJC(p1TestIdentity, setup.vs, dec) != nil {
		t.Fatalf("journalled JC does not verify: %v", err)
	}

	// The responder reports it, once the operator has said what the key signed:
	// an abstaining member answers nobody.
	nonce := types.Hash{0x4a}
	if _, err := e.BuildViewReport(nonce); !errors.Is(err, ErrViewReportWithheld) {
		t.Fatalf("an abstaining member answered a view request: %v", err)
	}
	e.SetOperatorVoteFloor(5)
	body, err := e.BuildViewReport(nonce)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := VerifyViewReport(body, nonce, 1, p1TestIdentity, setup.vs, EnterRule{})
	if err != nil || rep.Kind != ViewReportKindJC || rep.CertView != 4 || rep.VM != 5 || rep.JC == nil {
		t.Fatalf("report: %+v err %v, want kind 4 view 4 v_m 5", rep, err)
	}
	// A received JC is used for W0 only: adopting it moves nothing.
	before := e.CurrentView()
	if err := e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindJC, CertView: 40, JC: jc}); err != nil || e.CurrentView() != before {
		t.Fatalf("adopting a JC moved the view %d -> %d (%v)", before, e.CurrentView(), err)
	}
}

// TestJCRestartAfterWeakJoinRecoversJC: after the weak join to view 5 the
// node restarts on its journal. The JC comes back from the journal, the
// node is in view 5 timed out, and V14-1 still reports the JC.
func TestJCRestartAfterWeakJoinRecoversJC(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	_, e, _, _ := jcJournalLessNode(t, setup, base)
	for _, tm := range []*TimeoutMessage{p1FutureTimeout(setup, 1, 5), p1FutureTimeout(setup, 3, 7)} {
		if err := p1Deliver(e, MsgTimeout, tm); err != nil {
			t.Fatal(err)
		}
	}
	if st := am43Load(t, base); st.EntryJC == nil || st.EntryJC.View() != 4 {
		t.Fatalf("journal entry JC %+v, want view 4", st.EntryJC)
	}

	// Restart on the same journal.
	_, e2, out2, rec2 := jcJournalLessNode(t, setup, base)
	if e2.CurrentView() != 5 || !e2.roundState.TimedOutInView(5) {
		t.Fatalf("restart: view %d timed out %v, want view 5 timed out", e2.CurrentView(), e2.roundState.TimedOutInView(5))
	}
	e2.mu.Lock()
	held := e2.joinCert.Clone()
	e2.mu.Unlock()
	if held == nil || held.View() != 4 {
		t.Fatalf("restart holds JC %+v, want view 4", held)
	}
	nonce := types.Hash{0x4b}
	if _, err := e2.BuildViewReport(nonce); !errors.Is(err, ErrViewReportWithheld) {
		t.Fatalf("an abstaining member answered a view request after a restart: %v", err)
	}
	e2.SetOperatorVoteFloor(5)
	body, err := e2.BuildViewReport(nonce)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := VerifyViewReport(body, nonce, 2, p1TestIdentity, setup.vs, EnterRule{})
	if err != nil || rep.Kind != ViewReportKindJC || rep.CertView != 4 || rep.VM != 5 {
		t.Fatalf("report after restart: %+v err %v, want kind 4 view 4 v_m 5", rep, err)
	}
	// Its re-broadcast Timeout(5) still rests on the journalled JC (the
	// record it restarted from counts as written before it).
	st := am43Load(t, base)
	rec2.recs = append([]jcJournalRec{{view: st.View, timeoutView: st.HighestTimeoutView, enter: st.EntryJC.View() + 1, jc: st.EntryJC}}, rec2.recs...)
	if err := e2.OnCaughtUp(); err != nil {
		t.Fatal(err)
	}
	if views := checkSignedTimeouts(t, drainOutputs(out2), rec2, 0); fmt.Sprint(views) != "[5]" {
		t.Fatalf("after restart timed out %v, want [5]", views)
	}
}

// TestJCJournalLessNodeTimesOutOnlyItsView (AM43 rule-3 erratum): a
// journal-less node in view 1 sees one Timeout for view 9 (f of them): it
// signs no Timeout for view 9 and times out view 1 only. With f + 1 it
// (views 9 and 11) it joins view 9 by the weak-sync join and then times
// out 9, holding the JC of view 8. Every Timeout it sends is for the view it is in and rests on
// a journalled certificate >= w - 1.
func TestJCJournalLessNodeTimesOutOnlyItsView(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	_, e, out, rec := jcJournalLessNode(t, setup, base)
	start := e.CurrentView()
	if err := p1Deliver(e, MsgTimeout, p1FutureTimeout(setup, 1, 9)); err != nil {
		t.Fatal(err)
	}
	if err := e.OnCaughtUp(); err != nil {
		t.Fatal(err)
	}
	if e.CurrentView() != start {
		t.Fatalf("one future Timeout moved the node %d -> %d", start, e.CurrentView())
	}
	outs := drainOutputs(out)
	if views := checkSignedTimeouts(t, outs, rec, 0); fmt.Sprint(views) != fmt.Sprint([]ViewNumber{start}) {
		t.Fatalf("journal-less node timed out %v, want only its view %d", views, start)
	}
	if err := p1Deliver(e, MsgTimeout, p1FutureTimeout(setup, 2, 11)); err != nil {
		t.Fatal(err)
	}
	if e.CurrentView() != 9 {
		t.Fatalf("f+1 future Timeouts: view %d, want 9", e.CurrentView())
	}
	if views := checkSignedTimeouts(t, drainOutputs(out), rec, len(outs)); fmt.Sprint(views) != "[9]" {
		t.Fatalf("after the join timed out %v, want [9]", views)
	}
	if _, pending := e.VoteFloor(); !pending {
		t.Fatal("the join ended the abstention")
	}
}

// TestJCEntryCertificatesPersist: the entry TC and JC round-trip through
// the journal record, a later write with lower ones does not lower them,
// a record without them loads none, and bytes after them are refused.
func TestJCEntryCertificatesPersist(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	tc := p1TC(t, setup, 6, GenesisQC())
	mkJC := func(a, b ViewNumber) *JoinCertificate {
		jc, err := FormJC([]*TimeoutMessage{p1FutureTimeout(setup, 1, a), p1FutureTimeout(setup, 3, b)})
		if err != nil {
			t.Fatal(err)
		}
		return jc
	}
	save := func(st *ConsensusState) {
		t.Helper()
		if err := base.db.Update(context.Background(), func(tx kv.RwTx) error { return SaveConsensusState(tx, st) }); err != nil {
			t.Fatal(err)
		}
	}
	plain := &ConsensusState{View: 3, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()}
	save(plain)
	if st := am43Load(t, base); st.EntryTC != nil || st.EntryJC != nil {
		t.Fatalf("record without entry certificates loads %+v / %+v", st.EntryTC, st.EntryJC)
	}
	full := *plain
	full.View, full.EntryTC, full.EntryJC = 9, &tc, mkJC(9, 12)
	save(&full)
	st := am43Load(t, base)
	if st.EntryTC == nil || st.EntryTC.View != 6 || st.EntryJC == nil || st.EntryJC.View() != 8 ||
		fmt.Sprint(st.EntryJC.Entries) != "[{1 9} {3 12}]" {
		t.Fatalf("round trip: tc %+v jc %+v", st.EntryTC, st.EntryJC)
	}
	low := *plain
	low.View, low.EntryJC = 9, mkJC(4, 5)
	save(&low)
	if st := am43Load(t, base); st.EntryTC == nil || st.EntryTC.View != 6 || st.EntryJC.View() != 8 {
		t.Fatalf("a lower write lowered the entry certificates: tc %+v jc %v", st.EntryTC, st.EntryJC.View())
	}
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error {
		v, err := tx.GetOne(modules.HotStuffState, hotstuffStateKey)
		if err != nil {
			return err
		}
		// An empty entry_qc, an empty seal reservation, an empty AM50
		// marks slot, an empty undecided_commit, an empty least floor, then one byte of a later
		// version's field.
		return tx.Put(modules.HotStuffState, hotstuffStateKey, append(append([]byte(nil), v...), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x5a))
	}); err != nil {
		t.Fatal(err)
	}
	// A byte after the entry section is a later version's field: ignored,
	// the entry certificates still load (TestJournalForwardCompatTrailingBytes).
	if st := am43Load(t, base); st.EntryTC == nil || st.EntryTC.View != 6 || st.EntryJC == nil || st.EntryJC.View() != 8 || st.EntryQC != nil {
		t.Fatalf("a byte after the entry section: tc %+v jc %+v qc %+v", st.EntryTC, st.EntryJC, st.EntryQC)
	}
}

// TestTenure8TCEntryJournalsEnterAtLeastW: at tenure 8 (rotation from view
// 0) node 0, in view 9 by QC(8), collects Timeout(9) from 1, 2 and 3, forms
// TC(9) and enters VAT(9) = 16, not 10. Its view-entry record holds TC(9)
// (enter 16) and every Timeout it sends, Timeout(9) and Timeout(16), rests
// on a journalled certificate with enter() >= w; the lock QC(8) alone
// (enter 9) would not cover 16. V14-1 then reports TC(9), v_m 16.
func TestTenure8TCEntryJournalsEnterAtLeastW(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out := newP1Engine(t, setup, 0)
	e.mu.Lock()
	e.leaderTenure = 8
	e.mu.Unlock()
	e.SetRotateOnTimeout(true, 0)
	rule := e.EnterRule()
	if rule.VAT(9) != 16 {
		t.Fatalf("VAT(9) = %d at tenure 8, want 16", rule.VAT(9))
	}
	qc8 := p1VoteQC(t, setup, p1TestIdentity, 8, types.Hash{0x08})
	e.RestoreState(9, qc8, GenesisQC(), 0)
	rec := &jcRecorder{inner: &dbVoteJournal{db: memdb.NewTestDB(t)}, out: out, rule: rule}
	e.SetVoteJournal(rec)

	for _, sender := range []int{1, 2, 3} {
		if err := p1Deliver(e, MsgTimeout, p1FutureTimeout(setup, sender, 9)); err != nil {
			t.Fatal(err)
		}
	}
	if e.CurrentView() != 16 {
		t.Fatalf("view %d after TC(9), want VAT(9) = 16", e.CurrentView())
	}
	if err := e.OnCaughtUp(); err != nil {
		t.Fatal(err)
	}
	views := checkSignedTimeouts(t, drainOutputs(out), rec, 0)
	if fmt.Sprint(views) != "[9 16]" {
		t.Fatalf("timed out %v, want [9 16]", views)
	}
	for _, r := range rec.recs {
		if r.view >= 16 && r.enter < 16 {
			t.Fatalf("record in view %d holds enter %d < 16: %+v", r.view, r.enter, rec.recs)
		}
	}
	nonce := types.Hash{0x16}
	body, err := e.BuildViewReport(nonce)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := VerifyViewReport(body, nonce, 1, p1TestIdentity, setup.vs, rule)
	if err != nil || rep.Kind != ViewReportKindTC || rep.CertView != 9 || rep.Enter != 16 || rep.VM != 16 {
		t.Fatalf("report %+v err %v, want TC(9) enter 16 v_m 16", rep, err)
	}
}

// TestTenure8TCSlotSurvivesHigherViewQC pins the per-kind journal slots
// against enter() order: at tenure 8 a node holds TC(40) (enter
// VAT(40) = 48) and then adopts QC(41), a higher view with the lower enter
// 42. The journal keeps the TC slot, even against a record whose lock is
// QC(41) and which carries no TC, and V14-1 still reports TC(40) with
// v_m = min(view, 48). Both hold again after a restart (recoverState into a
// fresh engine on the same journal).
func TestTenure8TCSlotSurvivesHigherViewQC(t *testing.T) {
	setup := newTestSetup(t, 4)
	id := p1TestIdentity
	base, _ := newTestServiceWithDB(t, setup)
	node := func() (*Service, *ConsensusEngine) {
		s, e, _ := e7aService(t, setup, base)
		e.EnableH2V4(id)
		e.SetProfile1(setup.vs)
		e.mu.Lock()
		e.leaderTenure = 8
		e.mu.Unlock()
		e.SetRotateOnTimeout(true, 0)
		if err := s.SetOperatorVoteFloor(0); err != nil { // a member that abstains reports nothing
			t.Fatal(err)
		}
		if err := s.recoverState(); err != nil {
			t.Fatal(err)
		}
		return s, e
	}
	report := func(e *ConsensusEngine, when string) {
		t.Helper()
		nonce := types.Hash{0x48}
		body, err := e.BuildViewReport(nonce)
		if err != nil {
			t.Fatal(err)
		}
		rep, err := VerifyViewReport(body, nonce, 1, id, setup.vs, e.EnterRule())
		if err != nil || rep.Kind != ViewReportKindTC || rep.CertView != 40 || rep.Enter != 48 ||
			rep.VM != min(uint64(e.CurrentView()), 48) {
			t.Fatalf("%s: report %+v err %v, want TC(40) enter 48 v_m min(view, 48)", when, rep, err)
		}
	}
	journalTC := func(when string) {
		t.Helper()
		if st := am43Load(t, base); st.EntryTC == nil || st.EntryTC.View != 40 {
			t.Fatalf("%s: journal entry TC %+v, want TC(40)", when, st.EntryTC)
		}
	}

	_, e := node()
	qc39 := p1VoteQC(t, setup, id, 39, types.Hash{0x39})
	qc41 := p1VoteQC(t, setup, id, 41, types.Hash{0x41})
	tc40 := p1TC(t, setup, 40, qc39)
	if r := e.EnterRule(); r.Enter(ViewReportKindTC, 40) != 48 || r.Enter(ViewReportKindQCVote, 41) != 42 {
		t.Fatalf("enter: TC(40) %d, QC(41) %d", r.Enter(ViewReportKindTC, 40), r.Enter(ViewReportKindQCVote, 41))
	}
	e.RestoreState(48, qc39, GenesisQC(), 0)
	e.RestoreEntryCertificates(&tc40, nil)
	e.mu.Lock()
	err := e.voteJournal.JournalVote(e.snapshotState())
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	journalTC("after the TC entry")

	// Adopt the later QC(41): higher view, lower enter.
	if err := e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCVote, CertView: 41, QC: &qc41}); err != nil {
		t.Fatal(err)
	}
	if e.roundState.LockedQC().View != 41 {
		t.Fatalf("lock %d after adopting QC(41)", e.roundState.LockedQC().View)
	}
	e.mu.Lock()
	err = e.voteJournal.JournalVote(e.snapshotState())
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	// A writer whose record has the lock QC(41) and no TC (a stale or
	// TC-less snapshot) must not displace the TC slot.
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error {
		return SaveConsensusState(tx, &ConsensusState{View: 48, LockedQC: qc41, LastCommittedQC: GenesisQC()})
	}); err != nil {
		t.Fatal(err)
	}
	journalTC("after QC(41)")
	if st := am43Load(t, base); st.LockedQC.View != 41 {
		t.Fatalf("journal lock %d, want 41", st.LockedQC.View)
	}
	report(e, "before restart")

	// Restart on the same journal.
	_, e2 := node()
	if e2.CurrentView() != 48 || e2.roundState.LockedQC().View != 41 {
		t.Fatalf("restart: view %d lock %d, want 48 / 41", e2.CurrentView(), e2.roundState.LockedQC().View)
	}
	if tc := e2.roundState.HighestTC(); tc == nil || tc.View != 40 {
		t.Fatalf("restart: highest TC %+v, want TC(40)", tc)
	}
	journalTC("after restart")
	// Ruling 52: block 39 is not here, so the TC is neither sent nor reported
	// before it is.
	if _, err := e2.BuildViewReport(types.Hash{1}); !errors.Is(err, ErrViewReportWithheld) {
		t.Fatalf("view report without block 39: %v", err)
	}
	e2.MarkImportedOnRecovery(qc39.BlockHash, types.Hash{})
	report(e2, "after restart")
}
