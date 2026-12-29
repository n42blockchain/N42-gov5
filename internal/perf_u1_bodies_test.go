// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// u1Stored reads the block stored under hash from the frame store, and fails
// unless every frame it names is there with the bytes of raws.
func u1Stored(t *testing.T, bc *BlockChain, hash types.Hash, raws [][]byte) *block.Block {
	t.Helper()
	var out block.Block
	require.NoError(t, bc.ChainDB.View(context.Background(), func(tx kv.Tx) error {
		raw, err := rawdb.ReadFrame(tx, hash)
		require.NoError(t, err)
		require.NoError(t, out.Unmarshal(raw))
		hashes := out.Body().(*block.Body).FrameHashes
		require.Len(t, hashes, len(raws))
		for i, h := range hashes {
			got, err := rawdb.ReadFrame(tx, h)
			require.NoError(t, err)
			require.Equal(t, raws[i], got)
		}
		return nil
	}))
	require.Equal(t, hash, out.Hash())
	return &out
}

// TestPerfU1BodiesSyncsBeforeTheCheckPasses: with the switch on a light
// node's check passes only once the block and its frames are in the frame
// store; a failed write leaves the block unchecked and the next check writes
// it again; an empty block is stored too.
func TestPerfU1BodiesSyncsBeforeTheCheckPasses(t *testing.T) {
	defer block.SetDeferredDepthForTest(2, 0)()
	defer block.SetVoteOnAvailabilityForTest(true)()
	defer SetPerfU1BodiesForTest(true)()
	c := newAvailChain(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // ends the writer
	c.bc.ctx = ctx
	c.bc.SetE1SourceForTest("http://127.0.0.1:1")
	blk := c.child(gResult(c.g), c.hashes)
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg

	// No frame store: nothing can be synced, so no vote.
	_, retry, err := c.bc.CheckDeferredBlock(blk)
	require.Error(t, err)
	require.True(t, retry)

	// A store that refuses the write.
	closed := memdb.NewTestDB(t)
	closed.Close()
	restore := rawdb.SetFrameStore(closed)
	_, retry, err = c.bc.CheckDeferredBlock(blk)
	restore()
	require.ErrorContains(t, err, "not synced")
	require.True(t, retry)
	require.False(t, c.bc.LagImportQueued(blk.Hash()), "queued without its frames")

	defer rawdb.SetFrameStore(memdb.NewTestDB(t))()
	before := u1BodiesSynced.Load()
	checked, retry, err := c.bc.CheckDeferredBlock(blk)
	require.NoError(t, err)
	require.True(t, checked)
	require.False(t, retry)
	u1Stored(t, c.bc, blk.Hash(), c.raws)
	require.Equal(t, before+1, u1BodiesSynced.Load())

	empty := block.NewLaggedBlock(blk.Header().(*block.Header), nil, nil)
	_, _, err = c.bc.CheckDeferredBlock(empty)
	require.NoError(t, err)
	u1Stored(t, c.bc, empty.Hash(), nil)
}

// TestPerfU1BodiesOnlyOnLightNodes: the switch changes nothing on the
// executor.
func TestPerfU1BodiesOnlyOnLightNodes(t *testing.T) {
	defer block.SetDeferredDepthForTest(2, 0)()
	defer block.SetVoteOnAvailabilityForTest(true)()
	defer SetPerfU1BodiesForTest(true)()
	c := newAvailChain(t)
	_, retry, err := c.bc.CheckDeferredBlock(c.child(gResult(c.g), c.hashes))
	require.NoError(t, err)
	require.False(t, retry)
}

func TestPerfU1ConfigRefusals(t *testing.T) {
	defer block.SetVoteOnAvailabilityForTest(true)()
	cfg := &params.ChainConfig{ChainID: big.NewInt(5)}
	require.NoError(t, checkPerfU1Config(&params.ChainConfig{ChainID: big.NewInt(94)}), "switch off")

	defer SetPerfU1BodiesForTest(true)()
	require.NoError(t, checkPerfU1Config(cfg))
	require.Error(t, checkPerfU1Config(&params.ChainConfig{ChainID: big.NewInt(94)}))
	require.Error(t, checkPerfU1Config(&params.ChainConfig{ChainID: big.NewInt(5), N42Profile: 1}))

	restore := SetPerfS1ForTest(true)
	require.Error(t, checkPerfU1Config(cfg), "voters without frames")
	restore()

	rawdb.SetFrameLogSyncMode("off")
	require.Error(t, checkPerfU1Config(cfg), "unsynced frame log")
	rawdb.SetFrameLogSyncMode("")

	t.Setenv("N42_FRAME_DB_SYNC", "safe-nosync")
	require.Error(t, checkPerfU1Config(cfg), "unsynced frame store")
	t.Setenv("N42_FRAME_DB_SYNC", "")

	defer block.SetVoteOnAvailabilityForTest(false)()
	require.Error(t, checkPerfU1Config(cfg), "vote not on availability")
}
