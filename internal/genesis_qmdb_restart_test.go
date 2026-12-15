package internal

import (
	"context"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

func restartTestAddr(i int) types.Address {
	var a types.Address
	a[0] = 0xA1
	a[18], a[19] = byte(i>>8), byte(i)
	return a
}

func loadQMDBComputer(t *testing.T, db kv.RwDB) *commitment.QMDBRootComputer {
	t.Helper()
	rc := commitment.NewQMDBRootComputer()
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		rc.SetCold(tx)
		defer rc.SetCold(nil)
		return rc.LoadFrom(tx)
	}); err != nil {
		t.Fatalf("QMDB forest reload: %v", err)
	}
	return rc
}

// TestQMDBGenesisLargerThanTwigRestarts is the node-level regression of the
// 2026-11-30 fleet restart failure: a genesis alloc larger than one twig
// (2,762 accounts on the fleet) sealed twig 0 at init without a leaf blob; the
// blocks then overwrote genesis accounts, the per-block flush reclaimed the
// dead twig-0 rows, and every restart failed in the forest reload with "twig
// metadata inconsistent". Seed, run blocks the way the node does (SetCold,
// ComputeRoot, FlushTo, commit, CommitFlushed, EvictFlushed), restart, and
// require the same root.
func TestQMDBGenesisLargerThanTwigRestarts(t *testing.T) {
	db := newRealignTestDB(t)
	const n = 2762
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		for i := 0; i < n; i++ {
			acct := account.NewAccount()
			acct.Balance = *uint256.NewInt(uint64(1_000 + i))
			enc := make([]byte, acct.EncodingLengthForStorage())
			acct.EncodeForStorage(enc)
			addr := restartTestAddr(i)
			if err := tx.Put(modules.Account, addr[:], enc); err != nil {
				return err
			}
		}
		_, err := SeedQMDBGenesis(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		if v, _ := tx.GetOne(qmdb.LeavesTable, make([]byte, 8)); len(v) == 0 {
			t.Errorf("genesis seed wrote no leaf blob for sealed twig 0")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	runBlocks := func(rc *commitment.QMDBRootComputer, first int) types.Hash {
		var root types.Hash
		for b := 0; b < 6; b++ {
			acct := account.NewAccount()
			acct.Balance = *uint256.NewInt(uint64(9_000_000 + first + b))
			accounts := map[types.Address]*account.StateAccount{
				restartTestAddr(first + 300*b): &acct, // a twig-0 genesis account
			}
			if err := db.Update(context.Background(), func(tx kv.RwTx) error {
				rc.SetCold(tx)
				defer rc.SetCold(nil)
				r, err := rc.ComputeRoot(accounts, nil)
				if err != nil {
					return err
				}
				root = r
				_, err = rc.FlushTo(tx)
				return err
			}); err != nil {
				t.Fatalf("block %d: %v", b, err)
			}
			rc.CommitFlushed()
			rc.EvictFlushed()
		}
		return root
	}

	rc := loadQMDBComputer(t, db)
	want := runBlocks(rc, 1)
	re := loadQMDBComputer(t, db)
	if got := re.Root(); got != want {
		t.Fatalf("restart root %x, want %x", got, want)
	}
	want = runBlocks(re, 2)
	if got := loadQMDBComputer(t, db).Root(); got != want {
		t.Fatalf("second restart root %x, want %x", got, want)
	}
}
