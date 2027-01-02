//go:build n42el

package cl

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice"
	"github.com/n42blockchain/N42/internal/cl/utils/eth_clock"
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
	var fetched []uint64
	fetch := func(blocks []*cltypes.SignedBeaconBlock) {
		for _, b := range blocks {
			fetched = append(fetched, b.Block.Slot)
		}
	}
	next := applyBlockRange(anchor+1, 4, []*cltypes.SignedBeaconBlock{block(99), block(100)}, fetch, apply)
	if next != anchor+1 {
		t.Fatalf("old reply skipped the first missing slot, next=%d", next)
	}
	next = applyBlockRange(next, 4, []*cltypes.SignedBeaconBlock{nil, block(100), block(101), block(102), block(102), block(1 << 40), block(105)}, fetch, apply)
	if next != 103 || !slices.Equal(execution, []uint64{101, 102}) || !slices.Equal(fetched, execution) {
		t.Fatalf("mixed reply next=%d, execution=%v, columns asked for %v", next, execution, fetched)
	}
	// An answer that leads nowhere costs one request for columns, not eight.
	var invented []*cltypes.SignedBeaconBlock
	for slot := uint64(200); slot < 264; slot++ {
		invented = append(invented, block(slot))
	}
	fetched = nil
	refuse := func(*cltypes.SignedBeaconBlock) error { return forkchoice.ErrNotFinalizedDescendant }
	if next = applyBlockRange(200, 64, invented, fetch, refuse); next != 200 || len(fetched) != columnBlocks {
		t.Fatalf("invented blocks: next=%d, columns of %d", next, len(fetched))
	}
}

type gapClock struct{ eth_clock.EthereumClock }

func (gapClock) GetCurrentSlot() uint64 { return 2*blockSyncChunk + 2 }

type gapClient struct {
	rangeClient
	block  *cltypes.SignedBeaconBlock
	starts []uint64
}

func (g *gapClient) SendBeaconBlocksByRangeReq(_ context.Context, start, count uint64) ([]*cltypes.SignedBeaconBlock, string, error) {
	g.starts = append(g.starts, start)
	if g.block != nil && g.block.Block.Slot >= start && g.block.Block.Slot-start < count {
		return []*cltypes.SignedBeaconBlock{g.block}, "", nil
	}
	return nil, "", nil
}

func TestRangeAcrossEmptySlots(t *testing.T) {
	c, fc, _ := openVectorCase(t, "votes", t.TempDir())
	for _, empty := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			store := &fakeImportStore{}
			importer := &blockImporter{store: store, slotsPerEpoch: c.cfg.SlotsPerEpoch}
			g := new(gapClient)
			if !empty {
				g.block = cltypes.NewSignedBeaconBlock(c.cfg, clparams.FuluVersion)
				g.block.Block.Slot = gapClock{}.GetCurrentSlot()
				// The head's lookahead ends before this slot. Gossip ignores
				// the block, so range sync must reach it without that help.
				if _, available := fc.VerifyGossipProposer(g.block); available {
					t.Fatal("expected gossip to ignore a block beyond lookahead")
				}
			}
			go (&Service{ctx: ctx}).blockSyncLoop(fc, importer, g, gapClock{})
			time.Sleep(4 * blockSyncInterval)
			synctest.Wait()
			if empty {
				if !slices.Equal(g.starts, []uint64{1, 65, 129, 1}) {
					t.Errorf("empty tip must retry the original range: %v", g.starts)
				}
			} else if !slices.Equal(store.calls, []string{"block"}) {
				t.Errorf("requests %v, imports %v", g.starts, store.calls)
			}
		})
	}
}
