// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Crash tests for the V14-1 invariant on views entered by a QC: before
// anything signed in view w leaves, the journal holds a certificate with
// enter(cert) >= w. The node enters a view by a QC, signs its first message
// there (a Round-1 vote or a Timeout), then "crashes": the engine is
// dropped with no further save and the record is reopened from the same
// DB. E = max enter() over the journalled certificates (lock, committed QC,
// entry TC, entry JC, entry QC) must be >= S = the highest view the record says was
// signed in (LastVotedView, LastCommitVotedView, HighestTimeoutView).

package hotstuff

import (
	"context"
	"errors"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
)

// journalEnterAndSigned is (E, S) of a journal record under rule.
func journalEnterAndSigned(st *ConsensusState, rule EnterRule) (e, s ViewNumber) {
	e = max(rule.Enter(ViewReportKindQCVote, st.LockedQC.View), rule.Enter(ViewReportKindQCVote, st.LastCommittedQC.View))
	if st.EntryTC != nil {
		e = max(e, rule.EnterTC(st.EntryTC.View, st.EntryTC.HighQC.View))
	}
	if st.EntryJC != nil {
		e = max(e, rule.Enter(ViewReportKindJC, st.EntryJC.View()))
	}
	if st.EntryQC != nil {
		e = max(e, rule.Enter(ViewReportKindQCVote, st.EntryQC.View))
	}
	s = max(st.LastVotedView, st.LastCommitVotedView, st.HighestTimeoutView)
	return e, s
}

// qcEntryNode is validator 0 on profile 1 with a journal already on disk
// (view 1, genesis certificates), so it starts voting, not abstaining.
func qcEntryNode(t *testing.T, setup *testSetup) (*Service, *ConsensusEngine, chan EngineOutput) {
	t.Helper()
	base, _ := newTestServiceWithDB(t, setup)
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error {
		return SaveConsensusState(tx, &ConsensusState{View: 1, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()})
	}); err != nil {
		t.Fatal(err)
	}
	s, e, out := e7aService(t, setup, base)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if _, pending := e.VoteFloor(); pending {
		t.Fatal("node with a journal abstains")
	}
	return s, e, out
}

// qcJump enters view qcView+1 through the QC view jump: a PrepareQC message
// beyond the future window carrying a verified QC(qcView) on block.
func qcJump(t *testing.T, setup *testSetup, e *ConsensusEngine, qcView ViewNumber, block types.Hash) QuorumCertificate {
	t.Helper()
	qc := p1QC(t, setup.keys, setup.vs, qcView, block, H2V4VoteSigningMessage(p1TestIdentity, qcView, block), p1Quorum(setup)...)
	if err := p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: qcView, BlockHash: block, QC: qc}); err != nil {
		t.Fatal(err)
	}
	if got := e.CurrentView(); got != qcView+1 {
		t.Fatalf("view %d after the QC(%d) jump, want %d", got, qcView, qcView+1)
	}
	return qc
}

// crashCheck reopens the record node 0 left on disk and checks E >= S.
func crashCheck(t *testing.T, s *Service, rule EnterRule, signed ViewNumber) {
	t.Helper()
	st := am43Load(t, s)
	e, sv := journalEnterAndSigned(st, rule)
	if sv < signed {
		t.Fatalf("record does not hold the signed view %d (S = %d): %+v", signed, sv, st)
	}
	if e < sv {
		t.Errorf("after the crash: E = %d < S = %d (lock QC(%d), committed QC(%d), entry TC %v, entry JC %v, entry QC %v): "+
			"the QC this node entered view %d by is not durable before it signed there",
			e, sv, st.LockedQC.View, st.LastCommittedQC.View, st.EntryTC != nil, st.EntryJC != nil, st.EntryQC != nil, signed)
	}
}

const qcEntryView = ViewNumber(60) // beyond the window from view 1

// TestQCEntryCrashTimeout: QC(60) jump to view 61 (a catching-up node: block
// 60 not imported), Timeout(61) signed and sent, crash.
func TestQCEntryCrashTimeout(t *testing.T) {
	setup := newTestSetup(t, 4)
	s, e, out := qcEntryNode(t, setup)
	qcJump(t, setup, e, qcEntryView, types.Hash{0x60})
	e.mu.Lock()
	err := e.sendTimeout(qcEntryView+1, "test")
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	sent := false
	for _, o := range drainOutputs(out) {
		if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgTimeout {
			sent = sent || o.Message.Payload.(*TimeoutMessage).View == qcEntryView+1
		}
	}
	if !sent {
		t.Fatal("Timeout(61) not sent")
	}
	crashCheck(t, s, e.EnterRule(), qcEntryView+1)
}

// TestQCEntryCrashVote: QC(60) jump to view 61, block 60 known only from
// the early executed notice (AM35 pre-persist, not yet durable), the
// leader's proposal of 61 checked, the Round-1 vote in 61 sent, crash.
// The control (block 60 durable) keeps E >= S.
func TestQCEntryCrashVote(t *testing.T) {
	for _, durable := range []bool{false, true} {
		name := "parent-pre-persist"
		if durable {
			name = "parent-durable"
		}
		t.Run(name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			s, e, out := qcEntryNode(t, setup)
			b60, b61 := types.Hash{0x60}, types.Hash{0x61}
			qc := qcJump(t, setup, e, qcEntryView, b60)
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: b60, ParentHash: types.Hash{0x59}, PrePersist: !durable}); err != nil {
				t.Fatal(err)
			}
			leader := int(e.LeaderForView(qcEntryView+1, setup.vs))
			if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, qcEntryView+1, b61, qc, leader)); err != nil {
				t.Fatal(err)
			}
			p1Event(t, e, EventBlockChecked, b61, b60)
			// The P1 Round-1 gate also needs this node's own execution of 61.
			p1Executed(t, e, b61, b60)
			if n := p1Votes(out, MsgVote); n != 1 {
				t.Fatalf("%d Round-1 votes in view 61, want 1", n)
			}
			crashCheck(t, s, e.EnterRule(), qcEntryView+1)
		})
	}
}

// TestQCEntryCrashDecideControl: the ordinary path. View 61 entered by a
// Decide carrying CommitQC(60), block 60 unknown here: the record names the
// QC as the entry certificate only (undecided_commit.go), so Timeout(61) and
// a crash keep E >= S.
func TestQCEntryCrashDecideControl(t *testing.T) {
	setup := newTestSetup(t, 4)
	s, e, _ := qcEntryNode(t, setup)
	b60 := types.Hash{0x60}
	cqc := p1CommitQC(t, setup, p1TestIdentity, qcEntryView, b60)
	if err := p1Deliver(e, MsgDecide, &Decide{View: qcEntryView, BlockHash: b60, CommitQC: cqc}); err != nil {
		t.Fatal(err)
	}
	if got := e.CurrentView(); got != qcEntryView+1 {
		t.Fatalf("view %d after Decide(60), want 61", got)
	}
	e.mu.Lock()
	err := e.sendTimeout(qcEntryView+1, "test")
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	crashCheck(t, s, e.EnterRule(), qcEntryView+1)
}

// TestQCEntryCrashViewReportAdoption: view 61 entered by a QC(60) adopted
// from a V14-1 view report (AdoptViewReport), Timeout(61) signed, crash.
// After the restart the node reports the entry QC (enter 61), not the
// clamped lock, once the block of that QC is here (ruling 52).
func TestQCEntryCrashViewReportAdoption(t *testing.T) {
	setup := newTestSetup(t, 4)
	s, e, _ := qcEntryNode(t, setup)
	b60 := types.Hash{0x60}
	qc := p1QC(t, setup.keys, setup.vs, qcEntryView, b60, H2V4VoteSigningMessage(p1TestIdentity, qcEntryView, b60), 0, 1, 2)
	if err := e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCVote, CertView: qcEntryView, QC: &qc}); err != nil {
		t.Fatal(err)
	}
	if got := e.CurrentView(); got != qcEntryView+1 {
		t.Fatalf("view %d after adopting QC(60), want 61", got)
	}
	e.mu.Lock()
	err := e.sendTimeout(qcEntryView+1, "test")
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	rule := e.EnterRule()
	crashCheck(t, s, rule, qcEntryView+1)

	// Restart on the same DB: the lock stays the clamped one, the entry QC
	// is reported.
	s2, e2, _ := e7aService(t, setup, s)
	e2.EnableH2V4(p1TestIdentity)
	e2.SetProfile1(setup.vs)
	if err := s2.recoverState(); err != nil {
		t.Fatal(err)
	}
	if lock := e2.LockedQC(); lock.View != 0 {
		t.Fatalf("entry QC restored as the lock: lock QC(%d)", lock.View)
	}
	nonce := types.Hash{0x61}
	// Ruling 52: not before block 60 is here.
	if _, err := e2.BuildViewReport(nonce); !errors.Is(err, ErrViewReportWithheld) {
		t.Fatalf("view report without block 60: %v", err)
	}
	if err := e2.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: b60}); err != nil {
		t.Fatal(err)
	}
	body, err := e2.BuildViewReport(nonce)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := VerifyViewReport(body, nonce, 1, p1TestIdentity, setup.vs, rule)
	if err != nil || rep.CertView != qcEntryView || rep.Enter != qcEntryView+1 {
		t.Fatalf("report after restart %+v err %v, want QC(60) enter 61", rep, err)
	}
}
