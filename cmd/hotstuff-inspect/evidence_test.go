package main

import (
	"context"
	"testing"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
)

func openStateDB(t *testing.T, withTable bool) kv.RwDB {
	t.Helper()
	b := mdbx.NewMDBX(log.New()).Path(t.TempDir()).MapSize(64 * datasize.MB).GrowthStep(4 * datasize.MB)
	if withTable {
		b = b.WithTableCfg(func(kv.TableCfg) kv.TableCfg { return kv.TableCfg{modules.HotStuffState: kv.TableCfgItem{}} })
	} else {
		b = b.WithTableCfg(func(kv.TableCfg) kv.TableCfg { return kv.TableCfg{"Other": kv.TableCfgItem{}} })
	}
	db, err := b.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

func TestEvidenceCountAdd(t *testing.T) {
	cases := []struct {
		key  string
		want evidenceCount
	}{
		{"equivocation/9/2", evidenceCount{legacy: 1}},
		{"equivocation/9/2/vote", evidenceCount{kinded: 1}},
		{"equivocation/9/2/commit_vote", evidenceCount{kinded: 1}},
		{"equivocation/9/2/unknown", evidenceCount{kinded: 1}},
		{"equivocation/", evidenceCount{other: 1}},
		{"equivocation/x", evidenceCount{other: 1}},
		{"equivocation/9/2/", evidenceCount{other: 1}},
		{"equivocation/9/2/a/b", evidenceCount{other: 1}},
		{"equivocation/09/2", evidenceCount{other: 1}},
		{"equivocation/9/2vote", evidenceCount{other: 1}},
		{"equivocation/9/99999999999", evidenceCount{other: 1}},
	}
	for _, c := range cases {
		var n evidenceCount
		n.add(c.key)
		if n != c.want {
			t.Errorf("add(%q) = %+v, want %+v", c.key, n, c.want)
		}
	}
}

func TestCountEvidence(t *testing.T) {
	db := openStateDB(t, true)
	ctx := context.Background()
	val := make([]byte, 64)
	err := db.Update(ctx, func(tx kv.RwTx) error {
		for i, kind := range []string{"vote", "commit_vote", "proposal", ""} {
			if err := hotstuff.SaveEquivocationEvidence(tx, hotstuff.ViewNumber(10+i), 3, kind, types.Hash{1}, types.Hash{2}); err != nil {
				return err
			}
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
	if want := (evidenceCount{legacy: 1, kinded: 4, other: 1}); got != want {
		t.Fatalf("countEvidence = %+v, want %+v", got, want)
	}
}

func TestCountEvidenceEmpty(t *testing.T) {
	db := openStateDB(t, true)
	var got evidenceCount
	if err := db.View(context.Background(), func(tx kv.Tx) (e error) { got, e = countEvidence(tx); return }); err != nil {
		t.Fatal(err)
	}
	if got != (evidenceCount{}) {
		t.Fatalf("countEvidence on an empty table = %+v, want zero", got)
	}
}

// The count is a safety gate: a table it cannot open must be an error, never
// a zero count.
func TestCountEvidenceFailsClosed(t *testing.T) {
	db := openStateDB(t, false)
	err := db.View(context.Background(), func(tx kv.Tx) error { _, e := countEvidence(tx); return e })
	if err == nil {
		t.Fatal("countEvidence without a HotStuffState table returned no error")
	}
}
