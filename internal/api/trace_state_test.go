package api

import (
	"context"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state"
)

func TestTraceStateReadsParentUntilReplayEnds(t *testing.T) {
	ctx := context.Background()
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	db := memdb.NewTestDB(t)
	var addr types.Address
	var slot types.Hash
	addr[19], slot[0], slot[31] = 11, 0xad, 17
	// The head already contains 2. Replaying block 5 must see 1.
	for i, height := range []uint64{4, 5} {
		err := db.Update(ctx, func(tx kv.RwTx) error {
			w := state.NewPlainStateWriter(tx, tx, height)
			if err := w.WriteAccountStorage(addr, slot, *uint256.NewInt(uint64(i)), *uint256.NewInt(uint64(i + 1))); err != nil {
				return err
			}
			if err := w.WriteChangeSets(); err != nil {
				return err
			}
			return w.WriteHistory()
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	ibs, release, err := openTraceState(ctx, db, 5)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	reader := ibs.GetStateReader()
	got, err := reader.ReadAccountStorage(addr, &slot)
	if err != nil {
		t.Fatal(err)
	}
	if new(uint256.Int).SetBytes(got).Uint64() != 1 {
		t.Fatalf("expected the parent value 1, got %x", got)
	}
}
