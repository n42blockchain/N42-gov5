// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/roaring64"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/state"
)

// seedFoldBlocks writes changesets of blocks 1..n: each changes most of 1,300
// accounts (more than two packs) spread over the whole address range, some
// storage, and block 7 nothing.
func seedFoldBlocks(t *testing.T, db kv.RwDB, n uint64) {
	t.Helper()
	r := rand.New(rand.NewSource(1))
	addrs := make([]types.Address, 1300)
	for i := range addrs {
		r.Read(addrs[i][:])
	}
	addrs[0], addrs[1] = types.Address{}, types.Address{0x40} // on the borders of shards
	for i := uint64(1); i <= n; i++ {
		require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
			w := state.NewPlainStateWriter(tx, tx, i)
			for j, a := range addrs {
				if i == 7 || j > 1 && r.Intn(5) == 0 {
					continue
				}
				before, after := account.NewAccount(), account.NewAccount()
				after.Nonce = i
				after.Balance = *uint256.NewInt(i)
				if err := w.UpdateAccountData(a, &before, &after); err != nil {
					return err
				}
				if j%50 == 0 {
					slot := types.Hash{byte(j)}
					if err := w.WriteAccountStorage(a, slot, *uint256.NewInt(i - 1), *uint256.NewInt(i)); err != nil {
						return err
					}
				}
			}
			return w.WriteChangeSets()
		}))
	}
}

func setFold(t *testing.T, workers, behindMax int) {
	w, m := historyFoldWorkers, historyFoldBehindMax
	historyFoldWorkers, historyFoldBehindMax = workers, behindMax
	t.Cleanup(func() { historyFoldWorkers, historyFoldBehindMax = w, m })
}

func TestHistoryFoldShardsSameTables(t *testing.T) {
	modules.N42Init()
	tables := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg // the default list lacks the packed table
	defer func() { kv.ChaindataTablesCfg = tables }()
	defer SetLagWriteDeferBGForTest(false)()
	for _, packed := range []bool{false, true} {
		func() {
			defer changeset.SetPackedForTest(packed)()
			fold := func(workers int) (acc, sto map[string]string) {
				setFold(t, workers, 0)
				db := memdb.NewTestDB(t)
				seedFoldBlocks(t, db, 20)
				b := NewHistoryBackfiller(db, func() uint64 { return 20 }, 8, time.Hour)
				for range 3 {
					require.NoError(t, b.step())
				}
				n, _ := markerOf(t, b)
				require.Equal(t, uint64(20), n)
				return dumpTable(t, db, modules.AccountsHistory), dumpTable(t, db, modules.StorageHistory)
			}
			acc, sto := fold(1)
			require.Len(t, acc, 1300)
			require.Len(t, sto, 26)
			for _, workers := range []int{2, 3, 16, 256} {
				a, s := fold(workers)
				require.Equal(t, acc, a, "%d workers, packed %v", workers, packed)
				require.Equal(t, sto, s, "%d workers, packed %v", workers, packed)
			}
		}()
	}
}

// The batch grows only while the index is behind and is the normal one again
// once it has caught up.
func TestHistoryFoldGrowsOnlyWhileBehind(t *testing.T) {
	setFold(t, 1, 1024)
	b := NewHistoryBackfiller(nil, func() uint64 { return 0 }, 256, time.Hour)
	for behind, want := range map[uint64]uint64{1: 256, 256: 256, 257: 257, 700: 700, 5000: 1024} {
		require.Equal(t, want, b.foldSize(behind), "behind %d", behind)
	}
	b.batch = 128 // a fold overflowed its transaction
	require.Equal(t, uint64(128), b.foldSize(5000))
	b.batch = 256
	historyFoldBehindMax = 0
	require.Equal(t, uint64(256), b.foldSize(5000))
}

// A crash in the middle of a big fold: the marker has not moved, and the
// folds after the restart, of whatever size, give the table of a run without
// a crash.
func TestHistoryBigFoldCrash(t *testing.T) {
	defer SetLagWriteDeferBGForTest(false)()
	budget, yield := historyFoldTxnBudget, historyFoldYield
	historyFoldTxnBudget, historyFoldYield = 0, 0
	defer func() { historyFoldTxnBudget, historyFoldYield = budget, yield }()

	const blocks = 30
	setFold(t, 4, 1024)
	whole := memdb.NewTestDB(t)
	seedFoldBlocks(t, whole, blocks)
	require.NoError(t, NewHistoryBackfiller(whole, func() uint64 { return blocks }, 4, time.Hour).step())
	want := dumpTable(t, whole, modules.AccountsHistory)

	for _, after := range []int{0, 1024} { // the restarted node folds small or big
		db := memdb.NewTestDB(t)
		seedFoldBlocks(t, db, blocks)
		historyFoldBehindMax = 1024
		txns := 0
		historyFoldBetweenTxnsForTest = func() error {
			if txns++; txns == 500 {
				return context.Canceled
			}
			return nil
		}
		b := NewHistoryBackfiller(db, func() uint64 { return blocks }, 4, time.Hour)
		err := b.step()
		historyFoldBetweenTxnsForTest = nil
		require.Error(t, err)
		_, ok := markerOf(t, b)
		require.False(t, ok, "the marker must not move before the last rows")
		require.Len(t, dumpTable(t, db, modules.AccountsHistory), 500)

		historyFoldBehindMax = after
		b = NewHistoryBackfiller(db, func() uint64 { return blocks }, 4, time.Hour)
		steps := 0
		for {
			folded, err := b.stepFold()
			require.NoError(t, err)
			if !folded {
				break
			}
			steps++
		}
		require.Equal(t, map[int]int{0: 8, 1024: 1}[after], steps)
		n, _ := markerOf(t, b)
		require.Equal(t, uint64(blocks), n)
		got := dumpTable(t, db, modules.AccountsHistory)
		require.Len(t, got, len(want))
		for k, v := range want { // small folds may leave another encoding of the same blocks
			require.Equal(t, foldBlocks(t, v), foldBlocks(t, got[k]), "account %x", k)
		}
	}
}

func foldBlocks(t *testing.T, row string) []uint64 {
	t.Helper()
	bm := roaring64.New()
	_, err := bm.ReadFrom(strings.NewReader(row))
	require.NoError(t, err)
	return bm.ToArray()
}
