// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM48 1.2 / 1.3 (FINAL, 2026-12-09): the V-AM48 adoption rows of section 6
// that belong to step 2 of section 10, and the invariant L.view <= V after
// every adoption path. Views are abstract, as in the shared rows; each row
// runs on a profile-1 engine with a vote journal.

package hotstuff

import (
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// aaJournal records every write and, for each, whether OutputViewChanged
// for the written view was already out (it drains the engine's outputs
// into seen). failAbove > 0 fails every write whose view is above it: the
// entry write of an adoption.
type aaJournal struct {
	out       chan EngineOutput
	seen      []EngineOutput
	failAbove ViewNumber
	failed    []ViewNumber // views of the refused writes
	records   []ConsensusState
	early     map[ViewNumber]bool // entry record written after ViewChanged(view)
}

func (j *aaJournal) drain() { j.seen = append(j.seen, drainOutputs(j.out)...) }

func (j *aaJournal) JournalVote(st *ConsensusState) error {
	j.drain()
	if j.failAbove > 0 && st.View > j.failAbove {
		j.failed = append(j.failed, st.View)
		return errors.New("entry write failed")
	}
	for _, o := range j.seen {
		if o.Type == OutputViewChanged && o.View == st.View {
			j.early[st.View] = true
		}
	}
	j.records = append(j.records, *st)
	return nil
}

// aaEnv is profile-1 member idx in view v (n = 4, f = 1) with c = 3.
type aaEnv struct {
	t     *testing.T
	setup *testSetup
	e     *ConsensusEngine
	j     *aaJournal
}

func aaNew(t *testing.T, idx int, v ViewNumber, tenure uint64) *aaEnv {
	t.Helper()
	setup := newTestSetup(t, 4)
	e, out := newP1Engine(t, setup, idx)
	if tenure > 1 {
		e.mu.Lock()
		e.leaderTenure = tenure
		e.mu.Unlock()
		e.SetRotateOnTimeout(true, 0)
	}
	j := &aaJournal{out: out, early: map[ViewNumber]bool{}}
	e.SetVoteJournal(j)
	e.mu.Lock()
	err := e.advanceToView(v)
	e.roundState.consecutiveTimeouts = 3
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	j.drain()
	j.seen, j.records = nil, nil
	return &aaEnv{t: t, setup: setup, e: e, j: j}
}

func aaHash(v ViewNumber) types.Hash { return types.Hash{0xA4, byte(v >> 8), byte(v)} }

func (a *aaEnv) prepareQC(v ViewNumber) QuorumCertificate {
	return p1VoteQC(a.t, a.setup, p1TestIdentity, v, aaHash(v))
}

func (a *aaEnv) commitQC(v ViewNumber) QuorumCertificate {
	return p1CommitQC(a.t, a.setup, p1TestIdentity, v, aaHash(v))
}

func (a *aaEnv) timeout(view ViewNumber, sender int, hqc QuorumCertificate) *TimeoutMessage {
	return am38Timeout(a.setup, a.e, view, sender, hqc)
}

func (a *aaEnv) leader(v ViewNumber) int { return int(a.e.LeaderForView(v, a.setup.vs)) }

// other is a member that is neither this node nor member not.
func (a *aaEnv) other(not int) int {
	for i := 0; i < 4; i++ {
		if ValidatorIndex(i) != a.e.myIndex && i != not {
			return i
		}
	}
	return -1
}

func (a *aaEnv) newView(tc TimeoutCertificate) *NewViewMsg {
	view := a.e.viewAfterTC(tc.View)
	l := a.leader(view)
	return &NewViewMsg{View: view, TimeoutCert: tc, Leader: ValidatorIndex(l),
		Signature: a.setup.keys[l].Sign(a.e.newViewSigningMessage(view)).Marshal()}
}

// timedOut notes the own Timeout of view v, without the message.
func (a *aaEnv) timedOut(v ViewNumber) {
	a.e.mu.Lock()
	defer a.e.mu.Unlock()
	a.e.timerEndedView = v
}

// aaState is what an adoption may change.
type aaState struct {
	View, Lock, Committed, EntryQC, HighTC ViewNumber
	C                                      uint32
	Phase                                  Phase
}

func (a *aaEnv) state() aaState {
	e := a.e
	e.mu.Lock()
	defer e.mu.Unlock()
	s := aaState{View: e.roundState.CurrentView(), Lock: e.roundState.LockedQC().View,
		Committed: e.roundState.LastCommittedQC().View, C: e.roundState.ConsecutiveTimeouts(), Phase: e.roundState.Phase()}
	if e.entryQC != nil {
		s.EntryQC = e.entryQC.View
	}
	if tc := e.roundState.HighestTC(); tc != nil {
		s.HighTC = tc.View
	}
	return s
}

// outs returns every output since the last call (the journal's drained
// ones included).
func (a *aaEnv) outs() []EngineOutput {
	a.j.drain()
	o := a.j.seen
	a.j.seen = nil
	return o
}

// invariant is AM48 1.1 in memory and on every record written.
func (a *aaEnv) invariant(what string) {
	a.t.Helper()
	if s := a.state(); s.Lock > s.View {
		a.t.Fatalf("%s: lock %d above the view %d (AM48 1.1)", what, s.Lock, s.View)
	}
	for _, r := range a.j.records {
		if r.LockedQC.View > r.View {
			a.t.Fatalf("%s: record with lock %d above its view %d", what, r.LockedQC.View, r.View)
		}
	}
}

// entered checks the entry of view was journalled before OutputViewChanged
// for it (AM38 item 9, AM48 entry journalling).
func (a *aaEnv) entered(what string, view ViewNumber) {
	a.t.Helper()
	for _, r := range a.j.records {
		if r.View == view {
			if a.j.early[view] {
				a.t.Fatalf("%s: entry of %d journalled after OutputViewChanged", what, view)
			}
			return
		}
	}
	a.t.Fatalf("%s: entry of %d never journalled", what, view)
}

// aaSource delivers a verified QC q to the engine by one adoption path.
type aaSource struct {
	name string
	// rels lists the q.view - V offsets this path can carry (others are
	// not a QC of that path, or are gated before adoption).
	ok      func(off int) bool
	deliver func(a *aaEnv, q QuorumCertificate) error
}

func always(int) bool { return true }

// aaSources are the adoption paths of AM48 1.2 / 1.3 (tenure 1).
var aaSources = []aaSource{
	{"timeout_current", always, func(a *aaEnv, q QuorumCertificate) error {
		return am38Deliver(a.t, a.e, a.timeout(a.e.CurrentView(), a.other(-1), q))
	}},
	{"timeout_current_bad_sender", always, func(a *aaEnv, q QuorumCertificate) error {
		v := a.e.CurrentView()
		s := a.other(-1)
		tm := a.timeout(v, s, q)
		tm.Signature = a.setup.keys[a.other(s)].Sign(a.e.timeoutSigningMessage(v)).Marshal()
		_ = am38Deliver(a.t, a.e, tm) // refused whole: nothing of it is used
		return nil
	}},
	{"timeout_late", always, func(a *aaEnv, q QuorumCertificate) error {
		return am38Deliver(a.t, a.e, a.timeout(a.e.CurrentView()-1, a.other(-1), q))
	}},
	{"timeout_future", always, func(a *aaEnv, q QuorumCertificate) error {
		return am38Deliver(a.t, a.e, a.timeout(a.e.CurrentView()+1, a.other(-1), q))
	}},
	{"timeout_beyond_window", always, func(a *aaEnv, q QuorumCertificate) error {
		return am38Deliver(a.t, a.e, a.timeout(a.e.CurrentView()+FutureViewWindow+5, a.other(-1), q))
	}},
	{"proposal_prepareqc", always, func(a *aaEnv, q QuorumCertificate) error {
		v := a.e.CurrentView()
		p := p1Proposal(a.setup, p1TestIdentity, v, types.Hash{0xB0, byte(v)}, GenesisQC(), a.leader(v))
		p.PrepareQC = &q
		_ = p1Deliver(a.e, MsgProposal, p)
		return nil
	}},
	{"refused_proposal_justify", always, func(a *aaEnv, q QuorumCertificate) error {
		p := p1Proposal(a.setup, p1TestIdentity, q.View, types.Hash{0xB1, byte(q.View)}, q, a.leader(q.View))
		_ = p1Deliver(a.e, MsgProposal, p) // refused (justify == view, AM36 item 5); rule A
		return nil
	}},
	{"late_proposal_prepareqc", always, func(a *aaEnv, q QuorumCertificate) error {
		pv := a.e.CurrentView() - 2
		p := p1Proposal(a.setup, p1TestIdentity, pv, types.Hash{0xB2, byte(pv)}, GenesisQC(), a.leader(pv))
		p.PrepareQC = &q
		return p1Deliver(a.e, MsgProposal, p)
	}},
	{"late_prepareqc", func(off int) bool { return off < 0 }, func(a *aaEnv, q QuorumCertificate) error {
		return p1Deliver(a.e, MsgPrepareQC, &PrepareQCMsg{View: q.View, BlockHash: q.BlockHash, QC: q})
	}},
	{"late_newview", always, func(a *aaEnv, q QuorumCertificate) error {
		tc := p1TC(a.t, a.setup, a.e.CurrentView()-1, q) // enters the current view: late
		return p1Deliver(a.e, MsgNewView, a.newView(tc))
	}},
	{"stale_sync_tc", always, func(a *aaEnv, q QuorumCertificate) error {
		tc := p1TC(a.t, a.setup, a.e.CurrentView()-1, q) // VAT == V: stale (1.3)
		tm := a.timeout(a.e.CurrentView(), a.other(-1), GenesisQC())
		tm.HighTC = &tc
		return am38Deliver(a.t, a.e, tm)
	}},
	{"stale_view_report_tc", always, func(a *aaEnv, q QuorumCertificate) error {
		tc := p1TC(a.t, a.setup, a.e.CurrentView()-1, q)
		return a.e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindTC, TC: &tc})
	}},
	{"view_report_qc", always, func(a *aaEnv, q QuorumCertificate) error {
		return a.e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCVote, QC: &q})
	}},
	// A view_cert reply below the view is refused before adoption (enter <= current).
	{"view_cert_qc", func(off int) bool { return off >= 0 }, func(a *aaEnv, q QuorumCertificate) error {
		_, err := a.e.AcceptViewCert(vcQCBody(a.t, ViewReportKindQCVote, q), a.e.CurrentView())
		return err
	}},
}

// aaRel names a q.view - V offset.
func aaRel(off int) string {
	switch {
	case off < 0:
		return fmt.Sprintf("q=V%d", off)
	case off == 0:
		return "q=V"
	default:
		return fmt.Sprintf("q=V+%d", off)
	}
}

// aaEqualEnters lists the paths whose prepare-domain QC(V) enters V+1: the
// quorum-derived carriers (AM48 1.2), after the own Timeout(V). The beyond-window jump does not check
// its carrier, so QC(V) stays in place there (n42-52's ruling).
var aaEqualEnters = map[string]bool{"view_report_qc": true, "view_cert_qc": true}

// TestAM48_QBelowViewInPlace, TestAM48_QEqualViewInPlace,
// TestAM48_QAboveViewEntersQPlus1 (section 6: "q < V and q == V in place
// (from each source, incl. q == V from a Timeout); q > V from each source
// (incl. a late Timeout and a rejected proposal's justify, ruling A) ->
// q+1"), one subtest per source.
func aaRunSourceRows(t *testing.T, offs []int) {
	const v ViewNumber = 21 // tenure 1, n = 4: leader(21) = 1
	for _, src := range aaSources {
		for _, off := range offs {
			if !src.ok(off) {
				continue
			}
			t.Run(src.name+"/"+aaRel(off), func(t *testing.T) {
				a := aaNew(t, 0, v, 1)
				qv := ViewNumber(int(v) + off)
				if off == 0 && aaEqualEnters[src.name] {
					a.timedOut(v)
				}
				before := a.state()
				if err := src.deliver(a, a.prepareQC(qv)); err != nil {
					t.Logf("deliver: %v", err)
				}
				a.invariant(src.name)
				got := a.state()
				if src.name == "timeout_current_bad_sender" {
					// Nothing of a message is used before its sender's signature holds.
					if got != before {
						t.Fatalf("a Timeout with a false signature changed the state: %+v (before %+v)", got, before)
					}
					return
				}
				enters := off > 0 || (off == 0 && aaEqualEnters[src.name])
				if !enters {
					if got.View != v || got.Lock != qv || got.C != before.C || got.EntryQC != before.EntryQC {
						t.Fatalf("in place: state %+v (before %+v), want view %d, lock %d, c and entry QC kept", got, before, v, qv)
					}
					return
				}
				if got.View != qv+1 || got.Lock != qv || got.C != 0 || got.EntryQC != qv {
					t.Fatalf("entry: state %+v (before %+v), want view %d, lock %d, c 0, entry QC %d", got, before, qv+1, qv, qv)
				}
				a.entered(src.name, qv+1)
				for _, o := range a.outs() {
					if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type != MsgTimeout {
						t.Fatalf("entering signed a message of type %d", o.Message.Type)
					}
				}
			})
		}
	}
}

func TestAM48_QBelowViewInPlace(t *testing.T)      { aaRunSourceRows(t, []int{-1}) }
func TestAM48_QEqualViewInPlace(t *testing.T)      { aaRunSourceRows(t, []int{0}) }
func TestAM48_QAboveViewEntersQPlus1(t *testing.T) { aaRunSourceRows(t, []int{1, 3}) }

// TestAM48_CommitDomainQEqualViewEntersNext (section 6: "q == V carried by
// a higher-view message, a Decide ... -> V+1"; "commit-domain q == V
// (Decide ...) -> V+1, no CommitVote"). A CommitQC(V) on a carrier for a
// view <= V stays in place.
func TestAM48_CommitDomainQEqualViewEntersNext(t *testing.T) {
	const v ViewNumber = 21
	cases := []struct {
		name    string
		deliver func(a *aaEnv, q QuorumCertificate) error
		enters  bool
	}{
		{"decide", func(a *aaEnv, q QuorumCertificate) error {
			return p1Deliver(a.e, MsgDecide, &Decide{View: q.View, BlockHash: q.BlockHash, CommitQC: q})
		}, true},
		{"timeout_future", func(a *aaEnv, q QuorumCertificate) error {
			return am38Deliver(a.t, a.e, a.timeout(v+1, a.other(-1), q))
		}, true},
		// The beyond-window jump does not verify its carrier: in place.
		{"timeout_beyond_window", func(a *aaEnv, q QuorumCertificate) error {
			return am38Deliver(a.t, a.e, a.timeout(v+FutureViewWindow+5, a.other(-1), q))
		}, false},
		{"view_report_qc_commit", func(a *aaEnv, q QuorumCertificate) error {
			return a.e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCCommit, QC: &q})
		}, true},
		{"timeout_current", func(a *aaEnv, q QuorumCertificate) error {
			return am38Deliver(a.t, a.e, a.timeout(v, a.other(-1), q))
		}, false},
		{"timeout_late", func(a *aaEnv, q QuorumCertificate) error {
			return am38Deliver(a.t, a.e, a.timeout(v-1, a.other(-1), q))
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := aaNew(t, 0, v, 1)
			before := a.state()
			if err := c.deliver(a, a.commitQC(v)); err != nil {
				t.Fatalf("deliver: %v", err)
			}
			a.invariant(c.name)
			got := a.state()
			outs := a.outs()
			for _, o := range outs {
				if o.Message != nil && o.Message.Type == MsgCommitVote {
					t.Fatal("CommitVote cast on a commit-domain QC(V)")
				}
			}
			if !c.enters {
				if got.View != v || got.Lock != v || got.C != before.C {
					t.Fatalf("state %+v, want in place in %d", got, v)
				}
				return
			}
			if got.View != v+1 || got.Lock != v || got.C != 0 {
				t.Fatalf("state %+v, want view %d, lock %d, c 0", got, v+1, v)
			}
			a.entered(c.name, v+1)
			if c.name == "decide" && (got.Committed != v || countOutputs(outs, OutputBlockCommitted, 0) != 1) {
				t.Fatalf("Decide(V) did not commit: committed %d", got.Committed)
			}
		})
	}
}

// TestAM48_DecideAboveViewEntersQPlus1 and the late Decide, which commits in place.
func TestAM48_DecideRows(t *testing.T) {
	const v ViewNumber = 21
	for _, off := range []int{-1, 3} {
		t.Run(aaRel(off), func(t *testing.T) {
			a := aaNew(t, 0, v, 1)
			qv := ViewNumber(int(v) + off)
			q := a.commitQC(qv)
			if err := p1Deliver(a.e, MsgDecide, &Decide{View: qv, BlockHash: q.BlockHash, CommitQC: q}); err != nil {
				t.Fatalf("deliver: %v", err)
			}
			a.invariant("decide")
			got := a.state()
			if off < 0 {
				if got.View != v || got.Lock != qv || got.Committed != qv || got.C != 3 {
					t.Fatalf("late Decide: state %+v, want in place, committed %d", got, qv)
				}
				return
			}
			if got.View != qv+1 || got.Lock != qv || got.Committed != qv || got.C != 0 {
				t.Fatalf("Decide above V: state %+v, want view %d, committed %d", got, qv+1, qv)
			}
			a.entered("decide", qv+1)
		})
	}
}

// aaTCCarriers are the TC entry paths (AM48 1.3).
var aaTCCarriers = []struct {
	name    string
	deliver func(a *aaEnv, tc TimeoutCertificate) error
}{
	{"newview", func(a *aaEnv, tc TimeoutCertificate) error { return p1Deliver(a.e, MsgNewView, a.newView(tc)) }},
	{"sync_tc", func(a *aaEnv, tc TimeoutCertificate) error {
		tm := a.timeout(a.e.CurrentView(), a.other(-1), GenesisQC())
		tm.HighTC = &tc
		return am38Deliver(a.t, a.e, tm)
	}},
	{"view_cert_tc", func(a *aaEnv, tc TimeoutCertificate) error {
		_, err := a.e.AcceptViewCert(vcTCBody(a.t, tc), a.e.CurrentView())
		return err
	}},
	{"view_report_tc", func(a *aaEnv, tc TimeoutCertificate) error {
		return a.e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindTC, TC: &tc})
	}},
}

// TestAM48_TCEntry (section 6: "TC with HighQC < / == / > tc.view under A22
// with tenure 8, incl. hqc + 1 == VAT (tie: TC certificate, c kept) and
// hqc + 1 > VAT (QC certificate, c reset)"; "a TC whose HighQC is >
// tc.view and in (tc.view, VAT) under A22 (... receivers enter max)").
// V = tc.view = 9, tenure 8: VAT = 16.
func TestAM48_TCEntry(t *testing.T) {
	const v, vat ViewNumber = 9, 16
	rows := []struct {
		name string
		hqc  ViewNumber
	}{
		{"hqc_below_tc_view", 8},
		{"hqc_equal_tc_view", 9},
		{"hqc_in_tc_view_vat", 12},
		{"hqc_plus1_equal_vat_tie", 15},
		{"hqc_plus1_above_vat", 17},
	}
	for _, c := range aaTCCarriers {
		for _, r := range rows {
			t.Run(c.name+"/"+r.name, func(t *testing.T) {
				a := aaNew(t, 0, v, 8)
				if got := a.e.viewAfterTC(v); got != vat {
					t.Fatalf("VAT %d, want %d", got, vat)
				}
				tc := p1TC(t, a.setup, v, a.prepareQC(r.hqc))
				before := a.state()
				if err := c.deliver(a, tc); err != nil {
					t.Fatalf("deliver: %v", err)
				}
				a.invariant(c.name)
				got := a.state()
				wantView, qcWon := vat, r.hqc+1 > vat
				if qcWon {
					wantView = r.hqc + 1
				}
				if got.View != wantView || got.Lock != r.hqc || got.HighTC != v {
					t.Fatalf("state %+v, want view %d, lock %d, highest TC %d", got, wantView, r.hqc, v)
				}
				if qcWon && (got.C != 0 || got.EntryQC != r.hqc) {
					t.Fatalf("QC-won entry: c %d entry QC %d, want 0 and %d", got.C, got.EntryQC, r.hqc)
				}
				if !qcWon && (got.C != before.C || got.EntryQC != before.EntryQC) {
					t.Fatalf("TC entry: c %d entry QC %d, want kept %d / %d", got.C, got.EntryQC, before.C, before.EntryQC)
				}
				a.entered(c.name, wantView)
			})
		}
	}
}

// TestAM48_TCLocalFormationLeaderSendsNewViewVAT: the leader of VAT that
// forms the TC sends NewView(VAT) after its entry is journalled, also when
// the TC's HighQC is at the view (1.3). Local formation is reached only with
// hqc <= V: a current-view Timeout with hqc > V enters hqc+1 first (1.2).
func TestAM48_TCLocalFormationLeaderSendsNewViewVAT(t *testing.T) {
	const v, vat ViewNumber = 9, 16
	for _, hqc := range []ViewNumber{8, 9} {
		t.Run(fmt.Sprintf("hqc=%d", hqc), func(t *testing.T) {
			probe := aaNew(t, 0, v, 8)
			idx := probe.leader(vat)
			a := aaNew(t, idx, v, 8)
			q := a.prepareQC(hqc)
			for s := 0; s < 4 && a.e.CurrentView() == v; s++ {
				if s == idx {
					continue
				}
				_ = am38Deliver(t, a.e, a.timeout(v, s, q))
			}
			a.invariant("local_tc")
			got := a.state()
			if got.View != vat || got.Lock != hqc || got.HighTC != v || got.C == 0 {
				t.Fatalf("state %+v, want view %d, lock %d, c kept (> 0)", got, vat, hqc)
			}
			a.entered("local_tc", vat)
			nv := 0
			for _, o := range a.outs() {
				if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgNewView {
					nv++
					if m := o.Message.Payload.(*NewViewMsg); m.View != vat {
						t.Fatalf("NewView for %d, want %d", m.View, vat)
					}
				}
			}
			if nv != 1 {
				t.Fatalf("%d NewView, want 1", nv)
			}
		})
	}
}

// TestAM48_StaleTC (section 6: "a stale TC (VAT <= V) with hqc == V -> in
// place, no view move, and with hqc > V -> hqc+1 (F2)"). Tenure 8, V = 20,
// tc.view = 9: VAT = 16 <= V.
func TestAM48_StaleTC(t *testing.T) {
	const v, tcView ViewNumber = 20, 9
	carriers := append([]struct {
		name    string
		deliver func(a *aaEnv, tc TimeoutCertificate) error
	}{}, aaTCCarriers[1], aaTCCarriers[3]) // sync_tc, view_report_tc
	carriers = append(carriers, struct {
		name    string
		deliver func(a *aaEnv, tc TimeoutCertificate) error
	}{"late_newview", func(a *aaEnv, tc TimeoutCertificate) error { return p1Deliver(a.e, MsgNewView, a.newView(tc)) }})
	for _, c := range carriers {
		for _, hqc := range []ViewNumber{18, 20, 22} {
			t.Run(fmt.Sprintf("%s/hqc=%d", c.name, hqc), func(t *testing.T) {
				a := aaNew(t, 0, v, 8)
				if a.e.viewAfterTC(tcView) > v {
					t.Fatal("TC not stale")
				}
				before := a.state()
				if err := c.deliver(a, p1TC(t, a.setup, tcView, a.prepareQC(hqc))); err != nil {
					t.Fatalf("deliver: %v", err)
				}
				a.invariant(c.name)
				got := a.state()
				if hqc <= v {
					if got.View != v || got.Lock != hqc || got.C != before.C {
						t.Fatalf("state %+v, want in place in %d with lock %d, c kept", got, v, hqc)
					}
					return
				}
				if got.View != hqc+1 || got.Lock != hqc || got.C != 0 {
					t.Fatalf("state %+v, want view %d, lock %d, c 0", got, hqc+1, hqc)
				}
				a.entered(c.name, hqc+1)
			})
		}
	}
}

// TestAM48_JoinEndsAboveTargetByQC (section 6: "an f+1 join that ends
// above its target by 1.2 -> no immediate timeout, c reset (F4)"). f+1
// Timeouts for V+2 carry QC(V+3): the node enters V+4 by the QC, does not
// time out there and sends no Timeout.
func TestAM48_JoinEndsAboveTargetByQC(t *testing.T) {
	const v ViewNumber = 21
	a := aaNew(t, 0, v, 1)
	q := a.prepareQC(v + 3)
	for _, s := range []int{1, 2} {
		if err := am38Deliver(t, a.e, a.timeout(v+2, s, q)); err != nil {
			t.Fatalf("deliver %d: %v", s, err)
		}
	}
	a.invariant("join")
	got := a.state()
	a.e.mu.Lock()
	timedOut := a.e.roundState.TimedOutInView(v + 4)
	a.e.mu.Unlock()
	if got.View != v+4 || got.Lock != v+3 || got.C != 0 || got.Phase == PhaseTimedOut || timedOut {
		t.Fatalf("state %+v, want view %d by the QC, c 0, not timed out", got, v+4)
	}
	if n := countOutputs(a.outs(), OutputBroadcast, MsgTimeout); n != 0 {
		t.Fatalf("%d Timeouts sent", n)
	}
}

// TestAM48_FailedEntryWriteStays (section 6: "a failed entry write -> stay
// in V, L unchanged (F8)"): for each entering path, the entry write fails;
// the node keeps its view, lock, c, entry QC, highest TC and committed QC,
// and emits no ViewChanged, BlockCommitted or NewView.
func TestAM48_FailedEntryWriteStays(t *testing.T) {
	const v ViewNumber = 9 // tenure 8: VAT(9) = 16
	cases := []struct {
		name    string
		deliver func(a *aaEnv) error
		// leaderVAT runs the case on the leader of VAT(v) = 16, which
		// times v out itself (the AM33(b) join) before the TC forms: its c,
		// phase and own Timeout change; view, lock, entry QC, highest TC
		// and committed QC must not.
		leaderVAT bool
	}{
		{"timeout_current_q_above", func(a *aaEnv) error {
			return am38Deliver(a.t, a.e, a.timeout(v, a.other(-1), a.prepareQC(v+2)))
		}, false},
		{"proposal_prepareqc_above", func(a *aaEnv) error {
			p := p1Proposal(a.setup, p1TestIdentity, v, types.Hash{0xB0}, GenesisQC(), a.leader(v))
			q := a.prepareQC(v + 2)
			p.PrepareQC = &q
			return p1Deliver(a.e, MsgProposal, p)
		}, false},
		{"decide_q_equal", func(a *aaEnv) error {
			q := a.commitQC(v)
			return p1Deliver(a.e, MsgDecide, &Decide{View: v, BlockHash: q.BlockHash, CommitQC: q})
		}, false},
		{"newview_tc", func(a *aaEnv) error {
			return p1Deliver(a.e, MsgNewView, a.newView(p1TC(a.t, a.setup, v, a.prepareQC(8))))
		}, false},
		{"newview_qc_won", func(a *aaEnv) error {
			return p1Deliver(a.e, MsgNewView, a.newView(p1TC(a.t, a.setup, v, a.prepareQC(17))))
		}, false},
		{"sync_tc", func(a *aaEnv) error {
			tc := p1TC(a.t, a.setup, v, a.prepareQC(8))
			tm := a.timeout(v, a.other(-1), GenesisQC())
			tm.HighTC = &tc
			return am38Deliver(a.t, a.e, tm)
		}, false},
		{"view_report_qc", func(a *aaEnv) error {
			q := a.prepareQC(v + 2)
			return a.e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCVote, QC: &q})
		}, false},
		{"refused_proposal_justify", func(a *aaEnv) error {
			q := a.prepareQC(v + 2)
			p := p1Proposal(a.setup, p1TestIdentity, v+2, types.Hash{0xB1}, q, a.leader(v+2))
			return p1Deliver(a.e, MsgProposal, p) // refused (AM36 item 5); rule A enters v+3
		}, false},
		{"tc_formed", func(a *aaEnv) error {
			q := GenesisQC()
			for s := 0; s < 4 && a.e.CurrentView() == v; s++ {
				if ValidatorIndex(s) != a.e.myIndex {
					_ = am38Deliver(a.t, a.e, a.timeout(v, s, q))
				}
			}
			return nil
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			idx := 0
			if c.leaderVAT {
				idx = aaNew(t, 0, v, 8).leader(16)
			}
			a := aaNew(t, idx, v, 8)
			a.j.failAbove = v
			before := a.state()
			err := c.deliver(a)
			a.invariant(c.name)
			got := a.state()
			if c.leaderVAT {
				got.C, got.Phase = before.C, before.Phase
			}
			if len(a.j.failed) == 0 {
				t.Fatalf("no entry write was attempted (err %v, state %+v)", err, got)
			}
			if got != before {
				t.Fatalf("state %+v after a failed entry write (err %v), want unchanged %+v", got, err, before)
			}
			for _, o := range a.outs() {
				if o.Type == OutputViewChanged || o.Type == OutputBlockCommitted ||
					(o.Message != nil && (o.Message.Type == MsgNewView || o.Message.Type == MsgVote || o.Message.Type == MsgCommitVote)) {
					t.Fatalf("output %d (msg %v) after a failed entry write", o.Type, o.Message)
				}
			}
		})
	}
}

// TestAM48_LockNeverAboveViewEveryPath is the property L.view <= V
// (AM48 1.1) after every adoption path, for QCs of both domains from three
// views below to five above the current view, in memory and on every
// record the journal received.
func TestAM48_LockNeverAboveViewEveryPath(t *testing.T) {
	const v ViewNumber = 21
	for _, src := range aaSources {
		for off := -3; off <= 5; off++ {
			for _, commit := range []bool{false, true} {
				if !src.ok(off) || (commit && (src.name == "late_prepareqc" || src.name == "proposal_prepareqc" ||
					src.name == "late_proposal_prepareqc")) {
					continue // a vote-domain-only carrier
				}
				t.Run(fmt.Sprintf("%s/%s/commit=%v", src.name, aaRel(off), commit), func(t *testing.T) {
					a := aaNew(t, 0, v, 1)
					qv := ViewNumber(int(v) + off)
					q := a.prepareQC(qv)
					if commit {
						q = a.commitQC(qv)
					}
					_ = src.deliver(a, q)
					a.invariant(src.name)
				})
			}
		}
	}
}

// TestAM48_LockNeverAboveViewRandomSequence drives one engine through a
// seeded random sequence of adoptions (every path, both domains, QCs and
// TC HighQCs around the moving view, entry writes failing now and then)
// and checks L.view <= V after each step.
func TestAM48_LockNeverAboveViewRandomSequence(t *testing.T) {
	steps := 120
	if testing.Short() {
		steps = 40
	}
	rng := rand.New(rand.NewSource(48))
	a := aaNew(t, 0, 30, 1)
	for i := 0; i < steps; i++ {
		v := a.e.CurrentView()
		off := rng.Intn(9) - 3
		qv := ViewNumber(int(v) + off)
		if qv == 0 {
			qv = 1
		}
		q := a.prepareQC(qv)
		if rng.Intn(3) == 0 {
			q = a.commitQC(qv)
		}
		a.j.failAbove = 0
		if rng.Intn(6) == 0 {
			a.j.failAbove = v
		}
		var what string
		switch k := rng.Intn(len(aaSources) + 2); {
		case k < len(aaSources):
			src := aaSources[k]
			what = src.name
			if src.ok(off) {
				_ = src.deliver(a, q)
			}
		case k == len(aaSources):
			what = "newview"
			tcv := ViewNumber(int(v) - 1 + rng.Intn(3))
			_ = p1Deliver(a.e, MsgNewView, a.newView(p1TC(t, a.setup, tcv, q)))
		default:
			what = "sync_tc"
			tcv := ViewNumber(int(v) - 2 + rng.Intn(4))
			tc := p1TC(t, a.setup, tcv, q)
			tm := a.timeout(v, a.other(-1), GenesisQC())
			tm.HighTC = &tc
			_ = am38Deliver(t, a.e, tm)
		}
		a.invariant(fmt.Sprintf("step %d (%s, q %d, view %d)", i, what, qv, v))
		a.outs()
	}
	if a.e.CurrentView() <= 30 {
		t.Fatalf("the sequence never moved the view (%d)", a.e.CurrentView())
	}
}

// aaNopJournal accepts every write and does not touch the outputs.
type aaNopJournal struct{}

func (aaNopJournal) JournalVote(*ConsensusState) error { return nil }

// aaFill fills the output channel so that every emit fails.
func aaFill(ch chan EngineOutput) {
	for len(ch) < cap(ch) {
		ch <- EngineOutput{}
	}
}

// TestAM48_LockNotAboveViewAfterPostJournalFailure: a step of an adopted
// entry that fails after the entry write (a dropped OutputSyncRequired, a
// dropped Decide commit output, advanceToView failing at an epoch
// boundary) never leaves L.view > V in memory (AM48 1.1); a commit already
// reported stays committed.
func TestAM48_LockNotAboveViewAfterPostJournalFailure(t *testing.T) {
	const v ViewNumber = 21
	t.Run("sync_required_dropped", func(t *testing.T) {
		a := aaNew(t, 0, v, 1)
		a.e.SetVoteJournal(aaNopJournal{})
		q := a.prepareQC(v + 2)
		aaFill(a.j.out)
		_ = am38Deliver(t, a.e, a.timeout(v, a.other(-1), q))
		a.invariant("sync_required_dropped")
		if got := a.state(); got.View != v+3 || got.Lock != v+2 {
			t.Fatalf("state %+v, want the entry of %d despite the dropped sync hint", got, v+3)
		}
	})
	t.Run("decide_commit_output_dropped", func(t *testing.T) {
		a := aaNew(t, 0, v, 1)
		a.e.SetVoteJournal(aaNopJournal{})
		q := a.commitQC(v + 3)
		before := a.state()
		aaFill(a.j.out)
		if err := p1Deliver(a.e, MsgDecide, &Decide{View: v + 3, BlockHash: q.BlockHash, CommitQC: q}); err == nil {
			t.Fatal("dropped commit output not reported")
		}
		a.invariant("decide_commit_output_dropped")
		if got := a.state(); got != before {
			t.Fatalf("state %+v, want unchanged %+v", got, before)
		}
	})
	// Review of 652111b3 (finding 2): OutputBlockCommitted went out (a
	// consumer may have read it) and advanceToView then fails at an epoch
	// boundary. The lock, view entry and c roll back so L <= V, but the
	// committed QC stays at the reported commit.
	t.Run("decide_reported_then_advance_fails_keeps_commit", func(t *testing.T) {
		setup := newTestSetup(t, 4)
		e, out := newEpochTestEngine(t, setup, 0, 10)
		e.mu.Lock()
		if err := e.advanceToView(5); err != nil {
			e.mu.Unlock()
			t.Fatal(err)
		}
		e.mu.Unlock()
		staged := append([]ValidatorInfo(nil), setup.validators...)
		staged[0], staged[1] = staged[1], staged[0]
		e.epochManager.StageNextEpoch(staged, 1)
		drainOutputs(out)
		h := types.Hash{0xE2}
		q := hsTBuildCommitQC(t, setup, 12, h)
		aaFill(out)
		// Two slots: processDecide's large-gap sync hint and
		// OutputBlockCommitted fit, OutputEpochStaged does not.
		<-out
		<-out
		if err := e.ProcessEvent(ConsensusEvent{Type: EventMessage,
			Msg: ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: 12, BlockHash: h, CommitQC: *q}}}); err == nil {
			t.Fatal("failed advance not reported")
		}
		reported := false
		for _, o := range drainOutputs(out) {
			if o.Type == OutputBlockCommitted && o.Hash == h {
				reported = true
			}
		}
		if !reported {
			t.Fatalf("OutputBlockCommitted not emitted before the failed advance (view %d, committed %d)", e.CurrentView(), e.LockedQC().View)
		}
		lock, view := e.LockedQC().View, e.CurrentView()
		e.mu.Lock()
		committed := e.roundState.LastCommittedQC().View
		e.mu.Unlock()
		if lock > view || view != 5 || committed != 12 {
			t.Fatalf("lock %d view %d committed %d, want view 5, lock <= view, the reported commit 12 kept", lock, view, committed)
		}
	})
	t.Run("advance_fails_at_epoch_boundary", func(t *testing.T) {
		setup := newTestSetup(t, 4)
		e, out := newEpochTestEngine(t, setup, 0, 10)
		e.mu.Lock()
		if err := e.advanceToView(5); err != nil {
			e.mu.Unlock()
			t.Fatal(err)
		}
		e.mu.Unlock()
		staged := append([]ValidatorInfo(nil), setup.validators...)
		staged[0], staged[1] = staged[1], staged[0]
		e.epochManager.StageNextEpoch(staged, 1)
		drainOutputs(out)
		q := buildRealQC(t, setup, 12, types.Hash{0xE1})
		aaFill(out) // OutputEpochStaged in crossEpochBoundary fails
		far := ViewNumber(5 + FutureViewWindow + 5)
		tm := &TimeoutMessage{View: far, HighQC: *q, Sender: 1,
			Signature: setup.keys[1].Sign(e.timeoutSigningMessage(far)).Marshal()}
		if err := e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgTimeout, Payload: tm}}); err == nil {
			t.Fatal("failed advance not reported")
		}
		if lock, view := e.LockedQC().View, e.CurrentView(); lock > view || view != 5 {
			t.Fatalf("lock %d view %d after a failed advance, want view 5 and lock <= view", lock, view)
		}
	})
}

// TestAM48_UnverifiedCarrierQCOfViewStaysInPlace: a QC carried by a message
// that does not verify. Beyond the future window:
// (a) a Proposal(V+60, justify QC(V)) with a garbage signature;
// (b) a Timeout(V+60, HighQC QC(V)) with a bad signature;
// (c) a PrepareQC message {view V+60, qc QC(V)} (mismatched view).
// Of (a) and (b), and of a future Timeout(V+1) with a bad signature, nothing
// is used, whatever view the QC has. (c) names no sender: its QC of view V
// raises the lock in place, and one above V enters q+1.
func TestAM48_UnverifiedCarrierQCOfViewStaysInPlace(t *testing.T) {
	const v ViewNumber = 21
	far := v + FutureViewWindow + 10
	carriers := []struct {
		name    string
		forged  bool // a named sender whose signature is false
		deliver func(a *aaEnv, q QuorumCertificate) error
	}{
		{"proposal_garbage_signature", true, func(a *aaEnv, q QuorumCertificate) error {
			p := &Proposal{View: far, BlockHash: types.Hash{0xC1}, JustifyQC: q,
				Proposer: ValidatorIndex(a.leader(far)), Signature: []byte{0xBA, 0xD0}}
			return p1Deliver(a.e, MsgProposal, p)
		}},
		{"timeout_bad_signature", true, func(a *aaEnv, q QuorumCertificate) error {
			s := a.other(-1)
			tm := a.timeout(far, s, q)
			tm.Signature = a.setup.keys[a.other(s)].Sign(a.e.timeoutSigningMessage(far)).Marshal()
			return am38Deliver(a.t, a.e, tm)
		}},
		{"prepareqc_mismatched_view", false, func(a *aaEnv, q QuorumCertificate) error {
			return p1Deliver(a.e, MsgPrepareQC, &PrepareQCMsg{View: far, BlockHash: q.BlockHash, QC: q})
		}},
		// Inside the window: a future Timeout(V+1) with a bad signature
		// carrying a CommitQC(V), which a verified carrier would follow to
		// V+1 (TestAM48_CommitDomainQEqualViewEntersNext).
		{"future_timeout_bad_signature_commit_qc", true, func(a *aaEnv, q QuorumCertificate) error {
			if q.View == v {
				q = a.commitQC(v)
			}
			s := a.other(-1)
			tm := a.timeout(v+1, s, q)
			tm.Signature = a.setup.keys[a.other(s)].Sign(a.e.timeoutSigningMessage(v + 1)).Marshal()
			return am38Deliver(a.t, a.e, tm)
		}},
	}
	for _, c := range carriers {
		for _, off := range []int{0, 2} {
			t.Run(c.name+"/"+aaRel(off), func(t *testing.T) {
				a := aaNew(t, 0, v, 1)
				qv := ViewNumber(int(v) + off)
				before := a.state()
				_ = c.deliver(a, a.prepareQC(qv))
				a.invariant(c.name)
				got := a.state()
				if c.forged && got != before {
					t.Fatalf("state %+v after a message with a false signature, want %+v unchanged", got, before)
				}
				if c.forged || off == 0 {
					if !c.forged && (got.View != v || got.Lock != v || got.C != before.C || got.EntryQC != before.EntryQC) {
						t.Fatalf("state %+v, want in V=%d with the lock raised in place to %d, c kept", got, v, v)
					}
					a.e.mu.Lock()
					counted := a.e.timeoutCollector != nil && a.e.timeoutCollector.TimeoutCount() > 0
					retained := len(a.e.futureTimeouts) > 0
					a.e.mu.Unlock()
					if counted || retained {
						t.Fatalf("rejected carrier counted=%v retained=%v", counted, retained)
					}
					return
				}
				if got.View != qv+1 || got.Lock != qv || got.C != 0 {
					t.Fatalf("state %+v, want the QC above V to enter %d", got, qv+1)
				}
			})
		}
	}
}

// am48MixedRow is a cross-client vector row: the same input with the
// expected result per client. A row whose clients differ is a recorded
// interim divergence (docs/OPEN_ISSUES.md) that a later step closes.
type am48MixedRow struct {
	name   string
	expect map[string]string // client -> expected result
	closes string            // the step that makes the clients agree
}

// TestAM48_MixedVectorPrepareQCOfViewInVerifiedHigherCarrier: a
// prepare-domain QC(V) carried by a VERIFIED Timeout(V+1). AM48 FINAL 1.2
// (no-hold case): CommitVote(V), then V+1 -- what n42-rs and n42-26 do.
// gov5 keeps the pre-B+ behaviour until step 4: the lock is raised to V in
// place, the node stays in V and sends no CommitVote. Step 4 (B+) flips
// the gov5 column and this test.
func TestAM48_MixedVectorPrepareQCOfViewInVerifiedHigherCarrier(t *testing.T) {
	row := am48MixedRow{
		name: "prepare_qc_of_view_in_verified_higher_carrier",
		expect: map[string]string{
			"gov5":   "stay_in_v_lock_v_no_commit_vote",
			"n42-rs": "commit_vote_v_then_v_plus_1",
			"n42-26": "commit_vote_v_then_v_plus_1",
		},
		closes: "AM48 step 4 (B+)",
	}
	const v ViewNumber = 21
	a := aaNew(t, 0, v, 1)
	before := a.state()
	if err := am38Deliver(a.t, a.e, a.timeout(v+1, a.other(-1), a.prepareQC(v))); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	got := a.state()
	outs := a.outs()
	commitVotes := countOutputs(outs, OutputSendToValidator, MsgCommitVote) +
		countOutputs(outs, OutputBroadcast, MsgCommitVote)
	result := "other"
	if got.View == v && got.Lock == v && commitVotes == 0 && got.C == before.C {
		result = "stay_in_v_lock_v_no_commit_vote"
	} else if got.View == v+1 && commitVotes > 0 {
		result = "commit_vote_v_then_v_plus_1"
	}
	if want := row.expect["gov5"]; result != want {
		t.Fatalf("row %s: gov5 got %s (state %+v, commit votes %d), want %s (closes with %s)",
			row.name, result, got, commitVotes, want, row.closes)
	}
}
