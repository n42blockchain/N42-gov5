// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Journal compatibility across v1.3 (pin 9d2c521a) and v1.4. The v1.4
// record appends tcLen(4) + tc + jcLen(4) + jc after the AM43 vote floor;
// the pin's decodeConsensusStateV2 reads up to the vote floor and ignores
// what follows (its "rest >= 9" case), so a v1.4 record loads on the pin
// with every pre-v1.4 field intact and the entry TC and JC dropped. The pin
// was checked against the bytes this test dumps (N42_V14_JOURNAL_DUMP).
// testdata/v13_pin_journal_record.hex is a record the pin itself wrote;
// v1.4 loads it with no entry certificates.

package hotstuff

import (
	"bytes"
	"context"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

// downgradeState is the journal state both clients write in this test
// (fixed keys, so the bytes are reproducible): view 9, lock QC(7),
// committed QC(6), timed out in 9, vote floor 4.
func downgradeState(t *testing.T, setup *testSetup) *ConsensusState {
	t.Helper()
	h7, h6 := types.Hash{0x07}, types.Hash{0x06}
	return &ConsensusState{
		View: 9, ConsecutiveTimeouts: 2,
		LastVotedView: 8, LastVotedHash: types.Hash{0x08},
		LastCommitVotedView: 7, LastCommitVotedHash: h7,
		LockedQC:           p1QC(t, setup.keys, setup.vs, 7, h7, H2V4VoteSigningMessage(p1TestIdentity, 7, h7), 0, 1, 2),
		LastCommittedQC:    p1QC(t, setup.keys, setup.vs, 6, h6, H2V4CommitSigningMessage(p1TestIdentity, 6, h6, types.Hash{}), 0, 1, 2),
		HighestTimeoutView: 9,
		VoteFloor:          4,
	}
}

func journalRaw(t *testing.T, st *ConsensusState) []byte {
	t.Helper()
	db := memdb.NewTestDB(t)
	var raw []byte
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := SaveConsensusState(tx, st); err != nil {
			return err
		}
		v, err := tx.GetOne(modules.HotStuffState, hotstuffStateKey)
		raw = append([]byte(nil), v...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return raw
}

func journalDecode(t *testing.T, raw []byte) *ConsensusState {
	t.Helper()
	if !bytes.HasPrefix(raw, consensusStateMagicV2) {
		t.Fatal("not a v2 record")
	}
	st, err := decodeConsensusStateV2(raw)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// TestJournalDowngradeV14RecordIsPinPrefixed: the v1.4 record with an entry
// TC and JC is the pin-layout record of the same state followed only by the
// entry-certificate section, so a decoder that stops after the vote floor
// (the pin) reads the same state.
func TestJournalDowngradeV14RecordIsPinPrefixed(t *testing.T) {
	setup := detTestSetup(t, 4)
	plain := downgradeState(t, setup)
	full := *plain
	tc := p1TC(t, setup, 8, plain.LockedQC)
	jc, err := FormJC([]*TimeoutMessage{p1FutureTimeout(setup, 1, 9), p1FutureTimeout(setup, 3, 11)})
	if err != nil {
		t.Fatal(err)
	}
	full.EntryTC, full.EntryJC = &tc, jc

	pinLayout, v14 := journalRaw(t, plain), journalRaw(t, &full)
	if !bytes.HasPrefix(v14, pinLayout) {
		t.Fatal("the v1.4 record does not start with the pin-layout record of the same state")
	}
	tcBytes, _ := encodeTC(&tc)
	jcBytes, _ := EncodeJC(jc)
	if want := len(pinLayout) + 4 + len(tcBytes) + 4 + len(jcBytes); len(v14) != want {
		t.Fatalf("v1.4 record is %d bytes, want %d (pin layout + entry section)", len(v14), want)
	}
	got := journalDecode(t, v14)
	if got.EntryTC == nil || got.EntryTC.View != 8 || got.EntryJC == nil || got.EntryJC.View() != 8 {
		t.Fatalf("v1.4 round trip: tc %+v jc %+v", got.EntryTC, got.EntryJC)
	}
	if path := os.Getenv("N42_V14_JOURNAL_DUMP"); path != "" {
		if err := os.WriteFile(path, []byte(hex.EncodeToString(v14)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestJournalUpgradeLoadsPinRecord: a record the pin wrote loads on v1.4
// with every field and no entry certificates, and equals the record v1.4
// writes for the same state without them.
func TestJournalUpgradeLoadsPinRecord(t *testing.T) {
	raw, err := os.ReadFile("testdata/v13_pin_journal_record.hex")
	if err != nil {
		t.Fatal(err)
	}
	pin, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	setup := detTestSetup(t, 4)
	want := downgradeState(t, setup)
	if v14 := journalRaw(t, want); !bytes.Equal(v14, pin) {
		t.Fatalf("v1.4 writes %d bytes for the pin's state, the pin wrote %d", len(v14), len(pin))
	}
	st := journalDecode(t, pin)
	if st.EntryTC != nil || st.EntryJC != nil {
		t.Fatalf("pin record loads entry certificates %+v / %+v", st.EntryTC, st.EntryJC)
	}
	if st.View != 9 || st.LockedQC.View != 7 || st.LastCommittedQC.View != 6 || st.HighestTimeoutView != 9 ||
		st.VoteFloor != 4 || st.LastVotedView != 8 || st.LastCommitVotedView != 7 {
		t.Fatalf("pin record loads %+v", st)
	}
}

// TestJournalForwardCompatTrailingBytes: a record a later version wrote,
// with unknown fields after the entry section (entry_tc, entry_jc,
// entry_qc), the seal reservation slot and the AM50 marks slot, loads on v1.4 with every field it knows (rolling back from
// that version keeps the journal), while a record cut inside the entry
// section is still refused as corrupt.
func TestJournalForwardCompatTrailingBytes(t *testing.T) {
	setup := detTestSetup(t, 4)
	want := downgradeState(t, setup)
	tc := p1TC(t, setup, 8, want.LockedQC)
	jc, err := FormJC([]*TimeoutMessage{p1FutureTimeout(setup, 1, 9), p1FutureTimeout(setup, 3, 11)})
	if err != nil {
		t.Fatal(err)
	}
	qc := p1QC(t, setup.keys, setup.vs, 10, types.Hash{0x0a}, H2V4VoteSigningMessage(p1TestIdentity, 10, types.Hash{0x0a}), 0, 1, 2)
	want.EntryTC, want.EntryJC, want.EntryQC = &tc, jc, &qc
	v14 := journalRaw(t, want)
	// An empty seal reservation slot, an empty AM50 marks slot, an empty
	// undecided_commit and an empty least_vote_floor (the last field this
	// version knows), then a later
	// version's bytes.
	future := append(append([]byte(nil), v14...), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x01, 0x00, 0x00, 0x00, 0xfe, 0xed, 0xfa, 0xce, 0x07)

	got := journalDecode(t, future)
	tcWant, _ := encodeTC(&tc)
	tcGot, _ := encodeTC(got.EntryTC)
	jcWant, _ := EncodeJC(jc)
	jcGot, _ := EncodeJC(got.EntryJC)
	lockWant, _ := encodeQC(&want.LockedQC)
	lockGot, _ := encodeQC(&got.LockedQC)
	comWant, _ := encodeQC(&want.LastCommittedQC)
	comGot, _ := encodeQC(&got.LastCommittedQC)
	if got.EntryQC == nil {
		t.Fatal("entry_qc lost")
	}
	eqWant, _ := encodeQC(&qc)
	eqGot, _ := encodeQC(got.EntryQC)
	if !bytes.Equal(eqGot, eqWant) {
		t.Fatal("entry_qc differs")
	}
	if got.View != want.View || got.ConsecutiveTimeouts != want.ConsecutiveTimeouts ||
		got.LastVotedView != want.LastVotedView || got.LastVotedHash != want.LastVotedHash ||
		got.LastCommitVotedView != want.LastCommitVotedView || got.LastCommitVotedHash != want.LastCommitVotedHash ||
		got.HighestTimeoutView != want.HighestTimeoutView || got.VoteFloor != want.VoteFloor ||
		got.VoteFloorPending != want.VoteFloorPending ||
		!bytes.Equal(lockGot, lockWant) || !bytes.Equal(comGot, comWant) ||
		!bytes.Equal(tcGot, tcWant) || !bytes.Equal(jcGot, jcWant) {
		t.Fatalf("record with trailing bytes loads %+v", got)
	}
	// Cut inside entry_qc: corrupt, not a later field.
	if _, err := decodeConsensusStateV2(v14[:len(v14)-1]); err == nil {
		t.Fatal("a record cut inside entry_qc loaded")
	}
}

// TestJournalEntryQCIsAnAppendedSlot: entry_qc is appended after entry_jc
// and nothing before it moves, so a reader that knows only entry_tc and
// entry_jc (v1.4 up to b74d12ac) skips it and reads the same entry TC and
// JC, and the pin, which stops at the vote floor, reads the same state.
// With only an entry_qc the section still carries empty entry_tc and
// entry_jc slots.
func TestJournalEntryQCIsAnAppendedSlot(t *testing.T) {
	setup := detTestSetup(t, 4)
	base := downgradeState(t, setup)
	tc := p1TC(t, setup, 8, base.LockedQC)
	jc, err := FormJC([]*TimeoutMessage{p1FutureTimeout(setup, 1, 9), p1FutureTimeout(setup, 3, 11)})
	if err != nil {
		t.Fatal(err)
	}
	qc := p1QC(t, setup.keys, setup.vs, 10, types.Hash{0x0a}, H2V4VoteSigningMessage(p1TestIdentity, 10, types.Hash{0x0a}), 0, 1, 2)
	qcBytes, _ := encodeQC(&qc)

	withTCJC := *base
	withTCJC.EntryTC, withTCJC.EntryJC = &tc, jc
	withAll := withTCJC
	withAll.EntryQC = &qc
	a, b := journalRaw(t, &withTCJC), journalRaw(t, &withAll)
	if !bytes.HasPrefix(b, a) || len(b) != len(a)+4+len(qcBytes) {
		t.Fatalf("entry_qc is not a slot appended after entry_jc: %d -> %d bytes", len(a), len(b))
	}

	onlyQC := *base
	onlyQC.EntryQC = &qc
	pinLayout, c := journalRaw(t, base), journalRaw(t, &onlyQC)
	if !bytes.HasPrefix(c, pinLayout) || len(c) != len(pinLayout)+4+4+4+len(qcBytes) {
		t.Fatalf("entry_qc alone: %d bytes after a %d-byte pin layout", len(c), len(pinLayout))
	}
	st := journalDecode(t, c)
	if st.EntryTC != nil || st.EntryJC != nil || st.EntryQC == nil || st.EntryQC.View != 10 || st.LockedQC.View != 7 {
		t.Fatalf("entry_qc alone loads tc %v jc %v qc %+v lock %d", st.EntryTC, st.EntryJC, st.EntryQC, st.LockedQC.View)
	}
	if path := os.Getenv("N42_V14_JOURNAL_DUMP_QC"); path != "" {
		if err := os.WriteFile(path, []byte(hex.EncodeToString(b)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
