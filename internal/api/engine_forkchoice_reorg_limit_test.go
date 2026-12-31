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
	return buildReorgBranch(t, n, 0)
}

func buildReorgBranch(t *testing.T, n int, branch byte) (*EngineAPIV1, *EngineStateAdapter, kv.RwDB, []types.Hash) {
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
			PrevRandao:            types.Hash{byte(i), branch},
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

// TestEngineForkchoiceDefaultCapV3V4 verifies that a node WITHOUT the ETH EL
// setting, driven through the V3 (blob) and V4 handlers — whose inner v1 is
// built by struct literal (NewEngineAPIBlob / NewEngineAPIv4), so its
// maxReorgDepth field is zero — keeps N42's default 32-block cap rather than
// refusing every reorg: a small rewind succeeds and a 32-deep rewind is refused
// with -38006. A head-move forkchoice update (nil attrs) exercises the cap on a
// pre-Cancun chain because both handlers run resolveForkchoiceState before the
// fork gate.
func TestEngineForkchoiceDefaultCapV3V4(t *testing.T) {
	const n = 36
	engine, adapter, _, hashes := buildReorgTestChain(t, n)
	// No EnableEthELReorgDepth: a default (N42) node.
	bcAPI := engine.api
	blob := NewEngineAPIBlob(bcAPI)
	blob.SetStateAdapter(adapter)
	v4 := NewEngineAPIv4(bcAPI)
	v4.SetStateAdapter(adapter)
	ctx := context.Background()
	finalized := hashes[2]

	toTip := func() {
		_, err := engine.ForkchoiceUpdatedV1(ctx, &ForkchoiceStateV1{HeadBlockHash: hashes[n], FinalizedBlockHash: finalized}, nil)
		require.NoError(t, err)
		require.Equal(t, hashes[n], adapter.CurrentHeadHash())
	}

	// V3 (blob): a small rewind moves the head; 32 blocks back is refused.
	resp3, err := blob.ForkchoiceUpdatedV3(ctx, &ForkchoiceStateV1{HeadBlockHash: hashes[n-3], FinalizedBlockHash: finalized}, nil)
	require.NoError(t, err)
	require.Equal(t, PayloadStatusValid, resp3.PayloadStatus.Status)
	require.Equal(t, hashes[n-3], adapter.CurrentHeadHash())
	toTip()
	_, err = blob.ForkchoiceUpdatedV3(ctx, &ForkchoiceStateV1{HeadBlockHash: hashes[n-32], FinalizedBlockHash: finalized}, nil)
	requireEngineErrorCode(t, err, -38006)
	require.Equal(t, hashes[n], adapter.CurrentHeadHash())

	// V4: same, through the v4 handler's own inner v1.
	resp4, err := v4.ForkchoiceUpdatedV4(ctx, &ForkchoiceStateV1{HeadBlockHash: hashes[n-4], FinalizedBlockHash: finalized}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, PayloadStatusValid, resp4.PayloadStatus.Status)
	require.Equal(t, hashes[n-4], adapter.CurrentHeadHash())
	toTip()
	_, err = v4.ForkchoiceUpdatedV4(ctx, &ForkchoiceStateV1{HeadBlockHash: hashes[n-32], FinalizedBlockHash: finalized}, nil, nil)
	requireEngineErrorCode(t, err, -38006)
	require.Equal(t, hashes[n], adapter.CurrentHeadHash())
}

// A staged block only needs its own writes. A reader still needs all
// unfinalized ancestors when canonical execution unwinds a branch.
func TestEngineOverlayRetainsOnlyBlockDeltas(t *testing.T) {
	engine, _, _, hashes := buildReorgTestChain(t, 8)
	o := engine.overlay()
	addr := types.Address{1}
	for n := 1; n < len(hashes); n++ {
		s := o.stateByHash[hashes[n]]
		require.NotNil(t, s)
		require.Equal(t, uint64(n-1), s.baseBlockNumber, "block %d retains a cumulative snapshot", n)
		s.storage[addr] = map[types.Hash][]byte{{byte(n)}: {byte(n)}}
	}
	o.stateByHash[hashes[8]].storage[addr][types.Hash{4}] = nil
	view, err := o.stateOverlayByHash(hashes[8])
	require.NoError(t, err)
	require.Equal(t, uint64(2), view.baseBlockNumber)
	require.Len(t, view.storage[addr], 6)
	require.Contains(t, view.storage[addr], types.Hash{4})
	require.Nil(t, view.storage[addr][types.Hash{4}])
	view.storage[addr][types.Hash{3}][0] = 42
	earlier, err := o.stateOverlayByHash(hashes[4])
	require.NoError(t, err)
	require.Equal(t, []byte{3}, earlier.storage[addr][types.Hash{3}])
}

func TestStagedBranchEvictedParent(t *testing.T) {
	const n = 8
	for _, tc := range []struct {
		name         string
		side, broken bool
		want         string
	}{
		{"side", true, false, PayloadStatusSyncing},
		{"canonical", false, false, PayloadStatusValid},
		{"broken", true, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, _, _, hashes := buildReorgTestChain(t, n)
			source := engine
			if tc.side {
				source, _, _, hashes = buildReorgBranch(t, n, 1)
			}
			head := hashes[n]
			resp, err := source.ForkchoiceUpdatedV1(t.Context(), &ForkchoiceStateV1{HeadBlockHash: head}, &PayloadAttributesV1{
				Timestamp:  hexutil.Uint64(source.currentHead().Time() + 12),
				PrevRandao: types.Hash{9},
			})
			require.NoError(t, err)
			require.NotNil(t, resp.PayloadID)
			child, err := source.GetPayloadV1(t.Context(), *resp.PayloadID)
			require.NoError(t, err)
			o := engine.overlay()
			if tc.side {
				other := source.overlay()
				for _, h := range hashes[1:] {
					o.stageBlock(other.blockByHash(h), h, other.stateByHash[h], nil, true)
				}
			}
			// Advance the cutoff to simulate a three-block retention window.
			o.evictOldBlocks(maxOverlayBlocks + n - 2)
			require.Nil(t, o.stateByHash[hashes[n-3]])
			require.NotNil(t, o.stateByHash[head])
			if tc.broken {
				o.stateByHash[hashes[n-1]].baseBlockNumber = o.stateByHash[head].baseBlockNumber
			}
			status, err := engine.NewPayloadV1(t.Context(), child)
			if tc.broken {
				require.Error(t, err)
				require.Nil(t, status)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, status.Status)
			}
			_, rejected := o.rejectedLatestValidHash(child.BlockHash)
			require.False(t, rejected)
		})
	}
}

// TestNewPayloadWrongNumberOnCanonicalParentIsInvalid: the parent of a payload
// is looked up at the payload's number less one. A wrong number must still be
// refused as INVALID, not answered as a missing parent.
func TestNewPayloadWrongNumberOnCanonicalParentIsInvalid(t *testing.T) {
	engine, adapter, _, hashes := buildReorgTestChain(t, 3)
	ctx := context.Background()
	resp, err := engine.ForkchoiceUpdatedV1(ctx, &ForkchoiceStateV1{HeadBlockHash: hashes[3]}, &PayloadAttributesV1{
		Timestamp: hexutil.Uint64(adapter.CurrentHead().Time() + 12),
	})
	require.NoError(t, err)
	require.NotNil(t, resp.PayloadID)
	built, err := engine.GetPayloadV1(ctx, *resp.PayloadID)
	require.NoError(t, err)

	for _, parent := range []int{2, 3} { // below the head, and the head
		for _, number := range []int{0, parent, parent + 2} {
			payload := *built
			payload.ParentHash, payload.BlockNumber = hashes[parent], hexutil.Uint64(number)
			blk, err := executionPayloadV1ToBlock(&payload)
			require.NoError(t, err)
			payload.BlockHash = ethCompatibleBlockHash(blk, engine.chainConfig())

			result, err := adapter.validatePayloadDetailed(blk.(*block.Block), payload.ParentHash, nil, nil, nil, nil)
			require.NoError(t, err)
			require.ErrorContains(t, result.validationError, "invalid block number", "parent %d number %d", parent, number)

			status, err := engine.NewPayloadV1(ctx, &payload)
			require.NoError(t, err)
			require.Equal(t, PayloadStatusInvalid, status.Status, "parent %d number %d", parent, number)
			require.Contains(t, *status.ValidationError, "invalid block number")
			require.Equal(t, hashes[parent], *status.LatestValidHash)
		}
	}
}
