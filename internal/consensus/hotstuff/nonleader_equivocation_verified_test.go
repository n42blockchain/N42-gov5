// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
)

// Amendment 1 to the flood-phase2 ruling, point 2: with the consensus
// gossip guard on, copies the guard verified (ConsensusEvent.Verified) need
// no second pairing and are outside the non-leader side record's bound.

// verifiedSideEngine is nonLeaderEngine in profile-1 mode, the only mode in
// which the gossip guard runs and its flag is honoured.
func verifiedSideEngine(t *testing.T) (*testSetup, *ConsensusEngine, chan EngineOutput, ValidatorIndex) {
	t.Helper()
	setup, e, out, v := nonLeaderEngine(t)
	e.SetProfile1(setup.vs)
	return setup, e, out, v
}

// verifiedSideEvent is sideEvent carrying the gossip guard's verified flag.
func verifiedSideEvent(e *ConsensusEngine, setup *testSetup, commit bool, view ViewNumber, voter, signer ValidatorIndex, h byte, from string) ConsensusEvent {
	ev := sideEvent(e, setup, commit, view, voter, signer, sideHash(h), from)
	ev.Verified = true
	return ev
}

// saturateSide spends the view's cap and the engine-wide bucket with
// forged conflicting copies naming other, relayed by many peers.
func saturateSide(t *testing.T, e *ConsensusEngine, setup *testSetup, commit bool, view ViewNumber, other, forger ValidatorIndex) {
	t.Helper()
	capN := sideVerifyCap(setup.vs.Len())
	floodSide(e, setup, commit, view, other, forger, 0x20, 4*capN, "P1", "P2", "P3")
	b := e.sideVoteViewFor(view, nil, false)
	if b == nil || b.verifies != capN || e.sideVoteVerifies != uint64(capN) {
		t.Fatalf("saturation: %d verifies, want the cap %d", e.sideVoteVerifies, capN)
	}
	if e.sideBucket.tokens != 0 {
		t.Fatalf("saturation: bucket holds %d tokens, want 0", e.sideBucket.tokens)
	}
}

// Guard on: a forger saturating the bound does not stop a pair of verified
// copies from becoming evidence, and the pair costs no pairing.
func TestNonLeaderVerifiedPairPastSaturatedBound(t *testing.T) {
	for _, commit := range []bool{false, true} {
		setup, e, out, v := verifiedSideEngine(t)
		forger := (v + 1) % 4
		other := (v + 2) % 4
		saturateSide(t, e, setup, commit, 1, other, forger)
		spent := e.sideVoteVerifies
		_ = e.ProcessEvent(verifiedSideEvent(e, setup, commit, 1, v, v, 1, "Q"))
		_ = e.ProcessEvent(verifiedSideEvent(e, setup, commit, 1, v, v, 2, "R"))
		ev := sideEvidence(t, out)
		if len(ev) != 1 {
			t.Fatalf("commit=%v: %d evidence outputs past the saturated bound, want 1", commit, len(ev))
		}
		assertSidePair(t, setup, ev[0], commit, 1, v)
		if e.sideVoteVerifies != spent {
			t.Fatalf("commit=%v: verified pair spent %d verifications", commit, e.sideVoteVerifies-spent)
		}
	}
}

// Guard off (no flag): the same scenario is unchanged, the stated limit of
// amendment 1 point 1: past the bound the pair is not proven on a
// non-leader.
func TestNonLeaderUnverifiedPairPastSaturatedBound(t *testing.T) {
	for _, commit := range []bool{false, true} {
		setup, e, out, v := verifiedSideEngine(t)
		forger := (v + 1) % 4
		other := (v + 2) % 4
		saturateSide(t, e, setup, commit, 1, other, forger)
		spent := e.sideVoteVerifies
		_ = e.ProcessEvent(sideEvent(e, setup, commit, 1, v, v, sideHash(1), "Q"))
		_ = e.ProcessEvent(sideEvent(e, setup, commit, 1, v, v, sideHash(2), "R"))
		if ev := sideEvidence(t, out); len(ev) != 0 {
			t.Fatalf("commit=%v: %d evidence outputs past the bound without the flag, want 0", commit, len(ev))
		}
		if e.sideVoteVerifies != spent {
			t.Fatal("verified past the bound")
		}
		b := e.sideVoteViewFor(1, nil, false)
		book := b.prepare
		if commit {
			book = b.commit
		}
		if ent := book[v]; ent == nil || len(ent.roots) != 1 || ent.roots[0].verified {
			t.Fatalf("commit=%v: first copy not kept unverified: %+v", commit, ent)
		}
	}
}

// A verified copy of a recorded, unverified root marks it verified without
// a pairing; one with other signature bytes replaces the forged record.
func TestNonLeaderVerifiedCopyMarksRoot(t *testing.T) {
	setup, e, out, v := verifiedSideEngine(t)
	forger := (v + 1) % 4
	// Same bytes: the unverified first becomes verified.
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(1), "Q"))
	_ = e.ProcessEvent(verifiedSideEvent(e, setup, false, 1, v, v, 1, "R"))
	b := e.sideVoteViewFor(1, nil, false)
	if r := b.prepare[v].roots[0]; !r.verified || r.hash != sideHash(1) {
		t.Fatalf("recorded root not marked verified: %+v", r)
	}
	// Other bytes: a forged first is replaced by the verified copy.
	_ = e.ProcessEvent(sideEvent(e, setup, true, 1, v, forger, sideHash(1), "P"))
	_ = e.ProcessEvent(verifiedSideEvent(e, setup, true, 1, v, v, 1, "R"))
	r := b.commit[v].roots[0]
	pk := setup.pubKeys[v]
	if !r.verified || !VerifyBLSSignature(r.sig, pk, e.commitSigningMessage(1, sideHash(1))) {
		t.Fatalf("forged first not replaced by the verified copy: %+v", r)
	}
	if e.sideVoteVerifies != 0 {
		t.Fatalf("%d pairings, want none", e.sideVoteVerifies)
	}
	// A verified first and an unverified genuine second: one pairing (the
	// second), evidence.
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, v, sideHash(2), "Q"))
	if ev := sideEvidence(t, out); len(ev) != 1 || e.sideVoteVerifies != 1 {
		t.Fatalf("%d evidence outputs after %d pairings, want 1 after 1", len(ev), e.sideVoteVerifies)
	}
}

// With the bound spent, a verified copy takes an unverified (forged) first's
// slot, and the genuine other root arriving verified is evidence. A forged
// copy arriving after a verified root never displaces it.
func TestNonLeaderVerifiedCopyDisplacesUnverifiedFirst(t *testing.T) {
	setup, e, out, v := verifiedSideEngine(t)
	forger := (v + 1) % 4
	other := (v + 2) % 4
	// The forger's copy of V comes first (not by gossip: no flag).
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, forger, sideHash(9), "P"))
	saturateSide(t, e, setup, false, 1, other, forger)
	spent := e.sideVoteVerifies
	_ = e.ProcessEvent(verifiedSideEvent(e, setup, false, 1, v, v, 1, "Q"))
	b := e.sideVoteViewFor(1, nil, false)
	if r := b.prepare[v].roots[0]; !r.verified || r.hash != sideHash(1) {
		t.Fatalf("verified copy did not take the unverified first's slot: %+v", r)
	}
	// A later forgery of another root changes nothing.
	_ = e.ProcessEvent(sideEvent(e, setup, false, 1, v, forger, sideHash(8), "P"))
	if r := b.prepare[v].roots[0]; !r.verified || r.hash != sideHash(1) {
		t.Fatalf("verified root displaced: %+v", r)
	}
	_ = e.ProcessEvent(verifiedSideEvent(e, setup, false, 1, v, v, 2, "R"))
	ev := sideEvidence(t, out)
	if len(ev) != 1 {
		t.Fatalf("%d evidence outputs, want 1", len(ev))
	}
	assertSidePair(t, setup, ev[0], false, 1, v)
	if e.sideVoteVerifies != spent {
		t.Fatalf("%d pairings past the bound", e.sideVoteVerifies-spent)
	}
}

// Late copies (a view this node did not lead and has left) and future
// copies replayed from the buffer keep the flag.
func TestNonLeaderVerifiedFlagLateAndFuture(t *testing.T) {
	setup, e, out, v := verifiedSideEngine(t)
	forger := (v + 1) % 4
	other := (v + 2) % 4
	saturateSide(t, e, setup, true, 1, other, forger)
	_ = e.ProcessEvent(verifiedSideEvent(e, setup, true, 1, v, v, 1, "Q"))
	if err := e.advanceToView(2); err != nil {
		t.Fatal(err)
	}
	_ = e.ProcessEvent(verifiedSideEvent(e, setup, true, 1, v, v, 2, "Q"))
	ev := sideEvidence(t, out)
	if len(ev) != 1 {
		t.Fatalf("%d late evidence outputs, want 1", len(ev))
	}
	assertSidePair(t, setup, ev[0], true, 1, v)

	w := nextNonLedView(t, e, setup, e.CurrentView())
	_ = e.ProcessEvent(verifiedSideEvent(e, setup, false, w, v, v, 1, "P"))
	// A byte-identical unflagged copy (another path) does not clear it.
	_ = e.ProcessEvent(sideEvent(e, setup, false, w, v, v, sideHash(1), "R"))
	if len(e.futureMsgBuffer) != 1 || !e.futureMsgBuffer[0].gossipVerified {
		t.Fatalf("future buffer %+v, want one flagged vote", e.futureMsgBuffer)
	}
	if err := e.advanceToView(w); err != nil {
		t.Fatal(err)
	}
	b := e.sideVoteViewFor(w, nil, false)
	if b == nil || b.prepare[v] == nil || !b.prepare[v].roots[0].verified {
		t.Fatal("replayed vote lost the guard's flag")
	}
}

// An unflagged copy buffered first is upgraded by a byte-identical flagged
// one.
func TestFutureBufferUpgradesToVerifiedFlag(t *testing.T) {
	setup, e, _, v := verifiedSideEngine(t)
	w := nextNonLedView(t, e, setup, 1)
	_ = e.ProcessEvent(sideEvent(e, setup, false, w, v, v, sideHash(1), "R"))
	_ = e.ProcessEvent(verifiedSideEvent(e, setup, false, w, v, v, 1, "P"))
	if len(e.futureMsgBuffer) != 1 || !e.futureMsgBuffer[0].gossipVerified || e.futureMsgBuffer[0].from != "R" {
		t.Fatalf("future buffer %+v, want the first copy, flagged", e.futureMsgBuffer)
	}
}

// Without a profile-1 set the guard does not run, and a flag (which nothing
// would set) is not honoured.
func TestNonLeaderVerifiedFlagNeedsProfile1(t *testing.T) {
	setup, e, out, v := nonLeaderEngine(t)
	forger := (v + 1) % 4
	other := (v + 2) % 4
	saturateSide(t, e, setup, false, 1, other, forger)
	_ = e.ProcessEvent(verifiedSideEvent(e, setup, false, 1, v, v, 1, "Q"))
	_ = e.ProcessEvent(verifiedSideEvent(e, setup, false, 1, v, v, 2, "R"))
	if ev := sideEvidence(t, out); len(ev) != 0 {
		t.Fatalf("%d evidence outputs from a flag outside profile 1, want 0", len(ev))
	}
}
