// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package v11

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

func srcTestQC(view hotstuff.ViewNumber, b byte) *hotstuff.QuorumCertificate {
	var h types.Hash
	h[0] = b
	return &hotstuff.QuorumCertificate{View: view, BlockHash: h, AggregateSignature: make([]byte, 96), Signers: []bool{true, true, true, false}}
}

// A keyless follower has no consensus record, only the CommitQC its Decide
// follower recorded; the source offers it for the tip. With both records the
// higher view wins.
func TestTxCommitQCSourceUsesFollowerRecord(t *testing.T) {
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	_, tx := memdb.NewTestTx(t)
	src := TxCommitQCSource{Tx: tx, Head: 10}
	if qc := src.LastCommittedQC(); qc != nil {
		t.Fatalf("empty store offered %+v", qc)
	}
	if err := hotstuff.SaveFollowerCommitQC(tx, srcTestQC(12, 0xF1)); err != nil {
		t.Fatal(err)
	}
	if qc := src.LastCommittedQC(); qc == nil || qc.View != 12 || qc.BlockHash[0] != 0xF1 {
		t.Fatalf("follower-only store offered %+v, want the follower QC", qc)
	}
	member := srcTestQC(9, 0xA9)
	if err := hotstuff.SaveConsensusState(tx, &hotstuff.ConsensusState{View: 10, LockedQC: *member, LastCommittedQC: *member}); err != nil {
		t.Fatal(err)
	}
	if qc := src.LastCommittedQC(); qc == nil || qc.View != 12 {
		t.Fatalf("offered %+v, want the higher follower QC (view 12)", qc)
	}
	newer := srcTestQC(14, 0xAE)
	if err := hotstuff.SaveConsensusState(tx, &hotstuff.ConsensusState{View: 15, LockedQC: *newer, LastCommittedQC: *newer}); err != nil {
		t.Fatal(err)
	}
	if qc := src.LastCommittedQC(); qc == nil || qc.View != 14 || qc.BlockHash[0] != 0xAE {
		t.Fatalf("offered %+v, want the higher member QC (view 14)", qc)
	}
}
