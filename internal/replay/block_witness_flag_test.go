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
)

func TestDefaultConfigV2WitnessOff(t *testing.T) {
	require.False(t, DefaultConfigV2().WriteBlockWitness)
}

func countBlockWitness(t *testing.T, tx kv.Tx) int {
	t.Helper()
	c, err := tx.Cursor(modules.BlockWitness)
	require.NoError(t, err)
	defer c.Close()
	n := 0
	for k, _, err := c.First(); k != nil; k, _, err = c.Next() {
		require.NoError(t, err)
		n++
	}
	return n
}

func runV2Witness(t *testing.T, witness bool, blocks uint64) int {
	t.Helper()
	src := rpTBuildSourceChain(t, int(blocks))
	cfg := DefaultConfigV2()
	cfg.SourcePath = src.Dir
	cfg.TargetPath = t.TempDir()
	cfg.ChainConfig = src.Config
	cfg.ChainName = "rpT_does_not_exist"
	cfg.FillGaps = false
	cfg.SnapshotAtEnd = false
	cfg.AutoTopup = true
	cfg.FromBlock = 1
	cfg.WriteBlockWitness = witness
	e, err := NewEngineV2(cfg)
	require.NoError(t, err)
	defer e.Close()
	_, err = e.Run(context.Background())
	require.NoError(t, err)
	n := 0
	require.NoError(t, e.dstDB.View(context.Background(), func(tx kv.Tx) error {
		n = countBlockWitness(t, tx)
		return nil
	}))
	return n
}

// Witness off (the default): the BlockWitness table stays empty; on: one row
// per replayed block.
func TestEngineV2_BlockWitnessFlag(t *testing.T) {
	require.Equal(t, 0, runV2Witness(t, false, 3))
	require.Equal(t, 3, runV2Witness(t, true, 3))
}

func TestP1Replay_BlockWitnessFlag(t *testing.T) {
	for _, on := range []bool{false, true} {
		env := p1xNewEnv(t, p1xEth(1000))
		dst := t.TempDir()
		_, err := env.run(t, p1xRun{dst: dst, to: 6, witness: on})
		require.NoError(t, err)
		db, err := mdbx.NewMDBX(log2.New()).Path(dst + "/chaindata").
			WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
			MapSize(2 * datasize.TB).Open(context.Background())
		require.NoError(t, err)
		n := 0
		require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
			n = countBlockWitness(t, tx)
			return nil
		}))
		db.Close()
		if on {
			// one row per block the writer produced, prelude blocks included
			require.GreaterOrEqual(t, n, 6)
		} else {
			require.Equal(t, 0, n)
		}
	}
}
