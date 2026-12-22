// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// TestCommittedQCMergePrefersVerifiedCopy pins review finding E: when two
// records hold different certificates for the same committed view and block
// (one copy damaged), the merge keeps the copy that verifies under the
// restart check. Without a check, or when the set is not known exactly, the
// incoming copy is kept as before.
func TestCommittedQCMergePrefersVerifiedCopy(t *testing.T) {
	net := newRSNet(t, 4)
	for v := ViewNumber(1); v <= 6; v++ {
		net.round(v)
	}
	net.stop(rsVictim)
	real := net.record(rsVictim)
	if real.LastCommittedQC.View != 6 {
		t.Fatalf("record C %d", real.LastCommittedQC.View)
	}
	valid := real.LastCommittedQC
	damagedRec := *real
	damagedRec.LastCommittedQC = rsDamage(valid)
	damaged := damagedRec.LastCommittedQC

	check := net.nodes[0].e.committedQCMergeCheck
	if ok, checked := check(&valid); !ok || !checked {
		t.Fatalf("valid C: ok %v checked %v", ok, checked)
	}
	if ok, checked := check(&damaged); ok || !checked {
		t.Fatalf("damaged C: ok %v checked %v", ok, checked)
	}
	unchecked := func(*QuorumCertificate) (bool, bool) { return false, false }

	cases := []struct {
		name             string
		stored, incoming *ConsensusState
		check            committedQCCheck
		want             QuorumCertificate
	}{
		{"damaged incoming, checked: stored valid kept", real, &damagedRec, check, valid},
		{"valid incoming, checked: incoming kept", &damagedRec, real, check, valid},
		{"damaged incoming, no check: incoming kept (unchanged)", real, &damagedRec, nil, damaged},
		{"damaged incoming, set not exact: incoming kept (unchanged)", real, &damagedRec, unchecked, damaged},
	}
	for _, tc := range cases {
		db := memdb.NewTestDB(t)
		rsWriteRecord(t, db, tc.stored)
		if err := db.Update(context.Background(), func(tx kv.RwTx) error {
			return saveConsensusStateChecked(tx, tc.incoming, tc.check)
		}); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var got *ConsensusState
		if err := db.View(context.Background(), func(tx kv.Tx) error {
			var err error
			got, err = LoadConsensusState(tx)
			return err
		}); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !rsSameQC(got.LastCommittedQC, tc.want) {
			t.Errorf("%s: kept the other copy of C(%d)", tc.name, got.LastCommittedQC.View)
		}
		if got.View != real.View || !rsSameQC(got.LockedQC, real.LockedQC) {
			t.Errorf("%s: merge changed V %d or L %d", tc.name, got.View, got.LockedQC.View)
		}
	}
}

// TestCommittedQCUncheckedInLaterEpochIsReported: in epoch 1 the carried
// genesis set is not exact, so neither the restart check of a C at or
// below the view nor the vote store merge check can verify C. Both skips
// are reported once each (WARN + hotstuff_committed_qc_unchecked_total);
// C is installed unmarked as before.
func TestCommittedQCUncheckedInLaterEpochIsReported(t *testing.T) {
	net := newRSNet(t, 4)
	for v := ViewNumber(1); v <= 14; v++ {
		net.round(v)
	}
	net.stop(rsVictim)
	real := net.record(rsVictim)
	if real.LastCommittedQC.View != 14 || real.View != 15 {
		t.Fatalf("record V %d C %d", real.View, real.LastCommittedQC.View)
	}

	before := metricCommittedQCUnchecked.Get()
	if err := net.start(rsVictim); err != nil {
		t.Fatalf("start refused: %v", err)
	}
	if got := metricCommittedQCUnchecked.Get(); got != before+1 {
		t.Fatalf("restart skip reported %d times, want 1", got-before)
	}
	e := net.nodes[rsVictim].e
	if _, c := rsInstalled(e); !rsSameQC(c, real.LastCommittedQC) {
		t.Fatalf("installed C view %d, want the record's C(14)", c.View)
	}
	if l, c := e.RestoreMarks(); l || c {
		t.Fatalf("marks lock %v committed %v", l, c)
	}

	before = metricCommittedQCUnchecked.Get()
	if ok, checked := e.committedQCMergeCheck(&real.LastCommittedQC); ok || checked {
		t.Fatalf("merge check: ok %v checked %v, want not checked", ok, checked)
	}
	if got := metricCommittedQCUnchecked.Get(); got != before+1 {
		t.Fatalf("merge skip reported %d times, want 1", got-before)
	}
}
