// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"context"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// A replay-v2 run writes the log index for the blocks it replays: the
// topic of the logging blocks resolves to exactly those blocks, and the
// coverage marker starts at the run's first block.
func TestEngineV2_Run_WritesLogIndex(t *testing.T) {
	src := rpTBuildSourceChainLogs(t, 4, map[uint64]bool{2: true, 4: true})
	dstDir := t.TempDir()

	cfg := DefaultConfigV2()
	cfg.SourcePath = src.Dir
	cfg.TargetPath = dstDir
	cfg.ChainConfig = src.Config
	cfg.ChainName = "rpT_does_not_exist"
	cfg.FillGaps = false
	cfg.SnapshotAtEnd = false
	cfg.AutoTopup = true
	cfg.FromBlock = 1

	e, err := NewEngineV2(cfg)
	require.NoError(t, err)
	defer e.Close()
	stats, err := e.Run(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 4, stats.ToBlock)

	require.NoError(t, e.dstDB.View(context.Background(), func(tx kv.Tx) error {
		bm, err := rawdb.BlocksForTopics(tx, [][]types.Hash{{rpTLogTopic}}, 0, 10)
		require.NoError(t, err)
		require.NotNil(t, bm)
		require.Equal(t, []uint32{2, 4}, bm.ToArray())
		from, ok, err := rawdb.ReadLogIndexedFrom(tx)
		require.NoError(t, err)
		require.True(t, ok)
		require.EqualValues(t, 1, from)
		return nil
	}))
}

// The profile-1 writer indexes too: every log address of every replayed
// block (EIP-7708 transfer logs here) resolves to that block, and the
// coverage marker starts at block 1.
func TestP1ReplayWritesLogIndex(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	dst := t.TempDir()
	_, err := env.run(t, p1xRun{dst: dst, to: 6})
	require.NoError(t, err)

	db, err := mdbx.NewMDBX(log2.New()).Path(dst + "/chaindata").
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(2 * datasize.TB).Open(context.Background())
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		withLogs := 0
		for n := uint64(1); n <= 6; n++ {
			for _, r := range rawdb.ReadRawReceipts(tx, n) {
				for _, l := range r.Logs {
					bm, err := rawdb.BlocksForAddresses(tx, []types.Address{l.Address}, n, n)
					require.NoError(t, err)
					require.True(t, bm.Contains(uint32(n)), "block %d log address %x not indexed", n, l.Address)
					withLogs++
				}
			}
		}
		require.NotZero(t, withLogs, "the profile-1 replay produced no logs to index")
		from, ok, err := rawdb.ReadLogIndexedFrom(tx)
		require.NoError(t, err)
		require.True(t, ok)
		require.EqualValues(t, 1, from)
		return nil
	}))
}
