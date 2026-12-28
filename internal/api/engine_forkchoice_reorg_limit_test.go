// Copyright 2021-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

package api

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// buildReorgTestChain wires an ETH-EL-style engine over a fresh genesis DB and
// produces n canonical blocks, returning their hashes (index 0 = genesis).
func buildReorgTestChain(t *testing.T, n int) (*EngineAPIV1, *EngineStateAdapter, kv.RwDB, []types.Hash) {
	t.Helper()
	db, genesis, genesisBlock := newHiveEngineGenesisMDBXDB(t)
	t.Cleanup(func() { db.Close() })

	backend := &API{
		bc: &canonicalCheckChainStub{
			header: genesisBlock.Header().(*block.Header),
			blk:    genesisBlock,
			config: genesis.Config,
			db:     db,
		},
		db:            db,
		engine:        &apiTestEngine{},
		chainConfig:   genesis.Config,
		engineOverlay: newEngineOverlay(),
	}
	engine := NewEngineAPIV1(NewBlockChainAPI(backend))
	adapter := NewEngineStateAdapter(db, nil, genesis.Config, &apiTestEngine{})
	engine.SetStateAdapter(adapter)
	ctx := context.Background()

	hashes := []types.Hash{adapter.CurrentHeadHash()}
	for i := 1; i <= n; i++ {
		resp, err := engine.ForkchoiceUpdatedV1(ctx, &ForkchoiceStateV1{HeadBlockHash: hashes[i-1]}, &PayloadAttributesV1{
			Timestamp:             hexutil.Uint64(genesisBlock.Time() + uint64(i)*12),
			PrevRandao:            types.Hash{byte(i)},
			SuggestedFeeRecipient: types.Address{0xfe},
		})
		require.NoError(t, err, "block %d", i)
		require.NotNil(t, resp.PayloadID, "block %d", i)
		payload, err := engine.GetPayloadV1(ctx, *resp.PayloadID)
		require.NoError(t, err)
		status, err := engine.NewPayloadV1(ctx, payload)
		require.NoError(t, err)
		require.Equal(t, PayloadStatusValid, status.Status, "block %d", i)
		hashes = append(hashes, payload.BlockHash)
	}
	// Advance the head to the tip (the build loop leaves it one block back).
	resp, err := engine.ForkchoiceUpdatedV1(ctx, &ForkchoiceStateV1{HeadBlockHash: hashes[n], FinalizedBlockHash: hashes[2]}, nil)
	require.NoError(t, err)
	require.Equal(t, PayloadStatusValid, resp.PayloadStatus.Status)
	require.Equal(t, hashes[n], adapter.CurrentHeadHash())
	return engine, adapter, db, hashes
}

// TestEngineForkchoiceEthELAllowsDeepReorg verifies that EnableEthELReorgDepth
// removes the 32-block cap: a rewind deeper than maxForkchoiceReorgDepth, which
// an N42 handler refuses with -38006, now moves the head back. The retained
// history is the limit, not a fixed depth.
func TestEngineForkchoiceEthELAllowsDeepReorg(t *testing.T) {
	const n = 36
	engine, adapter, _, hashes := buildReorgTestChain(t, n)
	engine.EnableEthELReorgDepth()
	ctx := context.Background()

	finalized := hashes[2]
	// 33 blocks back: an N42 handler refuses this (>= 32); ETH EL moves the head.
	target := hashes[n-33]
	resp, err := engine.ForkchoiceUpdatedV1(ctx, &ForkchoiceStateV1{HeadBlockHash: target, FinalizedBlockHash: finalized}, nil)
	require.NoError(t, err)
	require.Equal(t, PayloadStatusValid, resp.PayloadStatus.Status)
	require.Equal(t, target, adapter.CurrentHeadHash())
}

// TestEngineForkchoiceReorgBelowPrunedHorizonRefused verifies that, with the
// depth cap off, a rewind whose target is below the state-prune horizon is
// refused with -38006 before any write (its unwind changesets are gone), the
// head is left unchanged, and a rewind at or above the horizon still works.
func TestEngineForkchoiceReorgBelowPrunedHorizonRefused(t *testing.T) {
	const n = 36
	engine, adapter, db, hashes := buildReorgTestChain(t, n)
	engine.EnableEthELReorgDepth()
	ctx := context.Background()

	// The pruner published horizon 10: changesets of blocks below 10 are gone.
	const horizon = 10
	require.NoError(t, db.Update(ctx, func(tx kv.RwTx) error {
		return rawdb.RaiseStatePrunedBelow(tx, horizon)
	}))
	t.Cleanup(rawdb.ResetStatePrunedBelowForTesting)

	finalized := hashes[2]
	headBefore := adapter.CurrentHeadHash()
	require.Equal(t, hashes[n], headBefore)

	// Target block 5 is below the horizon: refused with -38006, head unchanged.
	_, err := engine.ForkchoiceUpdatedV1(ctx, &ForkchoiceStateV1{HeadBlockHash: hashes[5], FinalizedBlockHash: finalized}, nil)
	requireEngineErrorCode(t, err, -38006)
	require.Equal(t, headBefore, adapter.CurrentHeadHash(), "head must not move on a refused rewind")

	// Target block 20 is at/above the horizon: the rewind still works.
	resp, err := engine.ForkchoiceUpdatedV1(ctx, &ForkchoiceStateV1{HeadBlockHash: hashes[20], FinalizedBlockHash: finalized}, nil)
	require.NoError(t, err)
	require.Equal(t, PayloadStatusValid, resp.PayloadStatus.Status)
	require.Equal(t, hashes[20], adapter.CurrentHeadHash())
}
