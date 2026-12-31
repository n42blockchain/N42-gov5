// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/account"
	avmcommon "github.com/n42blockchain/N42/common/avmutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
)

// loadSlotOne is code that returns its storage slot 1.
var loadSlotOne = []byte{0x60, 1, 0x54, 0x60, 0, 0x52, 0x60, 32, 0x60, 0, 0xf3}

var errDiskRead = errors.New("disk read failed")

// brokenReader has one contract account; the reads named in fails do not work.
type brokenReader struct {
	state.StateReader
	fails string
}

func (r *brokenReader) ReadAccountData(types.Address) (*account.StateAccount, error) {
	if r.fails == "account" {
		return nil, errDiskRead
	}
	acc := account.NewAccount()
	acc.Nonce = 1
	acc.CodeHash = types.Hash{0xc0}
	return &acc, nil
}

func (r *brokenReader) ReadAccountStorage(types.Address, *types.Hash) ([]byte, error) {
	if r.fails == "storage" {
		return nil, errDiskRead
	}
	return []byte{7}, nil
}

func (r *brokenReader) ReadAccountCode(types.Address, types.Hash) ([]byte, error) {
	if r.fails == "code" {
		return nil, errDiskRead
	}
	return loadSlotOne, nil
}

// A failed read of the own data is an error of the call, never a zero value.
func TestFailedStateReadIsAnError(t *testing.T) {
	bca := setupStorageTestAPI(t)
	r := &brokenReader{}
	chain := NewBlockChainAPI(apiXNewAPIForFixture(apiXGetChainFixture(t))) // calls need a header
	provider := func(kv.Tx, uint64) (state.StateReader, error) { return r, nil }
	bca.api.stateReaderProvider, chain.api.stateReaderProvider = provider, provider
	ctx, latest := context.Background(), jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.LatestBlockNumber)
	addr, key := types.Address{0xaa}, types.Hash{31: 1}.Hex()
	txs, ots := NewTransactionAPI(bca.api, nil), NewOtterscanAPI(bca.api)
	to := avmcommon.Address(addr)
	args := TransactionArgs{To: &to}
	calls := []struct {
		name, reads string
		call        func() error
	}{
		{"GetBalance", "account", func() error { _, err := bca.GetBalance(ctx, avmcommon.Address(addr), latest); return err }},
		{"GetCode", "account code", func() error { _, err := bca.GetCode(ctx, avmcommon.Address(addr), latest); return err }},
		{"GetStorageAt", "account storage", func() error { _, err := bca.GetStorageAt(ctx, addr, key, latest); return err }},
		{"GetStorageValues", "account storage", func() error {
			_, err := bca.GetStorageValues(ctx, map[types.Address][]string{addr: {key}}, jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.LatestBlockNumber))
			return err
		}},
		{"BatchGetBalance", "account", func() error { _, err := bca.BatchGetBalance(ctx, []types.Address{addr}, latest); return err }},
		{"BatchGetCode", "account code", func() error { _, err := bca.BatchGetCode(ctx, []types.Address{addr}, latest); return err }},
		{"GetProof", "account storage", func() error { _, err := bca.GetProof(ctx, addr, []string{key}, latest); return err }},
		{"GetTransactionCount", "account", func() error { _, err := txs.GetTransactionCount(ctx, avmcommon.Address(addr), latest); return err }},
		{"GetTransactionBySenderAndNonce", "account", func() error { _, err := ots.GetTransactionBySenderAndNonce(ctx, addr, 9); return err }},
		{"Call", "account code storage", func() error { _, err := chain.Call(ctx, args, latest, nil); return err }},
		{"EstimateGas", "account code storage", func() error { _, err := chain.EstimateGas(ctx, args, &latest); return err }},
		{"web3 call", "account code storage", func() error {
			return chain.api.db.View(ctx, func(tx kv.Tx) error { _, err := chain.api.doWeb3Call(ctx, tx, addr, nil, latest); return err })
		}},
		{"HasCode", "account", func() error { _, err := ots.HasCode(ctx, addr, latest); return err }},
	}
	for _, c := range calls {
		r.fails = ""
		if err := c.call(); err != nil {
			t.Errorf("%s with good reads: %v", c.name, err)
		}
		for _, reads := range strings.Fields(c.reads) {
			r.fails = reads
			if err := c.call(); !errors.Is(err, errDiskRead) {
				t.Errorf("%s with a failed %s read: %v", c.name, reads, err)
			}
		}
	}
}
