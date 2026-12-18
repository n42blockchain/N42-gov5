// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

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

// floodSide sends count forged copies naming voter, each a distinct hash,
// delivered round-robin by the given peers. Consecutive copies conflict, so
// every second one asks for two verifications.
func floodSide(e *ConsensusEngine, setup *testSetup, commit bool, view ViewNumber, voter, forger ValidatorIndex, base byte, count int, peers ...string) {
	for i := 0; i < count; i++ {
		_ = e.ProcessEvent(sideEvent(e, setup, commit, view, voter, forger, sideHash(base+byte(i)), peers[i%len(peers)]))
	}
}

// P forwards V's real H1 first (so gossip never delivers it again), then
// forges against V and other voters; H2 via Q is still proven, and V's
// recorded root is never lost to P's forgeries.
func TestNonLeaderRealFirstFromForgingPeer(t *testing.T) {
	setup, e, out, v := nonLeaderEngine(t)
	forger := (v + 1) % 4
	other := (v + 2) % 4
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(1), "P"))
	floodSide(e, setup, false, 1, other, forger, 0x20, 10, "P")
	floodSide(e, setup, true, 1, other, forger, 0x40, 10, "P")
	// Same-root forgeries against V's recorded copy, also from P.
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, forger, sideHash(1), "P"))
	b := e.sideVoteViewFor(1, nil, false)
	if r := b.prepare[v].roots[0]; r.hash != sideHash(1) || !r.verified {
		t.Fatalf("V's real first copy lost or unverified: %+v", r)
	}
	if len(sideEvidence(t, out)) != 0 {
		t.Fatal("forgeries produced evidence")
	}
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(2), "Q"))
	ev := sideEvidence(t, out)
	if len(ev) != 1 {
		t.Fatalf("%d evidence outputs, want 1", len(ev))
	}
	assertSidePair(t, setup, ev[0], false, 1, v)
	if b.verifies > sideVerifyCap(setup.vs.Len()) {
		t.Fatalf("%d verifies past the cap", b.verifies)
	}
}

// Forgeries spread across every forwarding peer, below the view's bound, do
// not stop real roots arriving through those same peers.
func TestNonLeaderForgeriesSpreadAcrossPeers(t *testing.T) {
	setup, e, out, v := nonLeaderEngine(t)
	forger := (v + 1) % 4
	other := (v + 2) % 4
	peers := []string{"P1", "P2", "P3", "P4"}
	floodSide(e, setup, false, 1, v, forger, 0x20, 4, peers...)
	floodSide(e, setup, false, 1, other, forger, 0x30, 4, peers...)
	floodSide(e, setup, true, 1, v, forger, 0x40, 4, peers...)
	b := e.sideVoteViewFor(1, nil, false)
	if b.verifies >= sideVerifyCap(setup.vs.Len())-2 {
		t.Fatalf("setup spent %d verifies, want room below the cap", b.verifies)
	}
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(1), "P3"))
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(2), "P1"))
	_ = e.ProcessEvent(sideEvent(e, setup, true, 1, v, v, sideHash(1), "P2"))
	_ = e.ProcessEvent(sideEvent(e, setup, true, 1, v, v, sideHash(2), "P4"))
	ev := sideEvidence(t, out)
	if len(ev) != 2 {
		t.Fatalf("%d evidence outputs, want 2 (vote and commit vote)", len(ev))
	}
	for _, o := range ev {
		assertSidePair(t, setup, o, o.EvidenceKind == EvidenceKindCommitVote, 1, v)
	}
}

// The view's bound caps side verifications. Past it a copy still fills an
// empty first slot but nothing is verified; verified roots stay; the next
// view has its own bound.
func TestNonLeaderSideVerifyCap(t *testing.T) {
	setup, e, out, v := nonLeaderEngine(t)
	forger := (v + 1) % 4
	other := (v + 2) % 4
	capN := sideVerifyCap(setup.vs.Len())
	// A real pair proven before the flood.
	_ = e.ProcessEvent(sideEvent(e, setup, true, 1, v, v, sideHash(1), "Q"))
	_ = e.ProcessEvent(sideEvent(e, setup, true, 1, v, v, sideHash(2), "Q"))
	if len(sideEvidence(t, out)) != 1 {
		t.Fatal("no evidence before the flood")
	}
	peers := make([]string, 64)
	for i := range peers {
		peers[i] = string(rune('a' + i%26))
	}
	floodSide(e, setup, false, 1, other, forger, 0x20, 4*capN, peers...)
	b := e.sideVoteViewFor(1, nil, false)
	if b.verifies != capN || e.sideVoteVerifies != uint64(capN) {
		t.Fatalf("%d / %d verifies, want exactly the cap %d", b.verifies, e.sideVoteVerifies, capN)
	}
	// Past the cap: a first copy is stored, a conflict is not verified.
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(1), "Q"))
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(2), "Q"))
	if e.sideVoteVerifies != uint64(capN) || len(sideEvidence(t, out)) != 0 {
		t.Fatal("verified past the cap")
	}
	if ent := b.prepare[v]; ent == nil || ent.roots[0].hash != sideHash(1) {
		t.Fatal("first copy not stored past the cap")
	}
	if ent := b.commit[v]; ent == nil || len(ent.roots) != 2 || !ent.roots[0].verified || !ent.roots[1].verified {
		t.Fatal("a verified root was lost to the flood")
	}
	// The next view has its own bound (once the engine-wide bucket refills).
	clock := time.Now()
	e.sideBucket.now = func() time.Time { return clock }
	clock = clock.Add(sideVerifyRefill)
	w := nextNonLedView(t, e, setup, 1)
	if err := e.advanceToView(w); err != nil {
		t.Fatal(err)
	}
	_ = e.ProcessEvent(sideEvent(e, setup, false, w, v, v, sideHash(1), "Q"))
	_ = e.ProcessEvent(sideEvent(e, setup, false, w, v, v, sideHash(2), "Q"))
	if len(sideEvidence(t, out)) != 1 {
		t.Fatal("no evidence in the next view")
	}
}

// Saturating the side record loses evidence on non-leaders only: the same
// flood and pair still give the leader its record and evidence.
func TestSideSaturationLeavesLeaderEvidence(t *testing.T) {
	setup := newTestSetup(t, 4)
	leader := LeaderForView(1, setup.vs)
	hash1 := types.Hash{1}
	v := (leader + 1) % 4
	forged := (leader + 2) % 4
	forger := (leader + 3) % 4

	run := func(me ValidatorIndex) (*ConsensusEngine, []EngineOutput) {
		e, out := newTestEngine(t, setup, int(me))
		if me == leader {
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: hash1}); err != nil {
				t.Fatal(err)
			}
			drainOutputs(out)
		}
		capN := sideVerifyCap(setup.vs.Len())
		for i := 0; i < 4*capN; i++ {
			_ = e.ProcessEvent(sideEvent(e, setup, false, 1, forged, forger, sideHash(byte(0x20+i)), "F"))
		}
		_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, hash1, "Q"))
		_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(2), "Q"))
		return e, sideEvidence(t, out)
	}

	le, lev := run(leader)
	if len(lev) != 1 || lev[0].Validator != v || lev[0].EvidenceKind != EvidenceKindVote {
		t.Fatalf("leader evidence %+v, want one vote pair of %d", lev, v)
	}
	if le.equivocationTracker[v] != hash1 || len(le.sideVoteViews) != 0 {
		t.Fatal("leader record changed by the flood")
	}
	nonLeader := (leader + 3) % 4
	ne, nev := run(nonLeader)
	if len(nev) != 0 {
		t.Fatalf("saturated non-leader produced %d evidence outputs, want 0", len(nev))
	}
	if b := ne.sideVoteViewFor(1, nil, false); b == nil || b.verifies != sideVerifyCap(setup.vs.Len()) {
		t.Fatal("non-leader side record not saturated")
	}
}

// Across an epoch boundary the closing view's record keeps the closing set
// (a late pair signed with the old key is proven) while the new view uses
// the new set.
func TestNonLeaderSideRecordEpochBoundary(t *testing.T) {
	setup := newTestSetup(t, 4)
	// epochLength 2: views 1-2 are epoch 0, view 3 starts epoch 1.
	var me ValidatorIndex
	for i := 0; i < 4; i++ {
		if LeaderForView(2, setup.vs) != ValidatorIndex(i) && LeaderForView(3, setup.vs) != ValidatorIndex(i) {
			me = ValidatorIndex(i)
			break
		}
	}
	e, out := newEpochTestEngine(t, setup, int(me), 2)
	if err := e.advanceToView(2); err != nil {
		t.Fatal(err)
	}
	var v ValidatorIndex
	for i := 0; i < 4; i++ {
		if ValidatorIndex(i) != me {
			v = ValidatorIndex(i)
			break
		}
	}
	// V rotates its key at the boundary; the members and their order stay.
	newKey := newStagedValidatorSet(t, 1, 0x90)
	staged := append([]ValidatorInfo(nil), setup.validators...)
	staged[v] = ValidatorInfo{Address: setup.validators[v].Address, PublicKey: newKey[0].PublicKey}
	e.epochManager.StageNextEpoch(staged, 1)

	_ = e.ProcessEvent(sideEvent(e, setup, false, 2, v, v, sideHash(1), "Q"))
	if err := e.advanceToView(3); err != nil {
		t.Fatal(err)
	}
	if e.epochManager.CurrentEpoch() != 1 || e.isLeader(e.myIndex, 3, e.validatorSet()) {
		t.Fatal("boundary did not activate the staged set with this node as a non-leader")
	}
	b2 := e.sideVoteViewFor(2, nil, false)
	if b2 == nil || b2.vs == e.validatorSet() {
		t.Fatal("closing view's record does not keep the closing set")
	}
	// Late H2 for view 2 with V's old key: proven against the closing set.
	_ = e.ProcessEvent(sideEvent(e, setup, false, 2, v, v, sideHash(2), "Q"))
	if ev := sideEvidence(t, out); len(ev) != 1 || ev[0].View != 2 {
		t.Fatalf("late pair across the boundary: %d evidence outputs, want 1", len(ev))
	}
	// In view 3 V's old key no longer verifies: the new set is used.
	_ = e.ProcessEvent(sideEvent(e, setup, false, 3, v, v, sideHash(1), "Q"))
	_ = e.ProcessEvent(sideEvent(e, setup, false, 3, v, v, sideHash(2), "Q"))
	if ev := sideEvidence(t, out); len(ev) != 0 {
		t.Fatal("old-key pair proven against the new set")
	}
	if b3 := e.sideVoteViewFor(3, nil, false); b3 == nil || b3.vs != e.validatorSet() {
		t.Fatal("new view's record does not use the new set")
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
		if len(e.sideVoteViews) > lateVoteWindow {
			t.Fatalf("%d side views kept at view %d", len(e.sideVoteViews), view)
		}
	}
	for _, b := range e.sideVoteViews {
		if b.view+lateVoteWindow < e.CurrentView() {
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

// S2 (review of add0f100c): V's own key flooded with conflicting forgeries
// past the cap keeps V's genuine first copy, verified, and emits nothing.
func TestNonLeaderCapKeepsFloodedKeysRoot(t *testing.T) {
	for _, commit := range []bool{false, true} {
		setup, e, out, v := nonLeaderEngine(t)
		forger := (v + 1) % 4
		_ = e.ProcessEvent(sideEvent(e, setup, commit, 1, v, v, sideHash(1), "Q"))
		capN := sideVerifyCap(setup.vs.Len())
		floodSide(e, setup, commit, 1, v, forger, 0x20, 2*capN, "P", "Q", "R")
		b := e.sideVoteViewFor(1, nil, false)
		if b.verifies != capN {
			t.Fatalf("commit=%v: %d verifies, want the cap %d", commit, b.verifies, capN)
		}
		book := b.prepare
		if commit {
			book = b.commit
		}
		ent := book[v]
		if ent == nil || len(ent.roots) != 1 || ent.roots[0].hash != sideHash(1) || !ent.roots[0].verified {
			t.Fatalf("commit=%v: V's genuine root lost or unverified: %+v", commit, ent)
		}
		if len(sideEvidence(t, out)) != 0 {
			t.Fatalf("commit=%v: forgeries produced evidence", commit)
		}
	}
}

// S2: with the cap already spent, V's genuine first copy still fills the
// empty slot, and a genuine H2 neither verifies nor drops it.
func TestNonLeaderCapSpentBeforeGenuineFirst(t *testing.T) {
	setup, e, out, v := nonLeaderEngine(t)
	forger := (v + 1) % 4
	other := (v + 2) % 4
	capN := sideVerifyCap(setup.vs.Len())
	floodSide(e, setup, false, 1, other, forger, 0x20, 4*capN, "P")
	b := e.sideVoteViewFor(1, nil, false)
	if b.verifies != capN {
		t.Fatalf("%d verifies, want the cap %d", b.verifies, capN)
	}
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(1), "Q"))
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(2), "Q"))
	ent := b.prepare[v]
	if ent == nil || len(ent.roots) != 1 || ent.roots[0].hash != sideHash(1) || ent.roots[0].verified {
		t.Fatalf("genuine first copy not kept unverified in its slot: %+v", ent)
	}
	if e.sideVoteVerifies != uint64(capN) || len(sideEvidence(t, out)) != 0 {
		t.Fatal("verified past the cap")
	}
}

// S1: the engine-wide bucket refills at most once per max(view advance,
// sideVerifyRefill), so a burst of view advances does not multiply the
// per-view cap.
func TestNonLeaderSideBucketBurstOfAdvances(t *testing.T) {
	setup, e, _, v := nonLeaderEngine(t)
	clock := time.Now()
	e.sideBucket.now = func() time.Time { return clock }
	forger := (v + 1) % 4
	capN := sideVerifyCap(setup.vs.Len())
	view := ViewNumber(1)
	for i := 0; i < 20; i++ {
		if !e.isLeader(e.myIndex, view, setup.vs) {
			floodSide(e, setup, false, view, v, forger, 0x20, 2*capN, "P")
		}
		view++
		if err := e.advanceToView(view); err != nil {
			t.Fatal(err)
		}
	}
	if e.sideVoteVerifies != uint64(capN) {
		t.Fatalf("%d verifies over 20 advances in no time, want the bucket %d", e.sideVoteVerifies, capN)
	}
	clock = clock.Add(sideVerifyRefill)
	before := e.sideVoteVerifies
	w := nextNonLedView(t, e, setup, view)
	if err := e.advanceToView(w); err != nil {
		t.Fatal(err)
	}
	floodSide(e, setup, false, w, v, forger, 0x20, 2*capN, "P")
	if got := e.sideVoteVerifies - before; got == 0 || got > uint64(capN) {
		t.Fatalf("%d verifies after the refill window, want 1..%d", got, capN)
	}
}

// N3: the exact pruning edge. A late pair at current-lateVoteWindow is
// proven; one at current-lateVoteWindow-1 is not checked.
func TestNonLeaderSideRecordPruneEdge(t *testing.T) {
	setup, e, out, v := nonLeaderEngine(t)
	x := ViewNumber(2)
	for e.isLeader(e.myIndex, x, setup.vs) || e.isLeader(e.myIndex, x-1, setup.vs) {
		x++
	}
	c := x + lateVoteWindow
	for view := ViewNumber(2); view <= c; view++ {
		if err := e.advanceToView(view); err != nil {
			t.Fatal(err)
		}
	}
	if e.sideVoteViewFor(x-1, nil, false) != nil {
		t.Fatalf("view %d kept at view %d", x-1, c)
	}
	if e.sideVoteViewFor(x, nil, false) == nil {
		t.Fatalf("view %d dropped at view %d", x, c)
	}
	_ = e.ProcessEvent(sideEvent(e, setup, false, x-1, v, v, sideHash(1), "Q"))
	_ = e.ProcessEvent(sideEvent(e, setup, false, x-1, v, v, sideHash(2), "Q"))
	if e.sideVoteVerifies != 0 || len(sideEvidence(t, out)) != 0 {
		t.Fatal("a late pair past the window was checked")
	}
	_ = e.ProcessEvent(sideEvent(e, setup, false, x, v, v, sideHash(1), "Q"))
	_ = e.ProcessEvent(sideEvent(e, setup, false, x, v, v, sideHash(2), "Q"))
	if ev := sideEvidence(t, out); len(ev) != 1 || ev[0].View != x {
		t.Fatalf("late pair at the window edge: %d evidence outputs, want 1", len(ev))
	}
}

// N2: a signature of the wrong length is never stored or verified.
func TestNonLeaderSideRejectsBadSignatureLength(t *testing.T) {
	setup, e, _, v := nonLeaderEngine(t)
	ev := sideEvent(e, setup, false, 1, v, v, sideHash(1), "P")
	ev.Msg.Payload.(*Vote).Signature = make([]byte, 4096)
	_ = e.ProcessEvent(ev)
	if b := e.sideVoteViewFor(1, nil, false); b != nil && b.prepare[v] != nil {
		t.Fatal("an oversized signature was stored")
	}
}

// F2a: time alone does not refill the bucket; a view advance is needed too.
func TestNonLeaderSideBucketNoRefillWithoutAdvance(t *testing.T) {
	setup, e, _, v := nonLeaderEngine(t)
	clock := time.Now()
	e.sideBucket.now = func() time.Time { return clock }
	forger := (v + 1) % 4
	other := (v + 2) % 4
	capN := sideVerifyCap(setup.vs.Len())
	w := nextNonLedView(t, e, setup, 1)
	if err := e.advanceToView(w); err != nil {
		t.Fatal(err)
	}
	// Drain the bucket through the late record of view 1.
	floodSide(e, setup, false, 1, v, forger, 0x20, 2*capN, "P")
	if e.sideVoteVerifies != uint64(capN) {
		t.Fatalf("%d verifies, want the bucket %d", e.sideVoteVerifies, capN)
	}
	// Well past the refill interval, still in view w: no refill.
	clock = clock.Add(10 * sideVerifyRefill)
	floodSide(e, setup, false, w, other, forger, 0x20, 2*capN, "P")
	if e.sideVoteVerifies != uint64(capN) {
		t.Fatalf("%d verifies after time without a view advance, want %d", e.sideVoteVerifies, capN)
	}
	if b := e.sideVoteViewFor(w, nil, false); b == nil || b.verifies != 0 {
		t.Fatal("the current view verified without a refill")
	}
	// A view advance after the interval refills it.
	x := nextNonLedView(t, e, setup, w)
	if err := e.advanceToView(x); err != nil {
		t.Fatal(err)
	}
	floodSide(e, setup, false, x, other, forger, 0x20, 4, "P")
	if e.sideVoteVerifies == uint64(capN) {
		t.Fatal("no refill after the interval and a view advance")
	}
}

// F2b: one late record collecting tokens over several refills never spends
// more than its own per-view cap.
func TestNonLeaderSideLateRecordKeepsPerViewCap(t *testing.T) {
	setup, e, _, v := nonLeaderEngine(t)
	clock := time.Now()
	e.sideBucket.now = func() time.Time { return clock }
	forger := (v + 1) % 4
	other := (v + 2) % 4
	capN := sideVerifyCap(setup.vs.Len())
	late := e.sideVoteViewFor(1, setup.vs, true)
	view := ViewNumber(1)
	for round := 0; round < 5; round++ {
		clock = clock.Add(sideVerifyRefill)
		view = nextNonLedView(t, e, setup, view)
		if view-1 > lateVoteWindow {
			t.Fatalf("view %d left the late window of view 1", view)
		}
		if err := e.advanceToView(view); err != nil {
			t.Fatal(err)
		}
		// The current view takes 16 tokens, leaving 8 for the late record.
		floodSide(e, setup, false, view, other, forger, 0x20, 16, "P")
		floodSide(e, setup, true, 1, v, forger, 0x40, 2*capN, "P")
		if late.verifies > capN {
			t.Fatalf("round %d: late record spent %d verifies, cap %d", round, late.verifies, capN)
		}
	}
	if late.verifies != capN {
		t.Fatalf("late record spent %d verifies over the refills, want exactly its cap %d", late.verifies, capN)
	}
}
