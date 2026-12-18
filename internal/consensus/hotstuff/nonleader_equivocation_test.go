// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// nonLeaderEngine returns a 4-validator engine in view 1 that does not lead
// view 1, and a voter other than itself and the leader.
func nonLeaderEngine(t *testing.T) (*testSetup, *ConsensusEngine, chan EngineOutput, ValidatorIndex) {
	t.Helper()
	setup := newTestSetup(t, 4)
	leader := LeaderForView(1, setup.vs)
	me := (leader + 1) % 4
	e, out := newTestEngine(t, setup, int(me))
	if e.CurrentView() != 1 || e.isLeader(e.myIndex, 1, setup.vs) {
		t.Fatalf("engine view %d, leader %v; want a view-1 non-leader", e.CurrentView(), e.isLeader(e.myIndex, 1, setup.vs))
	}
	return setup, e, out, (leader + 2) % 4
}

// sideEvent is a vote (or commit vote) of voter for hash in view, signed by
// signer's key (a different key forges it), delivered by peer from.
func sideEvent(e *ConsensusEngine, setup *testSetup, commit bool, view ViewNumber, voter, signer ValidatorIndex, hash types.Hash, from string) ConsensusEvent {
	if commit {
		sig := setup.keys[signer].Sign(e.commitSigningMessage(view, hash)).Marshal()
		return ConsensusEvent{Type: EventMessage, From: from, Msg: ConsensusMsg{Type: MsgCommitVote,
			Payload: &CommitVote{View: view, Voter: voter, BlockHash: hash, Signature: sig}}}
	}
	sig := setup.keys[signer].Sign(e.voteSigningMessage(view, hash)).Marshal()
	return ConsensusEvent{Type: EventMessage, From: from, Msg: ConsensusMsg{Type: MsgVote,
		Payload: &Vote{View: view, Voter: voter, BlockHash: hash, Signature: sig}}}
}

func sideEvidence(t *testing.T, out chan EngineOutput) []EngineOutput {
	t.Helper()
	var ev []EngineOutput
	for _, o := range drainOutputs(out) {
		if o.Type == OutputEquivocationDetected {
			ev = append(ev, o)
		}
	}
	return ev
}

// nextNonLedView is the first view after from that e does not lead.
func nextNonLedView(t *testing.T, e *ConsensusEngine, setup *testSetup, from ViewNumber) ViewNumber {
	t.Helper()
	for w := from + 1; w < from+8; w++ {
		if !e.isLeader(e.myIndex, w, setup.vs) {
			return w
		}
	}
	t.Fatal("no non-led view found")
	return 0
}

func sideHash(b byte) types.Hash { return types.Hash{0x5e, b} }

func assertSidePair(t *testing.T, setup *testSetup, o EngineOutput, commit bool, view ViewNumber, voter ValidatorIndex) {
	t.Helper()
	kind := EvidenceKindVote
	if commit {
		kind = EvidenceKindCommitVote
	}
	if o.EvidenceKind != kind || o.Validator != voter || o.View != view || o.Hash1 == o.Hash2 {
		t.Fatalf("evidence %+v, want %s of voter %d view %d with two hashes", o, kind, voter, view)
	}
	pk := setup.pubKeys[voter]
	if string(o.PublicKey) != string(pk.Marshal()) {
		t.Fatal("evidence public key is not the voter's")
	}
	if !VerifyBLSSignature(o.Sig1, pk, o.Msg1) || !VerifyBLSSignature(o.Sig2, pk, o.Msg2) {
		t.Fatal("evidence pair does not verify")
	}
}

func maxSideRoots(e *ConsensusEngine) int {
	n := 0
	for _, b := range e.sideVoteViews {
		for _, book := range []map[ValidatorIndex]*sideVoteEntry{b.prepare, b.commit} {
			for _, ent := range book {
				if len(ent.roots) > n {
					n = len(ent.roots)
				}
			}
		}
	}
	return n
}

// A non-leader records vote and commit-vote evidence for two real roots, in
// the leader path's shape, and the store keeps and serves it.
func TestNonLeaderRecordsVoteEquivocation(t *testing.T) {
	for _, commit := range []bool{false, true} {
		setup, e, out, v := nonLeaderEngine(t)
		_ = e.ProcessEvent(sideEvent(e, setup, commit, 1, v, v, sideHash(1), "Q"))
		if e.sideVoteVerifies != 0 {
			t.Fatalf("commit=%v: first copy verified (%d), want no BLS on the normal path", commit, e.sideVoteVerifies)
		}
		_ = e.ProcessEvent(sideEvent(e, setup, commit, 1, v, v, sideHash(1), "R")) // identical copy
		_ = e.ProcessEvent(sideEvent(e, setup, commit, 1, v, v, sideHash(2), "Q"))
		ev := sideEvidence(t, out)
		if len(ev) != 1 {
			t.Fatalf("commit=%v: %d evidence outputs, want 1", commit, len(ev))
		}
		assertSidePair(t, setup, ev[0], commit, 1, v)

		store := NewEquivocationStore(8)
		if !store.RecordOutput(ev[0]) || store.RecordOutput(ev[0]) {
			t.Fatalf("commit=%v: store did not record once", commit)
		}
		if rep := store.Report(); rep.Total != 1 || rep.Evidence[0].ValidatorIndex != uint32(v) {
			t.Fatalf("commit=%v: report %+v", commit, rep)
		}

		// Further copies are not re-reported and add no root.
		_ = e.ProcessEvent(sideEvent(e, setup, commit, 1, v, v, sideHash(3), "Q"))
		if len(sideEvidence(t, out)) != 0 || maxSideRoots(e) > 2 {
			t.Fatalf("commit=%v: re-reported or grew past two roots", commit)
		}
	}
}

// Four forged copies naming V from peer P do not stop V's two real roots,
// delivered by Q, from being proven.
func TestNonLeaderForgedCopiesDoNotSuppressRealPair(t *testing.T) {
	for _, commit := range []bool{false, true} {
		setup, e, out, v := nonLeaderEngine(t)
		forger := (v + 1) % 4
		for i := byte(0); i < 4; i++ {
			_ = e.ProcessEvent(sideEvent(e, setup, commit, 1, v, forger, sideHash(0x10+i), "P"))
		}
		if len(sideEvidence(t, out)) != 0 {
			t.Fatalf("commit=%v: forged copies produced evidence", commit)
		}
		_ = e.ProcessEvent(sideEvent(e, setup, commit, 1, v, v, sideHash(1), "Q"))
		_ = e.ProcessEvent(sideEvent(e, setup, commit, 1, v, v, sideHash(2), "Q"))
		ev := sideEvidence(t, out)
		if len(ev) != 1 {
			t.Fatalf("commit=%v: %d evidence outputs, want 1", commit, len(ev))
		}
		assertSidePair(t, setup, ev[0], commit, 1, v)
	}
}

// A forged pair (neither signature verifies) is not evidence.
func TestNonLeaderForgedPairNoEvidence(t *testing.T) {
	setup, e, out, v := nonLeaderEngine(t)
	forger := (v + 1) % 4
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, forger, sideHash(1), "P"))
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, forger, sideHash(2), "Q"))
	if len(sideEvidence(t, out)) != 0 {
		t.Fatal("forged pair produced evidence")
	}
	// One forged copy against a real one is not evidence either.
	_ = e.ProcessEvent(sideEvent(e, setup, true, 1, v, v, sideHash(1), "Q"))
	_ = e.ProcessEvent(sideEvent(e, setup, true, 1, v, forger, sideHash(2), "P"))
	if len(sideEvidence(t, out)) != 0 {
		t.Fatal("real plus forged copy produced evidence")
	}
}

// Once P has spent its failure budget in a view, its copies cause no BLS
// verification in that view (its planted first copies included), while
// other peers are still checked and P is checked again in the next view.
func TestNonLeaderPerPeerFailureBudget(t *testing.T) {
	setup, e, out, v := nonLeaderEngine(t)
	forger := (v + 1) % 4
	other := (v + 2) % 4
	// A forged first copy for another voter, planted before the budget runs out.
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, other, forger, sideHash(0x40), "P"))
	for i := byte(0); i < 20; i++ {
		_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, forger, sideHash(0x20+i), "P"))
		_ = e.ProcessEvent(sideEvent(e, setup, true, 1, v, forger, sideHash(0x60+i), "P"))
	}
	if got := e.sideVoteVerifies; got != sideVoteFailBudget {
		t.Fatalf("%d verifies for P's forgeries, want the budget %d", got, sideVoteFailBudget)
	}
	if got := e.sideVoteViews[0].failures["P"]; got != sideVoteFailBudget {
		t.Fatalf("P charged %d failures, want %d", got, sideVoteFailBudget)
	}
	// P's planted copy was dropped: Q's real pair for that voter costs two
	// verifies, none spent on P's copy.
	before := e.sideVoteVerifies
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, other, other, sideHash(1), "Q"))
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, other, other, sideHash(2), "Q"))
	if got := e.sideVoteVerifies - before; got != 2 {
		t.Fatalf("%d verifies for Q's real pair, want 2", got)
	}
	if ev := sideEvidence(t, out); len(ev) != 1 {
		t.Fatalf("%d evidence outputs for Q's pair, want 1", len(ev))
	}
	// Even real copies from P are ignored in this view.
	before = e.sideVoteVerifies
	_ = e.ProcessEvent(sideEvent(e, setup, true, 1, v, v, sideHash(1), "P"))
	_ = e.ProcessEvent(sideEvent(e, setup, true, 1, v, v, sideHash(2), "P"))
	if e.sideVoteVerifies != before || len(sideEvidence(t, out)) != 0 {
		t.Fatal("an exhausted peer was still checked")
	}
	// The budget is per view.
	w := nextNonLedView(t, e, setup, 1)
	if err := e.advanceToView(w); err != nil {
		t.Fatal(err)
	}
	_ = e.ProcessEvent(sideEvent(e, setup, true, w, v, v, sideHash(1), "P"))
	_ = e.ProcessEvent(sideEvent(e, setup, true, w, v, v, sideHash(2), "P"))
	if ev := sideEvidence(t, out); len(ev) != 1 {
		t.Fatalf("%d evidence outputs from P in a fresh view, want 1", len(ev))
	}
}

// A forged first copy followed by two real roots still yields evidence, for
// a forged first of another root and of the same root; no key ever holds
// more than two roots.
func TestNonLeaderForgedFirstThenRealRoots(t *testing.T) {
	for _, sameRoot := range []bool{false, true} {
		setup, e, out, v := nonLeaderEngine(t)
		forger := (v + 1) % 4
		forgedHash := sideHash(0x30)
		if sameRoot {
			forgedHash = sideHash(1)
		}
		_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, forger, forgedHash, "P"))
		_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(1), "Q"))
		if maxSideRoots(e) > 2 {
			t.Fatal("more than two roots")
		}
		_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(2), "Q"))
		ev := sideEvidence(t, out)
		if len(ev) != 1 {
			t.Fatalf("sameRoot=%v: %d evidence outputs, want 1", sameRoot, len(ev))
		}
		assertSidePair(t, setup, ev[0], false, 1, v)
		if ev[0].Hash1 != sideHash(1) || ev[0].Hash2 != sideHash(2) {
			t.Fatalf("sameRoot=%v: evidence holds %x / %x, want the two real roots", sameRoot, ev[0].Hash1, ev[0].Hash2)
		}
		_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(3), "Q"))
		_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, forger, sideHash(4), "R"))
		if n := maxSideRoots(e); n > 2 {
			t.Fatalf("a key holds %d roots", n)
		}
	}
}

// Late copies are checked within the window; older views are dropped.
func TestNonLeaderSideRecordLateAndPruned(t *testing.T) {
	setup, e, out, v := nonLeaderEngine(t)
	_ = e.ProcessEvent(sideEvent(e, setup, true, 1, v, v, sideHash(1), "Q"))
	if err := e.advanceToView(2); err != nil {
		t.Fatal(err)
	}
	// The second root arrives after the view closed.
	_ = e.ProcessEvent(sideEvent(e, setup, true, 1, v, v, sideHash(2), "Q"))
	ev := sideEvidence(t, out)
	if len(ev) != 1 {
		t.Fatalf("%d late evidence outputs, want 1", len(ev))
	}
	assertSidePair(t, setup, ev[0], true, 1, v)

	// A view kept with no copy seen during it still checks late pairs.
	w := nextNonLedView(t, e, setup, 1)
	if err := e.advanceToView(w); err != nil {
		t.Fatal(err)
	}
	if err := e.advanceToView(w + 1); err != nil {
		t.Fatal(err)
	}
	_ = e.ProcessEvent(sideEvent(e, setup, false, w, v, v, sideHash(1), "Q"))
	_ = e.ProcessEvent(sideEvent(e, setup, false, w, v, v, sideHash(2), "Q"))
	if ev := sideEvidence(t, out); len(ev) != 1 {
		t.Fatalf("%d late evidence outputs for a quiet view, want 1", len(ev))
	}

	for view := e.CurrentView() + 1; view <= 2*lateVoteWindow+4; view++ {
		if err := e.advanceToView(view); err != nil {
			t.Fatal(err)
		}
		if len(e.sideVoteViews) > lateVoteWindow+1 {
			t.Fatalf("%d side views kept at view %d", len(e.sideVoteViews), view)
		}
	}
	for _, b := range e.sideVoteViews {
		if b.view+lateVoteWindow < e.CurrentView()-1 {
			t.Fatalf("view %d kept at view %d", b.view, e.CurrentView())
		}
		if b.view <= w {
			t.Fatalf("old view %d kept", b.view)
		}
	}
	// Beyond the window nothing is checked.
	before := e.sideVoteVerifies
	_ = e.ProcessEvent(sideEvent(e, setup, true, 3, v, v, sideHash(1), "Q"))
	_ = e.ProcessEvent(sideEvent(e, setup, true, 3, v, v, sideHash(2), "Q"))
	if e.sideVoteVerifies != before || len(sideEvidence(t, out)) != 0 {
		t.Fatal("a vote beyond the window was checked")
	}
}

// The leader keeps no side record: its own path is unchanged.
func TestLeaderKeepsNoSideRecord(t *testing.T) {
	setup := newTestSetup(t, 4)
	leader := LeaderForView(1, setup.vs)
	e, _ := newTestEngine(t, setup, int(leader))
	v := (leader + 1) % 4
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(1), "Q"))
	_ = e.ProcessEvent(sideEvent(e, setup, true, 1, v, v, sideHash(1), "Q"))
	if len(e.sideVoteViews) != 0 || e.sideVoteVerifies != 0 {
		t.Fatal("leader used the side record")
	}
}

// A future-view vote keeps its sending peer through the future buffer and
// reaches the side record with it at replay.
func TestFutureBufferedVoteKeepsSender(t *testing.T) {
	setup, e, _, v := nonLeaderEngine(t)
	w := nextNonLedView(t, e, setup, 1)
	_ = e.ProcessEvent(sideEvent(e, setup, false, w, v, v, sideHash(1), "P"))
	if len(e.futureMsgBuffer) != 1 || e.futureMsgBuffer[0].from != "P" {
		t.Fatalf("future buffer %+v, want one vote from P", e.futureMsgBuffer)
	}
	if err := e.advanceToView(w); err != nil {
		t.Fatal(err)
	}
	b := e.sideVoteViewFor(w, nil, false)
	if b == nil || b.prepare[v] == nil || b.prepare[v].roots[0].from != "P" {
		t.Fatal("replayed vote not recorded with its sender")
	}
}
