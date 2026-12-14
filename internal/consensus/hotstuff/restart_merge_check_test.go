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
