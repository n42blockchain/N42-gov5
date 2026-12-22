package main

import (
	"context"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/offlineguard/guardtest"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// The -print line names the committed marker, the head pointer and the
// persisted committed QC; a block without a header has no height.
func TestReadPrintLine(t *testing.T) {
	guardtest.UseChaindataTables(t)
	db := memdb.NewTestDB(t)
	h := &block.Header{Number: uint256.NewInt(7), Difficulty: uint256.NewInt(0)}
	qcHash := types.Hash{0x09}
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, h)
		rawdb.WriteHeadBlockHash(tx, h.Hash())
		if err := rawdb.WriteHotStuffCommittedHead(tx, types.Hash{0xEE}); err != nil {
			return err
		}
		return hotstuff.SaveConsensusState(tx, &hotstuff.ConsensusState{View: 5,
			LastCommittedQC: hotstuff.QuorumCertificate{View: 4, BlockHash: qcHash}})
	}); err != nil {
		t.Fatal(err)
	}
	line, err := readPrintLine(context.Background(), db, "/d")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"datadir=/d ", "committed_height=- ", "committed_hash=" + (types.Hash{0xEE}).Hex(),
		"canonical_height=7 ", "canonical_hash=" + h.Hash().Hex(), "hs_committed_qc_view=4 ", "hs_committed_qc_hash=" + qcHash.Hex()} {
		if !strings.Contains(line+" ", want) {
			t.Errorf("%q lacks %q", line, want)
		}
	}
}
