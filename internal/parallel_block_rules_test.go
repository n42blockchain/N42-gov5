// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// pbrPad fills specs up to six transactions with transfers of senders the
// cases do not use.
func pbrPad(w *pdWorld, specs ...pdSpec) []pdSpec {
	for i := 0; len(specs) < 6; i++ {
		specs = append(specs, pdSpec{kind: pdTransfer, sender: 6 + i, to: w.hot[0], value: 1, txType: 2, tip: 1, comment: "eth"})
	}
	return specs
}

func pbrRequireSame(t *testing.T, w *pdWorld, specs []pdSpec) pdCase {
	t.Helper()
	c, d, _ := w.check(t, specs)
	require.NoError(t, c.genErr)
	require.True(t, c.applicable, "the block would run serial")
	require.Empty(t, d[pdConsensus], "consensus differences")
	require.Empty(t, d[pdDB], "stored rows differ")
	require.Empty(t, d[pdBothErr], "both paths rejected the block")
	return c
}

// A transaction sees what the block-start system calls stored: the beacon
// root (EIP-4788) and the parent hash (EIP-2935).
func TestParallelSeesBlockStartWrites(t *testing.T) {
	w := pdNewWorld(t, "osaka-netchange")
	t.Run("beacon root", func(t *testing.T) {
		read := pdSpec{kind: pdCall, sender: 0, to: params.BeaconRootsAddress, data: pdWords(w.time), txType: 2, tip: 1, comment: "beacon"}
		c := pbrRequireSame(t, w, pbrPad(w, read))
		require.Equal(t, uint64(1), w.run(t, c.blk, true).rc[0].Status, "the current block's root was not found")
		// The builder's run gives the same receipts.
		require.NoError(t, w.bc.ChainDB.View(context.Background(), func(tx kv.Tx) error {
			run, err := NewStateProcessor(w.cfg, w.bc, coreTFakerEngine{}).BuildParallel(c.blk.Header().(*block.Header), c.txs,
				state.New(state.NewPlainStateReader(tx)), func(uint64) types.Hash { return types.Hash{} })
			require.NoError(t, err)
			require.Zero(t, run.Failed)
			require.Equal(t, c.blk.GasUsed(), run.UsedGas)
			return nil
		}))
	})
	t.Run("parent hash", func(t *testing.T) {
		hist := resolvePragueSystemContractRegistry(w.cfg, w.cfg.RulesWithTimestamp(1, w.time), w.time).historyStorage
		a := newPdAsm() // STATICCALL(history, block 0), SSTORE(0, word)
		a.push1(0x20).push1(0x20).push1(0x20).push1(0).pushN(hist[:]).op(0x5a, 0xfa, 0x50)
		a.push1(0x20).op(0x51).push1(0).op(0x55, 0x00)
		pbrRequireSame(t, w, pbrPad(w, pdSpec{kind: pdCreate, sender: 0, data: a.bytes(), txType: 2, tip: 1, comment: "history"}))
	})
}

// A transaction whose gas limit exceeds what the block has left fails the
// block on both paths, although the gas used fits.
func TestParallelEnforcesBlockGasPool(t *testing.T) {
	w := pdNewWorld(t, "osaka-netchange")
	for _, tc := range []struct {
		limit uint64
		ok    bool
	}{{1_100_000, false}, {1_563_000 - 1, false}, {1_563_000, true}} {
		h := w.header(w.bc.CurrentBlock().Header().(*block.Header))
		h.GasLimit = tc.limit // each transaction declares 500,000
		burn := func(s int) pdSpec {
			return pdSpec{kind: pdCall, sender: s, to: w.tools[0], data: pdWords(pdOpAddInvalid, 1, 5), txType: 2, tip: 1, comment: "burn"}
		}
		txs := w.materialise(t, h, pbrPad(w, burn(0), burn(1)))
		var gas uint64
		require.NoError(t, w.bc.ChainDB.View(context.Background(), func(tx kv.Tx) error {
			ibs := state.New(state.NewPlainStateReader(tx))
			require.NoError(t, ProcessExecutionBlockStart(h.ParentBeaconRoot, w.cfg, ibs, h, coreTFakerEngine{}))
			gp := new(common.GasPool)
			gp.AddGas(1 << 40)
			for i, x := range txs {
				ibs.Prepare(x.Hash(), types.Hash{}, i)
				_, _, err := ApplyTransaction(w.cfg, func(uint64) types.Hash { return types.Hash{} }, coreTFakerEngine{}, nil, gp, ibs, state.NewNoopWriter(), h, x, &gas, vm2.Config{})
				require.NoError(t, err)
			}
			return nil
		}))
		h.GasUsed = gas
		blk := block.NewBlockFromReceipt(h, txs, nil, nil, nil).(*block.Block)
		require.True(t, NewStateProcessor(w.cfg, w.bc, coreTFakerEngine{}).ParallelApplicable(blk))
		ser, par := w.run(t, blk, false), w.run(t, blk, true)
		t.Logf("limit %d used %d: serial %v, parallel %v", tc.limit, gas, ser.err, par.err)
		require.Equal(t, tc.ok, ser.err == nil, "serial, limit %d", tc.limit)
		require.Equal(t, tc.ok, par.err == nil, "parallel, limit %d", tc.limit)
		if !tc.ok {
			require.True(t, errors.Is(par.err, ErrGasLimitReached))
		}
	}
}

// A fee recipient stored as an empty account is removed when a zero-tip
// block touches it, also without Prague's block-end system calls.
func TestParallelRemovesEmptyFeeRecipient(t *testing.T) {
	for _, cfg := range []string{"cancun-netchange", "osaka-netchange"} {
		t.Run(cfg, func(t *testing.T) {
			w := pdNewWorldWith(t, cfg, true)
			var specs []pdSpec
			for i := 0; i < 6; i++ {
				specs = append(specs, pdSpec{kind: pdTransfer, sender: i, to: w.hot[0], value: 1, txType: 2, comment: "eth"})
			}
			pbrRequireSame(t, w, specs)
		})
	}
}

// A zero-tip block touches an existing fee recipient on both paths, also where
// a touched but unchanged account enters the root.
func TestParallelTouchesFeeRecipientWithZeroTip(t *testing.T) {
	for _, cfg := range []string{"osaka-touched", "osaka-netchange", "cancun-netchange"} {
		t.Run(cfg, func(t *testing.T) {
			w := pdNewWorld(t, cfg)
			var specs []pdSpec
			for i := 0; i < 6; i++ {
				specs = append(specs, pdSpec{kind: pdTransfer, sender: i, to: w.hot[0], value: 1, txType: 2, comment: "eth"})
			}
			pbrRequireSame(t, w, specs)
		})
	}
}

// Of two faults the first in transaction order decides the error, as on the
// serial path: the import retries a nonce gap but not a full block.
func TestParallelReportsFirstFault(t *testing.T) {
	w := pdNewWorld(t, "osaka-netchange")
	h := w.header(w.bc.CurrentBlock().Header().(*block.Header))
	h.GasLimit = 1_100_000
	burn := func(s int) pdSpec {
		return pdSpec{kind: pdCall, sender: s, to: w.tools[0], data: pdWords(pdOpAddInvalid, 1, 5), txType: 2, tip: 1, comment: "burn"}
	}
	two := pdSpec{kind: pdTransfer, sender: 9, to: w.hot[0], value: 1, txType: 2, tip: 1, comment: "eth"}
	all := w.materialise(t, h, pbrPad(w, burn(0), burn(1), two, two))
	// Without sender 9's first transaction its second has a nonce gap.
	txs := append(append(all[:2:2], all[4], all[5]), all[3])
	blk := block.NewBlockFromReceipt(h, txs, nil, nil, nil).(*block.Block)
	require.True(t, NewStateProcessor(w.cfg, w.bc, coreTFakerEngine{}).ParallelApplicable(blk))
	ser, par := w.run(t, blk, false), w.run(t, blk, true)
	require.ErrorIs(t, ser.err, ErrGasLimitReached)
	require.ErrorIs(t, par.err, ErrGasLimitReached)
	require.Equal(t, ser.err.Error(), par.err.Error())
}
