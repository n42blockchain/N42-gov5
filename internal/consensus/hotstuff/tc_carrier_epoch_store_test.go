// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Carrier key resolution across an epoch boundary, the pairing cost of a
// re-sent forged TC, and entry certificates across restarts: valid ones
// survive, invalid ones are dropped per store (chaindata and the
// independent vote store each by their own record).

package hotstuff

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

func quorumIdx(setup *testSetup) []int {
	out := make([]int, setup.vs.QuorumSize())
	for i := range out {
		out[i] = i
	}
	return out
}

// Legacy, epoch length 10, a 5-member set staged for epoch 1 (view 11 on)
// while the node, on the 4-member set, still sits at view 1. A valid
// TC(12) of the new set, carried by a new-set member's validly signed
// timeout or vote, moves the node to view 13 (index 4 is no member of the
// old set; index 1 is, with another key).
func TestCarrierFromNewSetAcrossEpochBoundary(t *testing.T) {
	for _, c := range []struct {
		name   string
		sender int
		kind   string
	}{{"timeout-index4", 4, "timeout"}, {"vote-index1", 1, "vote"}} {
		t.Run(c.name, func(t *testing.T) {
			setup4, setup5 := newTestSetup(t, 4), newTestSetup(t, 5)
			e, _ := newEpochTestEngine(t, setup4, 0, 10)
			e.epochManager.StageNextEpoch(setup5.validators, setup5.f)
			tc := tcvSign(t, setup5, 12, e.timeoutSigningMessage(12), quorumIdx(setup5), nil)
			var msg ConsensusMsg
			h := types.Hash{0x5E}
			if c.kind == "timeout" {
				msg = ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: 13, HighQC: GenesisQC(), Sender: ValidatorIndex(c.sender),
					Signature: setup5.keys[c.sender].Sign(e.timeoutSigningMessage(13)).Marshal(), HighTC: tc}}
			} else {
				msg = ConsensusMsg{Type: MsgVote, Payload: &Vote{View: 13, BlockHash: h, Voter: ValidatorIndex(c.sender),
					Signature: setup5.keys[c.sender].Sign(e.voteSigningMessage(13, h)).Marshal(), HighTC: tc}}
			}
			_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: msg})
			e.mu.Lock()
			view, held := e.roundState.CurrentView(), tcvView(e.roundState.HighestTC())
			e.mu.Unlock()
			if view != 13 || held != 12 {
				t.Fatalf("view %d held TC %d, want view 13 and TC(12)", view, held)
			}
		})
	}
}

// A forged TC re-sent on a validly signed carrier costs no pairing on the
// repeat: the TC check runs first and its failure is remembered (V14-3).
// Measured against the same carrier without a TC.
func TestForgedTCRepeatCostsNoPairing(t *testing.T) {
	for _, p1 := range []bool{true, false} {
		setup := newTestSetup(t, 4)
		_, probe, _ := tcvNode(t, setup, p1)
		q := []int{0, 1, 2}
		for _, view := range []ViewNumber{tcvAtView + 2, tcvTCView} { // advancing, recordable
			forged := tcvSign(t, setup, view, probe.timeoutSigningMessage(view), q, nil)
			forged.AggregateSignature = tcvSign(t, setup, view-1, probe.timeoutSigningMessage(view-1), q, nil).AggregateSignature
			for kind := range tcvCarriers(setup, probe, nil) {
				_, e, _ := tcvNode(t, setup, p1)
				repeatCost := func(tc *TimeoutCertificate) uint64 {
					m := tcvCarriers(setup, e, tc)[kind]
					_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: m})
					before := PairingChecks()
					_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: m})
					return PairingChecks() - before
				}
				bare := repeatCost(nil)
				if got := repeatCost(forged); got != bare {
					t.Fatalf("p1=%v tc %d %s: repeat cost %d pairings, %d without the TC", p1, view, kind, got, bare)
				}
				if held := tcvView(e.roundState.HighestTC()); held != 0 {
					t.Fatalf("forged TC(%d) recorded", held)
				}
			}
		}
	}
}

// Valid entry QC and JC survive a restart, on profile 1 and on a legacy
// chain with an H2-v4 identity.
func TestRestartKeepsValidEntryQCAndJC(t *testing.T) {
	for _, p1 := range []bool{true, false} {
		setup := newTestSetup(t, 4)
		qc := p1VoteQC(t, setup, p1TestIdentity, tcrTCView, types.Hash{0x12})
		jc, err := FormJC([]*TimeoutMessage{p1FutureTimeout(setup, 1, tcrTimedOut), p1FutureTimeout(setup, 3, tcrTimedOut)})
		if err != nil {
			t.Fatal(err)
		}
		base, _ := newTestServiceWithDB(t, setup)
		st := tcrRecord(nil)
		st.EntryQC, st.EntryJC = &qc, jc
		tcrSave(t, base, st)

		s, e, _ := e7aService(t, setup, base)
		e.EnableH2V4(p1TestIdentity)
		if p1 {
			e.SetProfile1(setup.vs)
		}
		if err := s.recoverState(); err != nil {
			t.Fatal(err)
		}
		e.mu.Lock()
		heldQC, heldJC := e.entryQC, e.joinCert
		e.mu.Unlock()
		if heldQC == nil || heldQC.View != tcrTCView || heldJC == nil || heldJC.View() != jc.View() {
			t.Fatalf("p1=%v: held qc %v jc %v, want QC(%d) and JC(%d)", p1, heldQC, heldJC, tcrTCView, jc.View())
		}
		if got := am43Load(t, base); got.EntryQC == nil || got.EntryJC == nil {
			t.Fatalf("p1=%v: record lost qc %v jc %v", p1, got.EntryQC, got.EntryJC)
		}
	}
}

// vsEntryTC rewrites the EntryTC of the consensus record in db.
func vsEntryTC(t *testing.T, db kv.RwDB, tc *TimeoutCertificate) {
	t.Helper()
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		st, err := LoadConsensusState(tx)
		if err != nil {
			return err
		}
		st.EntryTC = tc
		return writeConsensusState(tx, st)
	}); err != nil {
		t.Fatal(err)
	}
}

func vsLoadEntryTC(t *testing.T, db kv.RoDB) ViewNumber {
	t.Helper()
	var v ViewNumber
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		st, err := LoadConsensusState(tx)
		if err == nil && st != nil {
			v = tcvView(st.EntryTC)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return v
}

// The independent vote store: an invalid EntryTC planted only there is
// gone from it (and from chaindata, which the start merges it into) after a
// restart. With a valid lower EntryTC in the vote store and an invalid
// higher one in chaindata, each store is judged by its own record: the
// vote store keeps its valid TC.
func TestRestartDropsEntryTCPerStore(t *testing.T) {
	for _, c := range []struct {
		name                 string
		chaindata, voteStore ViewNumber // 0: none; tcvTCView+5: forged
		wantVS               ViewNumber
	}{
		{"invalid-in-vote-store-only", 0, 12, 0},
		{"valid-lower-in-vote-store", 12, tcvTCView, tcvTCView},
	} {
		t.Run(c.name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			db := memdb.NewTestDB(t)
			path := filepath.Join(t.TempDir(), "votes")
			s, e, _ := prepareVoteStore(t, setup, db, path, true)
			msg := e.timeoutSigningMessage
			q := []int{0, 1, 2}
			valid := tcvSign(t, setup, tcvTCView, msg(tcvTCView), q, nil)
			forged := tcvSign(t, setup, 12, msg(12), q, nil)
			forged.AggregateSignature = valid.AggregateSignature
			pick := func(v ViewNumber) *TimeoutCertificate {
				switch v {
				case 0:
					return nil
				case 12:
					return forged
				}
				return valid
			}
			s.cancel()
			s.closeVoteStore()

			vdb := openTestVoteStore(t, path)
			vsEntryTC(t, vdb, pick(c.voteStore))
			vdb.Close()
			if c.chaindata != 0 {
				vsEntryTC(t, db, pick(c.chaindata))
			}

			s2, e2, _ := prepareVoteStore(t, setup, db, path, true)
			e2.mu.Lock()
			held := tcvView(e2.roundState.HighestTC())
			e2.mu.Unlock()
			if held == 12 {
				t.Fatal("forged entry TC held after the restart")
			}
			if got := vsLoadEntryTC(t, s2.voteDB); got != c.wantVS {
				t.Fatalf("vote store EntryTC %d, want %d", got, c.wantVS)
			}
			if got := vsLoadEntryTC(t, db); got == 12 {
				t.Fatal("chaindata keeps the forged entry TC")
			}
		})
	}
}
