package main

import (
	"encoding/json"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"path/filepath"
	"strings"
	"testing"
)

func TestQCReportPreservesPublicIdentityAndBitmap(t *testing.T) {
	value := hotstuff.QuorumCertificate{View: 42, BlockHash: types.HexToHash("0x01"), AggregateSignature: []byte{1, 2, 3}, Signers: []bool{true, false, true}}
	result := qc(value)
	if result["view"] != value.View || result["blockHash"] != value.BlockHash.Hex() || result["signature"] != "0x010203" {
		t.Fatalf("identity: %#v", result)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"signers":[true,false,true]`) {
		t.Fatalf("bitmap: %s", raw)
	}
}

func TestMissingSourceFailsBeforeDatabaseOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing")
	if err := run(path); err == nil {
		t.Fatal("missing database accepted")
	}
}

func TestHighestSignedViewTakesEveryKindOfSignature(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state hotstuff.ConsensusState
		want  hotstuff.ViewNumber
	}{
		{"vote", hotstuff.ConsensusState{LastVotedView: 9, LastCommitVotedView: 8, HighestTimeoutView: 7, SealReservedView: 6}, 9},
		{"commit vote", hotstuff.ConsensusState{LastVotedView: 8, LastCommitVotedView: 9}, 9},
		{"timeout", hotstuff.ConsensusState{LastVotedView: 5, LastCommitVotedView: 5, HighestTimeoutView: 14741096}, 14741096},
		{"sealed proposal", hotstuff.ConsensusState{LastVotedView: 5, SealReservedView: 12}, 12},
		{"never signed", hotstuff.ConsensusState{}, 0},
	} {
		if got := highestSignedView(&tc.state); got != tc.want {
			t.Errorf("%s: q = %d, want %d", tc.name, got, tc.want)
		}
	}
}
