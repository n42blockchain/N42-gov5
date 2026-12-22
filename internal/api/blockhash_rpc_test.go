// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"context"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common"
	avmcommon "github.com/n42blockchain/N42/common/avmutil"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	internalcore "github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
)

// hashReturnCode returns BLOCKHASH(NUMBER-back).
func hashReturnCode(back byte) hexutil.Bytes {
	return hexutil.Bytes{0x60, back, 0x43, 0x03, 0x40, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3}
}

// noHeaderChain fails the test when a header is read through the chain, which
// can open a read transaction.
type noHeaderChain struct {
	common.IBlockChain
	t *testing.T
}

func (c noHeaderChain) GetHeader(hash types.Hash, number *uint256.Int) block.IHeader {
	c.t.Errorf("header %d read outside the call's transaction", number.Uint64())
	return c.IBlockChain.GetHeader(hash, number)
}

// TestCallReadsAncestorHashes: eth_call and eth_simulateV1 answer BLOCKHASH
// with the chain's hashes at every distance, simulated blocks included.
func TestCallReadsAncestorHashes(t *testing.T) {
	fx := apiXGetChainFixture(t)
	api := apiXNewAPIForFixture(fx)
	head := len(fx.Blocks)
	hashAt := func(n int) types.Hash {
		if n == 0 {
			return fx.Genesis.Hash()
		}
		return fx.Blocks[n-1].Hash()
	}
	probe := avmcommon.Address{0xee}
	latest := jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.LatestBlockNumber)
	args := TransactionArgs{To: &probe}
	for back := 1; back <= head; back++ {
		code := hashReturnCode(byte(back))
		res, err := DoCall(context.Background(), api, args, latest, &StateOverride{probe: {Code: &code}}, 0, 1_000_000)
		require.NoError(t, err)
		require.NoError(t, res.Err)
		require.Equal(t, hashAt(head-back), types.BytesToHash(res.Return()), "distance %d", back)
	}

	// The call holds one read transaction and needs no second one.
	limited := apiXNewAPIForFixture(fx)
	limited.bc = noHeaderChain{IBlockChain: api.bc, t: t}
	code := hashReturnCode(3)
	res, err := DoCall(context.Background(), limited, args, latest, &StateOverride{probe: {Code: &code}}, 0, 1_000_000)
	require.NoError(t, err)
	require.Equal(t, hashAt(head-3), types.BytesToHash(res.Return()))

	// No gas price oracle and no pool behind this API: say what they would.
	args.GasPrice, args.Nonce = new(hexutil.Big), new(hexutil.Uint64)
	// The third simulated block, head+3, reads the first (distance 2), the
	// base (3) and a stored ancestor (5).
	for _, back := range []int{2, 3, 5} {
		code := hashReturnCode(byte(back))
		out, err := NewBlockChainAPI(api).SimulateV1(context.Background(), []SimulateV1BlockStateCalls{{}, {}, {
			StateOverrides: &StateOverride{probe: {Code: &code}}, Calls: []TransactionArgs{args}}}, &latest, nil)
		require.NoError(t, err)
		require.Nil(t, out[2].Calls[0].Error)
		want := out[0].Hash
		if back > 2 {
			want = hashAt(head + 3 - back)
		}
		require.Equal(t, want, types.BytesToHash(out[2].Calls[0].ReturnData), "distance %d", back)
	}
}

// TestCallFailsOnUnknownAncestorHash: when the node lacks a header inside the
// window, the call fails instead of answering with a zero.
func TestCallFailsOnUnknownAncestorHash(t *testing.T) {
	fx := apiXGetChainFixture(t)
	api := apiXNewAPIForFixture(fx)
	probe := types.Address{0xee}
	orphan := &block.Header{Number: uint256.NewInt(9), ParentHash: types.Hash{0xaa}, Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(0), GasLimit: 30_000_000}
	call := func(back byte) (*internalcore.ExecutionResult, error) {
		var res *internalcore.ExecutionResult
		var callErr error
		require.NoError(t, fx.DB.View(context.Background(), func(tx kv.Tx) error {
			ibs := state.New(state.NewPlainStateReader(tx))
			ibs.SetCode(probe, hashReturnCode(back))
			msg := transaction.NewMessage(types.Address{}, &probe, 0, uint256.NewInt(0), 1_000_000, uint256.NewInt(0), uint256.NewInt(0), uint256.NewInt(0), nil, nil, nil, nil, false, true)
			evm, _, err := api.GetEvm(context.Background(), msg, ibs, orphan, nil)
			require.NoError(t, err)
			res, callErr = internalcore.ApplyMessage(evm, msg, new(common.GasPool).AddGas(1_000_000), true, false)
			return nil
		}))
		return res, callErr
	}
	res, err := call(1)
	require.NoError(t, err)
	require.Equal(t, orphan.ParentHash, types.BytesToHash(res.Return()))
	_, err = call(2)
	require.ErrorIs(t, err, internalcore.ErrAncestorHashUnknown)
}
