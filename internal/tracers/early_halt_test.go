// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package tracers_test

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/tracers"
	"github.com/n42blockchain/N42/internal/tracers/logger"
	_ "github.com/n42blockchain/N42/internal/tracers/native"
	"github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/internal/vm/evmtypes"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

type emptyState struct{}

func (emptyState) ReadAccountData(types.Address) (*account.StateAccount, error)  { return nil, nil }
func (emptyState) ReadAccountStorage(types.Address, *types.Hash) ([]byte, error) { return nil, nil }
func (emptyState) ReadAccountCode(types.Address, types.Hash) ([]byte, error)     { return nil, nil }
func (emptyState) ReadAccountCodeSize(types.Address, types.Hash) (int, error)    { return 0, nil }

// Under Amsterdam a transaction whose gas doesn't cover the new account ends
// before its first frame. Every tracer still reports that frame and its error.
func TestTraceOfTransactionEndedBeforeItsFirstFrame(t *testing.T) {
	const amsterdam = 100
	zero := big.NewInt(0)
	cfg := &params.ChainConfig{
		ChainID: big.NewInt(1337), Consensus: params.Faker,
		HomesteadBlock: zero, TangerineWhistleBlock: zero, SpuriousDragonBlock: zero, ByzantiumBlock: zero,
		ConstantinopleBlock: zero, PetersburgBlock: zero, IstanbulBlock: zero, BerlinBlock: zero, LondonBlock: zero,
		ShanghaiTime: zero, CancunTime: zero, PragueTime: zero, OsakaTime: zero, GlamsterdamTime: big.NewInt(amsterdam),
	}
	from, to, coinbase := types.Address{0xa1}, types.Address{0xb2}, types.Address{0xc3}
	funds, value := uint256.NewInt(1_000_000_000), uint256.NewInt(7)

	run := func(t *testing.T, time, gas uint64, to *types.Address, tracer tracers.Tracer) (*internal.ExecutionResult, []byte, *state.IntraBlockState) {
		ibs := state.New(emptyState{})
		ibs.AddBalance(from, funds)
		msg := transaction.NewMessage(from, to, 0, value, gas, uint256.NewInt(2), uint256.NewInt(2), uint256.NewInt(1), nil, nil, nil, nil, true, false)
		evm := vm.NewEVM(evmtypes.BlockContext{
			CanTransfer: internal.CanTransfer, Transfer: internal.Transfer, GetHash: func(uint64) types.Hash { return types.Hash{} },
			Coinbase: coinbase, GasLimit: 60_000_000, BlockNumber: 1, Time: time, Difficulty: zero, BaseFee: uint256.NewInt(1), PrevRanDao: &types.Hash{},
		}, internal.NewEVMTxContext(&msg), ibs, cfg, vm.Config{Debug: tracer != nil, Tracer: tracer})
		res, err := internal.ApplyMessage(evm, &msg, new(common.GasPool).AddGas(gas), true, false)
		require.NoError(t, err)
		if tracer == nil {
			return res, nil, ibs
		}
		out, err := tracer.GetResult()
		require.NoError(t, err)
		return res, out, ibs
	}
	native := func(t *testing.T, name, config string) tracers.Tracer {
		tr, err := tracers.DefaultDirectory.New(name, &tracers.Context{}, json.RawMessage(config))
		require.NoError(t, err)
		return tr
	}

	for _, tc := range []struct {
		name string
		time uint64
		gas  uint64
		to   *types.Address
		fail bool
	}{
		{"transfer with 21000 gas", amsterdam, 21_000, &to, true},
		{"transfer with more gas, still short", amsterdam, 100_000, &to, true},
		{"creation short of gas", amsterdam, 100_000, nil, true},
		{"transfer with enough gas", amsterdam, 300_000, &to, false},
		{"before Amsterdam, 21000 gas", amsterdam - 1, 21_000, &to, false},
		{"before Amsterdam, more gas", amsterdam - 1, 100_000, &to, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var call struct {
				Type, From, To, Value, Gas, GasUsed, Error string
			}
			res, out, traced := run(t, tc.time, tc.gas, tc.to, native(t, "callTracer", `{}`))
			require.NoError(t, json.Unmarshal(out, &call))
			require.Equal(t, tc.fail, res.Failed())
			require.Equal(t, from.Hex(), types.HexToAddress(call.From).Hex(), string(out))
			require.Equal(t, "0x7", call.Value)
			require.Equal(t, uint256.NewInt(res.UsedGas).Hex(), call.GasUsed)
			if tc.to != nil {
				require.Equal(t, "CALL", call.Type)
				require.Equal(t, to.Hex(), types.HexToAddress(call.To).Hex(), string(out))
			} else {
				require.Equal(t, "CREATE", call.Type)
			}
			if tc.fail {
				require.Equal(t, tc.gas, res.UsedGas)
				require.Equal(t, vm.ErrOutOfGas.Error(), call.Error)
			} else {
				require.Empty(t, call.Error)
			}

			// Tracing changes neither the result nor the balances.
			plain, _, ibs := run(t, tc.time, tc.gas, tc.to, nil)
			require.Equal(t, plain, res)
			for _, a := range []types.Address{from, to, coinbase} {
				require.Equal(t, ibs.GetBalance(a), traced.GetBalance(a))
				require.Equal(t, ibs.GetNonce(a), traced.GetNonce(a))
				require.Equal(t, ibs.Exist(a), traced.Exist(a))
			}

			var steps struct{ Failed bool }
			_, out, _ = run(t, tc.time, tc.gas, tc.to, logger.NewStructLogger(nil))
			require.NoError(t, json.Unmarshal(out, &steps))
			require.Equal(t, tc.fail, steps.Failed, string(out))

			var pre map[types.Address]struct {
				Balance string
				Nonce   uint64
			}
			_, out, _ = run(t, tc.time, tc.gas, tc.to, native(t, "prestateTracer", `{}`))
			require.NoError(t, json.Unmarshal(out, &pre))
			require.Equal(t, funds.Hex(), pre[from].Balance, string(out))
			require.Zero(t, pre[from].Nonce)
			if tc.to != nil {
				require.Contains(t, pre, to)
				require.Contains(t, []string{"", "0x0"}, pre[to].Balance)
			}
		})
	}
}
