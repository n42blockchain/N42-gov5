//go:build n42el

package cl

import (
	"slices"
	"testing"

	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice"
)

func TestCheckpointRangeRetriesOldReplies(t *testing.T) {
	const anchor = 100
	block := func(slot uint64) *cltypes.SignedBeaconBlock {
		return &cltypes.SignedBeaconBlock{Block: &cltypes.BeaconBlock{Slot: slot}}
	}
	var execution []uint64
	apply := func(b *cltypes.SignedBeaconBlock) error {
		if b.Block.Slot <= anchor {
			return forkchoice.ErrNotFinalizedDescendant
		}
		execution = append(execution, b.Block.Slot)
		return nil
	}
	next := applyBlockRange(anchor+1, 4, []*cltypes.SignedBeaconBlock{block(99), block(100)}, apply)
	if next != anchor+1 {
		t.Fatalf("old reply skipped the first missing slot, next=%d", next)
	}
	next = applyBlockRange(next, 4, []*cltypes.SignedBeaconBlock{block(100), block(101), block(102)}, apply)
	if next != 103 || !slices.Equal(execution, []uint64{101, 102}) {
		t.Fatalf("mixed reply next=%d, execution=%v", next, execution)
	}
}
