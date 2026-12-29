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

// With --p1-prelude-inline the first run pays the rewards inside the first
// source blocks: target and source heights agree, before amsterdamTime a
// 21,000-gas transfer into a fresh account succeeds without a credit, and a
// run stopped with transfers still to pay reaches the same head.
func TestP1PreludeInline(t *testing.T) {
	env := p1xEnvAmsterdamAt(t, 1<<40)
	env.rewards.SourceTo = 12
	env.rewards.Entries[env.src.r1].Wei = *p1xEth(3)
	env.rewards.Entries[env.src.addrR3] = &P1DeltaEntry{Address: env.src.addrR3, Wei: *p1xEth(5), SourceBlock: 8}
	// More transfers than block 1 takes, none due before block 6.
	for i := byte(1); i <= 60; i++ {
		a := types.Address{0xe4, i}
		env.rewards.Entries[a] = &P1DeltaEntry{Address: a, Wei: *uint256.NewInt(7), SourceBlock: 6}
	}
	target := t.TempDir()
	st, err := env.run(t, p1xRun{dst: target, to: 12, inline: true, gapMax: 1})
	require.NoError(t, err)
	require.Zero(t, st.TxFailed.Load())
	require.EqualValues(t, 63, st.P1Diag.Get("prelude_txs"))
	require.Zero(t, st.P1Diag.Get("prelude_blocks"))
	require.Greater(t, st.P1Diag.Get("prelude_inline_blocks"), uint64(1))
	require.Zero(t, st.P1Diag.Get("tx_status0"))
	h := p1xReadHead(t, target)
	require.EqualValues(t, 12, h.chainHead)
	require.EqualValues(t, 12, h.fundedTo)
	p1xAudit(t, target, env.g)

	stopped := t.TempDir()
	_, err = env.run(t, p1xRun{dst: stopped, to: 1, inline: true, batch: 1})
	require.NoError(t, err)
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, stopped), to: 12})
	require.ErrorContains(t, err, "--p1-prelude-inline")
	_, err = env.run(t, p1xRun{dst: stopped, to: 12, inline: true})
	require.NoError(t, err)
	require.Equal(t, h.hash, p1xReadHead(t, stopped).hash)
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
