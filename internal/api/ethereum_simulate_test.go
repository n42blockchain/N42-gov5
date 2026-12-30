// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/modules/state"

	"github.com/holiman/uint256"
)

func TestSimulateArgsRefuseUnknownKeys(t *testing.T) {
	for in, want := range map[string]string{
		`{"blockStateCalls":[{"blockOverrides":{"bogusField":"0x1"}}]}`:                                                               `block override: json: unknown field "bogusField"`,
		`{"blockStateCalls":[{"stateOverrides":{"0xc000000000000000000000000000000000000000":{"bogusField":"0x1"}}}]}`:                `state override: json: unknown field "bogusField"`,
		`{"blockStateCalls":[{"stateOverrides":{"0xc000000000000000000000000000000000000000":{"state":{},"stateDiff":{}}}}]}`:         `state override: account has both 'state' and 'stateDiff'`,
		`{"blockStateCalls":[{"calls":[{"type":"0x2"}],"blockOverrides":{"number":"0x1"}}],"validation":true,"traceTransfers":false}`: "",
	} {
		err := json.Unmarshal([]byte(in), new(SimulateArgs))
		if want == "" {
			require.NoError(t, err)
		} else {
			require.EqualError(t, err, want)
		}
	}
}

func TestSimulateFillGaps(t *testing.T) {
	run := func(blocks string) ([]SimulateBlock, error) {
		args := new(SimulateArgs)
		require.NoError(t, json.Unmarshal([]byte(`{"blockStateCalls":`+blocks+`}`), args))
		return (&simulator{args: args, base: &block.Header{Number: uint256.NewInt(10), Time: 100}}).fillGaps()
	}
	got, err := run(`[{},{"blockOverrides":{"number":"0xe","time":"0x100"}},{}]`)
	require.NoError(t, err)
	var numbers, times []uint64
	for _, b := range got {
		numbers = append(numbers, uint64(*b.BlockOverrides.Number))
		times = append(times, uint64(*b.BlockOverrides.Time))
	}
	require.Equal(t, []uint64{11, 12, 13, 14, 15}, numbers)
	require.Equal(t, []uint64{112, 124, 136, 256, 268}, times)

	for blocks, code := range map[string]int{
		`[{"blockOverrides":{"number":"0xa"}}]`:                             simBlockNumber,
		`[{"blockOverrides":{"time":"0x64"}}]`:                              simBlockTime,
		`[{"blockOverrides":{"number":"0xc","time":"0x70"}}]`:               simBlockTime, // block 11 is at 0x70
		`[{"blockOverrides":{"number":"0x10b"}}]`:                           simTooManyBlocks,
		`[{"blockOverrides":{"number":"0xffffffffffffffff"}},{"calls":[]}]`: simTooManyBlocks,
	} {
		_, err := run(blocks)
		require.Error(t, err, blocks)
		require.Equal(t, code, err.(*simRPCError).code, blocks)
	}
}

func TestSimulateOverrides(t *testing.T) {
	a, b, c := types.Address{19: 1}, types.Address{19: 2}, types.Address{0: 0xc2}
	slot, other := types.Hash{31: 1}, types.Hash{31: 2}
	base := &simBase{addr: a, slot: slot}
	s := func() *simState {
		return &simState{
			overlaySnapshotStateReader{base, &engineStateOverlay{
				accounts: map[types.Address][]byte{}, storage: map[types.Address]map[types.Hash][]byte{}, codes: map[types.Hash][]byte{},
			}}, map[types.Address]struct{}{},
		}
	}
	precompiles := func() simPrecompiles { return simPrecompiles{b: vm.PrecompiledContractsCancun[b]} }
	parse := func(in string) (m map[types.Address]simAccountOverride) {
		require.NoError(t, json.Unmarshal([]byte(in), &m))
		return m
	}

	// stateDiff keeps the other slots, state drops them.
	st := s()
	require.NoError(t, st.override(parse(`{"`+a.Hex()+`":{"nonce":"0x9","stateDiff":{"`+other.Hex()+`":"`+slot.Hex()+`"}}}`), precompiles()))
	v, err := st.ReadAccountStorage(a, &slot)
	require.NoError(t, err)
	require.Equal(t, []byte{7}, v)
	acc, err := st.ReadAccountData(a)
	require.NoError(t, err)
	require.Equal(t, uint64(9), acc.Nonce)
	require.Equal(t, uint64(5), acc.Balance.Uint64(), "a field without an override stays")
	st = s()
	require.NoError(t, st.override(parse(`{"`+a.Hex()+`":{"state":{"`+other.Hex()+`":"`+slot.Hex()+`"}}}`), precompiles()))
	v, err = st.ReadAccountStorage(a, &slot)
	require.NoError(t, err)
	require.Empty(t, v)
	v, err = st.ReadAccountStorage(a, &other)
	require.NoError(t, err)
	require.Equal(t, []byte{1}, v)

	// A moved precompile leaves its address; only precompiles move, and not onto
	// an account that is overridden too.
	p := precompiles()
	require.NoError(t, s().override(parse(`{"`+b.Hex()+`":{"movePrecompileToAddress":"`+c.Hex()+`"}}`), p))
	require.Contains(t, p, c)
	require.NotContains(t, p, b)
	require.ErrorContains(t, s().override(parse(`{"`+a.Hex()+`":{"movePrecompileToAddress":"`+c.Hex()+`"}}`), precompiles()), "is not a precompile")
	require.ErrorContains(t, s().override(parse(`{"`+b.Hex()+`":{"movePrecompileToAddress":"`+a.Hex()+`"},"`+a.Hex()+`":{"nonce":"0x1"}}`), precompiles()), "already overridden")
}

// simBase is a state with one account of balance 5 and one slot of value 7.
type simBase struct {
	state.StateReader
	addr types.Address
	slot types.Hash
}

func (b *simBase) ReadAccountData(addr types.Address) (*account.StateAccount, error) {
	if addr != b.addr {
		return nil, nil
	}
	acc := account.NewAccount()
	acc.Initialised = true
	acc.Balance.SetUint64(5)
	return &acc, nil
}

func (b *simBase) ReadAccountStorage(addr types.Address, key *types.Hash) ([]byte, error) {
	if addr != b.addr || *key != b.slot {
		return nil, nil
	}
	return []byte{7}, nil
}
