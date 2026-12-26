package api

import (
	"context"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

// The fee history has the blob price of each block, the share of blob gas it used, and the
// price of the block after the last one.
func TestFeeHistoryHasBlobPrices(t *testing.T) {
	cfg := &params.ChainConfig{Consensus: params.HotStuffConsensus, ShanghaiTime: big.NewInt(0), CancunTime: big.NewInt(100)}
	most := cfg.BlobMaxGasPerBlock(200)
	require.NotZero(t, most)
	header := func(n, time uint64, excess, used *uint64) *block.Block {
		h := &block.Header{Number: uint256.NewInt(n), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(7), Time: time, ExcessBlobGas: excess, BlobGasUsed: used}
		return block.NewBlock(h, nil).(*block.Block)
	}
	big1 := uint64(40_000_000)
	stub := newPreciseChainStub(cfg, nil, makeTestBlock(types.Hash{}, 0, 1), header(1, 50, nil, nil), header(2, 200, ptrToUint64(0), ptrToUint64(0)), header(3, 201, &big1, &most))
	s := NewN42API(NewAPI(stub, nil, nil, &fakeTxsPool{}, nil, cfg))

	r := &feeHistoryResult{OldestBlock: (*hexutil.Big)(big.NewInt(1)), GasUsedRatio: make([]float64, 3)}
	require.NoError(t, s.blobFeeHistory(context.Background(), r))
	price := func(excess uint64) string { return hexutil.EncodeBig(cfg.CalcBlobFee(excess, 201).ToBig()) }
	next := cfg.CalcExcessBlobGasWithBaseFee(big1, most, uint256.NewInt(7), 201)
	require.Greater(t, next, big1)
	var got []string
	for _, x := range r.BlobBaseFee {
		got = append(got, hexutil.EncodeBig((*big.Int)(x)))
	}
	require.Equal(t, []string{"0x0", "0x1", price(big1), price(next)}, got)
	require.NotEqual(t, price(big1), price(next))
	require.Equal(t, []float64{0, 0, 1}, r.BlobGasUsedRatio)

	cfg.CancunTime = nil // a chain without blobs has no such fields
	r = &feeHistoryResult{OldestBlock: (*hexutil.Big)(big.NewInt(1)), GasUsedRatio: make([]float64, 3)}
	require.NoError(t, s.blobFeeHistory(context.Background(), r))
	require.Nil(t, r.BlobBaseFee)
}
