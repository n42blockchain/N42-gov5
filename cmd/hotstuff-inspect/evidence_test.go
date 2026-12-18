package main

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

func TestCountEvidence(t *testing.T) {
	db := memdb.NewTestDB(t)
	ctx := context.Background()
	val := make([]byte, 64)
	err := db.Update(ctx, func(tx kv.RwTx) error {
		if err := hotstuff.SaveEquivocationEvidence(tx, 10, 3, "vote", types.Hash{1}, types.Hash{2}); err != nil {
			return err
		}
		if err := hotstuff.SaveEquivocationEvidence(tx, 11, 4, "proposal", types.Hash{1}, types.Hash{2}); err != nil {
			return err
		}
		for _, k := range []string{"equivocation/9/2", "equivocation/x", "equivocatio", "zzz"} {
			if err := tx.Put(modules.HotStuffState, []byte(k), val); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var got evidenceCount
	if err := db.View(ctx, func(tx kv.Tx) (e error) { got, e = countEvidence(tx); return }); err != nil {
		t.Fatal(err)
	}
	if want := (evidenceCount{legacy: 1, kinded: 2, other: 1}); got != want {
		t.Fatalf("countEvidence = %+v, want %+v", got, want)
	}
}

func TestCountEvidenceEmpty(t *testing.T) {
	db := memdb.NewTestDB(t)
	var got evidenceCount
	if err := db.View(context.Background(), func(tx kv.Tx) (e error) { got, e = countEvidence(tx); return }); err != nil {
		t.Fatal(err)
	}
	if got != (evidenceCount{}) {
		t.Fatalf("countEvidence on an empty db = %+v, want zero", got)
	}
}
