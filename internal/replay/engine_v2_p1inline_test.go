// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
)

// p1xEnvAmsterdamAt is p1xNewEnv on a genesis with the given amsterdamTime.
func p1xEnvAmsterdamAt(t *testing.T, at uint64) *p1xEnv {
	t.Helper()
	env := p1xNewEnv(t, p1xEth(1000))
	env.g = p1xGenesis(t, env.sks, crypto.PubkeyToAddress(env.funder.PublicKey), p1xEth(1000),
		map[types.Address]*uint256.Int{env.src.addrA: p1xEth(100), env.src.addrB: p1xEth(100)},
		func(cfg map[string]any) { cfg["amsterdamTime"] = at })
	return env
}

func TestP1SourceDiff(t *testing.T) {
	lg := func(b byte) *block.Log {
		return &block.Log{Address: types.Address{b}, Topics: []types.Hash{{b}}, Data: []byte{b}}
	}
	src := &block.Receipt{Status: 1, Logs: []*block.Log{lg(1)}}
	require.Equal(t, "", p1SourceDiff(src, &block.Receipt{Status: 1, GasUsed: 5, Logs: []*block.Log{lg(1)}}, 5))
	require.Equal(t, "status+gas+logs", p1SourceDiff(src, &block.Receipt{GasUsed: 6, Logs: []*block.Log{lg(2)}}, 5))
}

// The funder's gas is not part of what a source block's receipts say.
func TestP1SourceReceipts(t *testing.T) {
	all := block.Receipts{{CumulativeGasUsed: 21_000}, {CumulativeGasUsed: 42_000}, {CumulativeGasUsed: 92_000}}
	got := p1SourceReceipts(all, 2)
	require.Len(t, got, 1)
	require.EqualValues(t, 50_000, got[0].CumulativeGasUsed)
	require.EqualValues(t, 92_000, all[2].CumulativeGasUsed)
	require.Len(t, p1SourceReceipts(all, 0), 3)
	require.Empty(t, p1SourceReceipts(all, 3))
}
