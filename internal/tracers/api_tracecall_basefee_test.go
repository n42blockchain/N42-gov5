// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package tracers_test

import (
	"context"
	"encoding/json"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	types "github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	common "github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/internal/tracers"
	rpc "github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/params"
)

type configuredBackend struct {
	*liveFakeBackend
	cfg *params.ChainConfig
}

func (b *configuredBackend) ChainConfig() *params.ChainConfig { return b.cfg }

// A traced call without a gas price sees base fee 0 on an Ethereum chain, as eth_call
// does. One with a price, and every call on another chain, sees the block's.
func TestTraceCallBaseFeeWithoutGasPrice(t *testing.T) {
	live := newLiveFakeBackend(t)
	live.block = types.NewBlock(&types.Header{
		Number: uint256.NewInt(1), Difficulty: uint256.NewInt(0), GasLimit: 30_000_000, Time: 1, BaseFee: uint256.NewInt(7),
	}, nil).(*types.Block)

	config := func(consensus params.ConsensusType, profile uint64) *params.ChainConfig {
		cfg := *params.TestChainConfig
		cfg.LondonBlock, cfg.Consensus, cfg.N42Profile = new(big.Int), consensus, profile
		return &cfg
	}
	gas, price := hexutil.Uint64(100000), (*hexutil.Big)(big.NewInt(9))
	// BASEFEE, MSTORE at 0, RETURN the word
	code := hexutil.Bytes{0x48, 0x60, 0, 0x52, 0x60, 0x20, 0x60, 0, 0xf3}
	to := common.HexToAddress("0xb0b")
	for name, tc := range map[string]struct {
		cfg   *params.ChainConfig
		price *hexutil.Big
		want  uint64
	}{
		"ethereum, no price": {config(params.EtHashConsensus, 0), nil, 0},
		"ethereum, a price":  {config(params.EtHashConsensus, 0), price, 7},
		"hotstuff, no price": {config(params.HotStuffConsensus, 0), nil, 7},
		"profile 1":          {config(params.HotStuffConsensus, params.N42Profile1), nil, 7},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := tracers.NewAPI(&configuredBackend{live, tc.cfg}).TraceCall(context.Background(),
				api.TransactionArgs{From: avmAddr(live.from), To: avmAddr(to), Gas: &gas, GasPrice: tc.price},
				rpc.BlockNumberOrHashWithNumber(1),
				&tracers.TraceCallConfig{StateOverrides: &api.StateOverride{*avmAddr(to): {Code: &code}}})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(res)
			if err != nil {
				t.Fatal(err)
			}
			var got struct{ ReturnValue hexutil.Bytes }
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if v := new(uint256.Int).SetBytes(got.ReturnValue); len(got.ReturnValue) != 32 || !v.Eq(uint256.NewInt(tc.want)) {
				t.Fatalf("BASEFEE %v (%x), want %d", v, []byte(got.ReturnValue), tc.want)
			}
		})
	}
}
