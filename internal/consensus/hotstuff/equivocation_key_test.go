// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

func loadEvidence(t *testing.T, db kv.RwDB) []EquivocationRecord {
	t.Helper()
	var recs []EquivocationRecord
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		var err error
		recs, err = LoadEquivocationEvidence(tx)
		return err
	}); err != nil {
		t.Fatalf("LoadEquivocationEvidence: %v", err)
	}
	return recs
}

// TestEquivocationEvidence_KindsDoNotOverwrite: vote and commit-vote evidence
// for one (view, validator) both persist and both read back.
func TestEquivocationEvidence_KindsDoNotOverwrite(t *testing.T) {
	db := memdb.NewTestDB(t)
	vote1, vote2 := types.Hash{0x11}, types.Hash{0x12}
	cv1, cv2 := types.Hash{0x21}, types.Hash{0x22}
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := SaveEquivocationEvidence(tx, 7, 2, EvidenceKindVote, vote1, vote2); err != nil {
			return err
		}
		return SaveEquivocationEvidence(tx, 7, 2, EvidenceKindCommitVote, cv1, cv2)
	}); err != nil {
		t.Fatalf("save: %v", err)
	}

	recs := loadEvidence(t, db)
	if len(recs) != 2 {
		t.Fatalf("want 2 records, got %+v", recs)
	}
	byKind := map[string]EquivocationRecord{}
	for _, r := range recs {
		if r.View != 7 || r.Validator != 2 {
			t.Fatalf("wrong view/validator: %+v", r)
		}
		byKind[r.Kind] = r
	}
	if r := byKind[EvidenceKindVote]; r.PrevHash != vote1 || r.NewHash != vote2 {
		t.Fatalf("vote evidence wrong: %+v", r)
	}
	if r := byKind[EvidenceKindCommitVote]; r.PrevHash != cv1 || r.NewHash != cv2 {
		t.Fatalf("commit-vote evidence wrong: %+v", r)
	}

	// One validator with two records is slashed (and counted) once; both
	// records are consumed.
	setup := newTestSetup(t, 4)
	se := NewSlashingExecutor(db, func() *ValidatorSet { return setup.vs })
	n, err := se.ProcessPendingSlashing(context.Background())
	if err != nil {
		t.Fatalf("ProcessPendingSlashing: %v", err)
	}
	if n != 1 {
		t.Fatalf("slashed count = %d, want 1", n)
	}
	if left := loadEvidence(t, db); len(left) != 0 {
		t.Fatalf("records not cleared: %+v", left)
	}
}

// TestEquivocationEvidence_LegacyKeyReadable: an entry written directly under
// the pre-kind key equivocation/<view>/<validator> reads back with an empty
// Kind, next to (and before) a current-format entry for the same pair, and
// ClearEquivocationEvidence with an empty kind removes only it.
func TestEquivocationEvidence_LegacyKeyReadable(t *testing.T) {
	db := memdb.NewTestDB(t)
	legacy1, legacy2 := types.Hash{0x31}, types.Hash{0x32}
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		val := append(append([]byte{}, legacy1[:]...), legacy2[:]...)
		if err := tx.Put(modules.HotStuffState, []byte("equivocation/5/3"), val); err != nil {
			return err
		}
		// Malformed keys under the prefix are skipped.
		if err := tx.Put(modules.HotStuffState, []byte("equivocation/x/3"), val); err != nil {
			return err
		}
		if err := tx.Put(modules.HotStuffState, []byte("equivocation/5/3/"), val); err != nil {
			return err
		}
		return SaveEquivocationEvidence(tx, 5, 3, EvidenceKindProposal, types.Hash{0x41}, types.Hash{0x42})
	}); err != nil {
		t.Fatalf("save: %v", err)
	}

	recs := loadEvidence(t, db)
	if len(recs) != 2 {
		t.Fatalf("want 2 records, got %+v", recs)
	}
	if r := recs[0]; r.Kind != "" || r.View != 5 || r.Validator != 3 || r.PrevHash != legacy1 || r.NewHash != legacy2 {
		t.Fatalf("legacy record wrong: %+v", r)
	}
	if r := recs[1]; r.Kind != EvidenceKindProposal || r.View != 5 || r.Validator != 3 {
		t.Fatalf("current record wrong: %+v", r)
	}

	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		return ClearEquivocationEvidence(tx, 5, 3, "")
	}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	recs = loadEvidence(t, db)
	if len(recs) != 1 || recs[0].Kind != EvidenceKindProposal {
		t.Fatalf("clearing the legacy key must leave the current entry: %+v", recs)
	}
}

// TestEquivocationEvidence_EmptyKindNotLegacy: evidence saved without a kind
// goes to the "unknown" key, never the legacy key.
func TestEquivocationEvidence_EmptyKindNotLegacy(t *testing.T) {
	db := memdb.NewTestDB(t)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := SaveEquivocationEvidence(tx, 1, 1, "", types.Hash{1}, types.Hash{2}); err != nil {
			return err
		}
		if err := SaveEquivocationEvidence(tx, 1, 1, "a/b", types.Hash{1}, types.Hash{2}); err == nil {
			t.Fatal("kind with '/' must be rejected")
		}
		return nil
	}); err != nil {
		t.Fatalf("save: %v", err)
	}
	recs := loadEvidence(t, db)
	if len(recs) != 1 || recs[0].Kind != equivocationUnknownKind {
		t.Fatalf("want one unknown-kind record, got %+v", recs)
	}
}

// TestEquivocationStore_DedupUnorderedPair: the JSONL store records a pair
// once whatever its arrival order, and keeps the stored entry's order.
func TestEquivocationStore_DedupUnorderedPair(t *testing.T) {
	s := NewEquivocationStore(8)
	a, b := types.Hash{0xaa}, types.Hash{0x0b}
	mk := func(kind string, h1, h2 types.Hash, s1, s2 byte) EngineOutput {
		return EngineOutput{View: 4, Validator: 1, EvidenceKind: kind, Hash1: h1, Hash2: h2,
			Msg1: []byte{s1}, Sig1: []byte{s1}, Msg2: []byte{s2}, Sig2: []byte{s2}, PublicKey: []byte{9}}
	}
	if !s.RecordOutput(mk(EvidenceKindVote, a, b, 1, 2)) {
		t.Fatal("first record must store")
	}
	if s.RecordOutput(mk(EvidenceKindVote, b, a, 2, 1)) {
		t.Fatal("swapped pair must be a duplicate")
	}
	if !s.RecordOutput(mk(EvidenceKindCommitVote, b, a, 2, 1)) {
		t.Fatal("another kind must store")
	}
	r := s.Report()
	if r.Total != 2 || len(r.Evidence) != 2 {
		t.Fatalf("report wrong: %+v", r)
	}
	first := r.Evidence[0]
	if first.Hash1 != evHex(a[:]) || first.Hash2 != evHex(b[:]) ||
		first.First.Signed != "0x01" || first.First.Signature != "0x01" ||
		first.Second.Signed != "0x02" || first.Second.Signature != "0x02" {
		t.Fatalf("stored entry must keep arrival order: %+v", first)
	}
	second := r.Evidence[1]
	if second.Hash1 != evHex(b[:]) || second.First.Signature != "0x02" {
		t.Fatalf("stored entry must keep arrival order: %+v", second)
	}
}

// TestEquivocationEvidence_LegacyThroughExecutor: a legacy record and a
// proposal record for one validator both go through ProcessPendingSlashing;
// both keys are deleted and the validator is counted once.
func TestEquivocationEvidence_LegacyThroughExecutor(t *testing.T) {
	db := memdb.NewTestDB(t)
	setup := newTestSetup(t, 4)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		val := make([]byte, 64)
		val[0], val[32] = 0x51, 0x52
		if err := tx.Put(modules.HotStuffState, []byte("equivocation/6/1"), val); err != nil {
			return err
		}
		return SaveEquivocationEvidence(tx, 6, 1, EvidenceKindProposal, types.Hash{0x61}, types.Hash{0x62})
	}); err != nil {
		t.Fatalf("save: %v", err)
	}

	se := NewSlashingExecutor(db, func() *ValidatorSet { return setup.vs })
	n, err := se.ProcessPendingSlashing(context.Background())
	if err != nil {
		t.Fatalf("ProcessPendingSlashing: %v", err)
	}
	if n != 1 {
		t.Fatalf("slashed count = %d, want 1", n)
	}
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		for _, k := range []string{"equivocation/6/1", "equivocation/6/1/proposal"} {
			v, err := tx.GetOne(modules.HotStuffState, []byte(k))
			if err != nil {
				return err
			}
			if v != nil {
				t.Fatalf("key %s not cleared", k)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("read back: %v", err)
	}
}

// TestEquivocationEvidence_NonCanonicalKeySkipped: keys that do not
// round-trip (leading zeros, explicit sign) are skipped by the loader, so
// the executor neither slashes on them nor deletes a different key.
func TestEquivocationEvidence_NonCanonicalKeySkipped(t *testing.T) {
	for _, k := range []string{"equivocation/05/3", "equivocation/5/03", "equivocation/05/3/vote", "equivocation/+5/3"} {
		if _, _, _, ok := parseEquivocationKey(k); ok {
			t.Fatalf("non-canonical key %q must not parse", k)
		}
	}

	db := memdb.NewTestDB(t)
	setup := newTestSetup(t, 4)
	val := make([]byte, 64)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := tx.Put(modules.HotStuffState, []byte("equivocation/05/3"), val); err != nil {
			return err
		}
		// The canonical twin must survive: it is not what the bad key names.
		return tx.Put(modules.HotStuffState, []byte("equivocation/5/3/vote"), val)
	}); err != nil {
		t.Fatalf("save: %v", err)
	}
	recs := loadEvidence(t, db)
	if len(recs) != 1 || recs[0].Kind != EvidenceKindVote {
		t.Fatalf("want only the canonical record, got %+v", recs)
	}

	se := NewSlashingExecutor(db, func() *ValidatorSet { return setup.vs })
	if _, err := se.ProcessPendingSlashing(context.Background()); err != nil {
		t.Fatalf("ProcessPendingSlashing: %v", err)
	}
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		v, err := tx.GetOne(modules.HotStuffState, []byte("equivocation/05/3"))
		if err != nil {
			return err
		}
		if v == nil {
			t.Fatal("non-canonical key must be left untouched")
		}
		return nil
	}); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if left := loadEvidence(t, db); len(left) != 0 {
		t.Fatalf("canonical record not cleared: %+v", left)
	}
}
