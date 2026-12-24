// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"context"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// damageRewards gives block n of the source a rewards record of a wrong length.
func damageRewards(t *testing.T, dir string, n uint64) {
	t.Helper()
	db, err := mdbx.NewMDBX(log2.New()).Path(dir + "/chaindata").Label(kv.ChainDB).
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(1 * datasize.GB).Open(context.Background())
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		hash, err := rawdb.ReadCanonicalHash(tx, n)
		if err != nil {
			return err
		}
		return tx.Put(modules.BlockRewards, modules.BlockBodyKey(n, hash), make([]byte, 41))
	}))
}

// The replay stops at a source block whose rewards do not read instead of
// leaving out their credits.
func TestEngineV2StopsAtUnreadRewards(t *testing.T) {
	src := rpTBuildSourceChain(t, 3)
	damageRewards(t, src.Dir, 2)
	cfg := DefaultConfigV2()
	cfg.SourcePath, cfg.TargetPath = src.Dir, t.TempDir()
	cfg.ChainConfig, cfg.ChainName = src.Config, "rpT_does_not_exist"
	cfg.FillGaps, cfg.SnapshotAtEnd, cfg.AutoTopup = false, false, true
	cfg.FromBlock = 1
	e, err := NewEngineV2(cfg)
	require.NoError(t, err)
	defer e.Close()
	_, err = e.Run(context.Background())
	require.ErrorIs(t, err, rawdb.ErrRecordLength)
	require.ErrorContains(t, err, "rewards of source block 2")
}

func TestP1SourceRewardsRefusesUnreadRewards(t *testing.T) {
	src := rpTBuildSourceChain(t, 3)
	sum := func() error {
		db, err := mdbx.NewMDBX(log2.New()).Path(src.Dir + "/chaindata").Label(kv.ChainDB).
			WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
			MapSize(1 * datasize.GB).Open(context.Background())
		require.NoError(t, err)
		defer db.Close()
		return db.View(context.Background(), func(tx kv.Tx) error {
			_, err := P1SourceRewards(tx, 1, 3)
			return err
		})
	}
	require.NoError(t, sum())
	damageRewards(t, src.Dir, 2)
	err := sum()
	require.ErrorIs(t, err, rawdb.ErrRecordLength)
	require.ErrorContains(t, err, "rewards of source block 2")
}

// The same with the rewards credited in the Profile 1 blocks.
func TestP1ReplayStopsAtUnreadSourceRewards(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1_000_000))
	_, err := env.run(t, p1xRun{dst: t.TempDir(), to: 6, sourceRewards: true})
	require.NoError(t, err)
	damageRewards(t, env.src.dir, 2)
	_, err = env.run(t, p1xRun{dst: t.TempDir(), to: 6, sourceRewards: true})
	require.ErrorIs(t, err, rawdb.ErrRecordLength)
	require.ErrorContains(t, err, "rewards of source block 2")
}
