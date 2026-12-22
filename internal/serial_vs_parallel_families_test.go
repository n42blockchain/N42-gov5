// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"math/big"
	"math/rand"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// serialWrites applies txs one by one in header's block on db's state, the
// serial path's per-transaction code (ApplyTransaction), and returns the
// write set and gas it commits. No block-end system calls run, as in the
// parallel runs it is compared with. The other parallel-mode tests compare
// one parallel mode with another (fast path on against off, lanes on against
// off); this is the reference they all share.
func serialWrites(t *testing.T, db kv.RwDB, cfg *params.ChainConfig, header *block.Header, txs []*transaction.Transaction, _ uint64) (writeSet, uint64) {
	t.Helper()
	var ws writeSet
	var used uint64
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		ibs := state.New(state.NewPlainStateReader(tx))
		gp := new(common.GasPool)
		gp.AddGas(header.GasLimit)
		for i, txn := range txs {
			ibs.Prepare(txn.Hash(), types.Hash{}, i)
			if _, _, err := ApplyTransaction(cfg, func(uint64) types.Hash { return types.Hash{} }, coreTFakerEngine{}, nil, gp, ibs, state.NewNoopWriter(), header, txn, &used, vm2.Config{}); err != nil {
				return err
			}
		}
		ws = commitWrites(t, ibs, cfg.Rules(header.Number.Uint64()))
		return nil
	}))
	return ws, used
}

// TestTransferFastPathMatchesSerial: the fast2 direct-transfer run of a
// random block (the path TestTransferFastPathMatchesEVM compares with the
// EVM run on the same parallel executor) commits the write set the serial
// Process commits for the transactions it included.
func TestTransferFastPathMatchesSerial(t *testing.T) {
	cfg := benchTransferConfig()
	rng := rand.New(rand.NewSource(7))
	w := newFastPathWorld(t, rng)
	db := memdb.NewTestDB(t)
	w.fund(t, db)
	header := &block.Header{
		Number: uint256.NewInt(1), Time: 1_700_000_000, Difficulty: uint256.NewInt(0),
		BaseFee: uint256.NewInt(50), GasLimit: 100_000_000, Coinbase: types.Address{0xC0, 0x1B, 0xAE, 7},
	}
	txs := w.randomBlock(t, rng, cfg, header, 400)
	defer setTransferFast2ForTest(true)()
	plans := planTransfers.Load()
	par := runFastPathBlockMode(t, db, cfg, header, txs, true, true)
	require.Greater(t, planTransfers.Load(), plans, "the fast2 path applied no plan")
	require.NotEmpty(t, par.included)
	ser, gas := serialWrites(t, db, cfg, header, includedTxs(txs, par.included), par.usedGas)
	require.Equal(t, par.usedGas, gas, "gas")
	requireSameWrites(t, ser, par.writes, "serial vs fast2 parallel")
}

// includedTxs filters txs to the ones whose hash is in want, in order.
func includedTxs(txs []*transaction.Transaction, want []types.Hash) []*transaction.Transaction {
	set := make(map[types.Hash]bool, len(want))
	for _, h := range want {
		set[h] = true
	}
	var out []*transaction.Transaction
	for _, tx := range txs {
		if set[tx.Hash()] {
			out = append(out, tx)
		}
	}
	return out
}

// TestExecLeanBuildMatchesSerial: a lean build (N42_EXEC_LEAN on) of the
// differential's block commits the serial Process's write set for the
// transactions it included.
func TestExecLeanBuildMatchesSerial(t *testing.T) {
	txs, funded, _, contract := leanBlock(t, 20, 20)
	db := memdb.NewTestDB(t)
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		writer := state.NewPlainStateWriter(tx, tx, 1)
		ibs := state.New(state.NewPlainState(tx, 1))
		for _, a := range funded {
			ibs.CreateAccount(a, true)
			ibs.SetBalance(a, uint256.NewInt(1_000_000_000_000_000_000))
		}
		ibs.CreateAccount(contract, true)
		ibs.SetCode(contract, leanCounterCode)
		return ibs.FinalizeTx(&params.Rules{IsSpuriousDragon: true, IsBerlin: true, IsLondon: true}, writer)
	}))
	cfg := benchTransferConfig()
	sp := NewStateProcessor(cfg, &BlockChain{ctx: context.Background(), ChainDB: db}, nil)
	header := &block.Header{
		Number: uint256.NewInt(1), Time: uint64(time.Now().Unix()), Difficulty: uint256.NewInt(0),
		BaseFee: uint256.NewInt(1), GasLimit: 1_000_000_000, Coinbase: types.Address{0xC0, 0x1B, 0xAE},
	}
	run, ws, _ := leanRun(t, true, sp, db, header, txs, nil, contract)
	require.NotEmpty(t, run.Included)
	ser, gas := serialWrites(t, db, cfg, header, run.Included, run.UsedGas)
	require.Equal(t, run.UsedGas, gas, "gas")
	requireSameWrites(t, ser, ws, "serial vs lean parallel")
}

// TestTransferLanesMatchesSerial: a block the transfer lanes take commits
// the serial Process's write set.
func TestTransferLanesMatchesSerial(t *testing.T) {
	fx := newTransferBlockFixture(1500, 40, 200, 1.1, 2)
	db := memdb.NewTestDB(t)
	fundTransferBlockStateFiller(t, db, fx, 100)
	defer SetTransferLanesForTest("on")()
	used0, _, _, _ := TransferLanesStats()
	bc := &BlockChain{ctx: context.Background(), ChainDB: db}
	sp := NewStateProcessor(fx.cfg, bc, nil)
	blk := block.NewBlock(fx.header, fx.txs).(*block.Block)
	var par writeSet
	var gas uint64
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		ibs := state.New(state.NewPlainStateReader(tx))
		run, err := sp.ExecuteParallelAhead(blk, ibs, func(uint64) types.Hash { return types.Hash{} })
		if err != nil {
			return err
		}
		gas = run.UsedGas
		par = commitWrites(t, ibs, fx.cfg.Rules(fx.header.Number.Uint64()))
		return nil
	}))
	used1, _, _, _ := TransferLanesStats()
	require.Greater(t, used1, used0, "the lanes did not take the block")
	ser, sgas := serialWrites(t, db, fx.cfg, fx.header, fx.txs, gas)
	require.Equal(t, gas, sgas, "gas")
	requireSameWrites(t, ser, par, "serial vs lanes")
}

// benchCancunConfig is benchTransferConfig, whose rules the parallel path
// supports (parallelRulesUnsupported).
func benchCancunConfig() *params.ChainConfig { return benchTransferConfig() }

// mainnetQMDBParallelConfig is the mainnet_qmdb preset with the storage
// net-change rule from genesis, without which its blocks run serial.
func mainnetQMDBParallelConfig() *params.ChainConfig {
	c := *params.MainnetQMDBChainConfig
	c.StorageNetChangeTime = big.NewInt(0)
	return &c
}
