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
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
)

// oneReadDB counts its open read transactions.
type oneReadDB struct {
	kv.RwDB
	open, opened int
}

type oneReadTx struct {
	kv.Tx
	db *oneReadDB
}

func (tx *oneReadTx) Rollback() { tx.db.open--; tx.Tx.Rollback() }

func (d *oneReadDB) BeginRo(ctx context.Context) (kv.Tx, error) {
	tx, err := d.RwDB.BeginRo(ctx)
	if err != nil {
		return nil, err
	}
	d.open++
	d.opened++
	return &oneReadTx{tx, d}, nil
}

// oneReadChain fails the test when the chain, which opens read transactions of
// its own, is asked while the call holds one.
type oneReadChain struct {
	common.IBlockChain
	t  *testing.T
	db *oneReadDB
}

func (c oneReadChain) check() {
	if c.db.open > 0 {
		c.t.Error("the chain is read while the call holds a read transaction")
	}
}

func (c oneReadChain) GetHeader(h types.Hash, n *uint256.Int) block.IHeader {
	c.check()
	return c.IBlockChain.GetHeader(h, n)
}

func (c oneReadChain) GetBlockByNumber(n *uint256.Int) (block.IBlock, error) {
	c.check()
	return c.IBlockChain.GetBlockByNumber(n)
}

// Traces and simulated calls at an old block run on the state after it, and
// hold one read transaction, which they give back: read transactions are
// limited, and calls that each wait for a second one block the node.
func TestTracesHoldOneReadTransaction(t *testing.T) {
	fx := apiXGetChainFixture(t)
	api := apiXNewAPIForFixture(fx)
	db := &oneReadDB{RwDB: fx.DB}
	chain := oneReadChain{fx.Chain, t, db}
	api.db, api.bc = db, chain
	newOracle := func() { // it keeps its last price: a new one reads the chain
		api.gpo = apiXNewRealOracle(fx)
		api.gpo.backend = chain
	}
	r := &brokenReader{}
	fail := false
	var stateAt uint64
	api.stateReaderProvider = func(tx kv.Tx, n uint64) (state.StateReader, error) {
		stateAt = n
		if fail {
			return r, nil
		}
		return state.NewPlainState(tx, n+1), nil
	}
	ctx, bca, debug := context.Background(), NewBlockChainAPI(api), NewDebugAPI(api)

	// The contract exists from its block on: the call logs there and does
	// nothing one block earlier.
	to := avmcommon.Address(fx.ContractAddr)
	from := avmcommon.Address(fx.Senders[0]) // pays the default gas price
	args := TransactionArgs{From: &from, To: &to}
	hash := hashReturnCode(2)
	// An init code that reads the hash and deploys nothing. The hash itself as the
	// code to deploy is refused when it begins with 0xEF (EIP-3541).
	hashInit := hexutil.Bytes{0x60, 0x02, 0x43, 0x03, 0x40, 0x50, 0x00}
	probe := avmcommon.Address{0xee}
	for _, c := range []struct {
		name string
		gas  func(at jsonrpc.BlockNumberOrHash) (uint64, error)
	}{
		{"debug_traceCall", func(at jsonrpc.BlockNumberOrHash) (uint64, error) {
			res, err := debug.TraceCall(ctx, args, at, &TraceCallConfig{StateOverrides: &StateOverride{probe: {Code: &hash}}})
			if err != nil {
				return 0, err
			}
			_, err = debug.TraceCall(ctx, TransactionArgs{From: &from, To: &probe}, at, &TraceCallConfig{StateOverrides: &StateOverride{probe: {Code: &hash}}})
			return res.(*ExecutionResult).Gas, err
		}},
		{"eth_createAccessList", func(at jsonrpc.BlockNumberOrHash) (uint64, error) {
			res, err := bca.CreateAccessList(ctx, args, &at)
			if err != nil {
				return 0, err
			}
			require.Empty(t, res.Error)
			// BLOCKHASH in an init code.
			_, err = bca.CreateAccessList(ctx, TransactionArgs{From: &from, Data: &hashInit}, &at)
			return uint64(res.GasUsed), err
		}},
		{"eth_simulateV1", func(at jsonrpc.BlockNumberOrHash) (uint64, error) {
			res, err := bca.SimulateV1(ctx, []SimulateV1BlockStateCalls{{
				StateOverrides: &StateOverride{probe: {Code: &hash}}, Calls: []TransactionArgs{args, {From: &from, To: &probe}}}}, &at, nil)
			if err != nil {
				return 0, err
			}
			require.Nil(t, res[0].Calls[0].Error)
			require.Nil(t, res[0].Calls[1].Error)
			return uint64(res[0].Calls[0].GasUsed), nil
		}},
	} {
		at := func(n uint64) uint64 {
			t.Helper()
			newOracle()
			gas, err := c.gas(jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.BlockNumber(n)))
			require.NoError(t, err, "%s at %d", c.name, n)
			return gas
		}
		if before, after := at(fx.ContractBlockNumber-1), at(fx.ContractBlockNumber); after <= before {
			t.Errorf("%s: gas %d before the contract, %d with it", c.name, before, after)
		}
		fail, r.fails = true, "account"
		if _, err := c.gas(jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.LatestBlockNumber)); err == nil {
			t.Errorf("%s: no error for a failed read", c.name)
		} else {
			require.ErrorIs(t, err, errDiskRead, c.name)
		}
		fail = false
	}
	_, err := debug.TraceBlockByNumber(ctx, jsonrpc.BlockNumber(fx.ContractBlockNumber), nil)
	require.NoError(t, err)
	require.Equal(t, fx.ContractBlockNumber-1, stateAt, "a block runs on the state after its parent")

	// Transactions that use BLOCKHASH: the traced one, and one before it.
	header := *fx.Blocks[fx.ContractBlockNumber-1].Header().(*block.Header)
	signer := transaction.NewLondonSigner(fx.Config.ChainID)
	txs := make([]*transaction.Transaction, 2)
	for i := range txs {
		txs[i], err = transaction.SignTx(transaction.NewTx(&transaction.LegacyTx{Nonce: 1, Gas: 100_000, GasPrice: uint256.NewInt(2_000_000_000),
			Value: uint256.NewInt(0), Data: hashInit}), signer, fx.SenderKeys[i])
		require.NoError(t, err)
	}
	blk := block.NewBlock(&header, txs)
	for i := range txs {
		_, err = debug.traceTx(ctx, txs[i], blk, i, nil)
		require.NoError(t, err)
	}
	require.Zero(t, db.open, "a read transaction was not given back")
	require.NotZero(t, db.opened)
}
