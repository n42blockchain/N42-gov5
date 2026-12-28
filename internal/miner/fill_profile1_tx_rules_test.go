// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/crypto/falcon"
	"github.com/n42blockchain/N42/internal"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/params"
)

// profile1RulesFixture is a chain with the forks and system contracts of a
// Profile-1 chain; more changes its genesis further.
func profile1RulesFixture(t *testing.T, more func(cfg *params.ChainConfig, alloc conf.GenesisAlloc)) *mnTChainFixture {
	return mnTNewChainFixtureWith(t, func(cfg *params.ChainConfig, alloc conf.GenesisAlloc) {
		cfg.ShanghaiTime, cfg.CancunTime, cfg.PragueTime, cfg.OsakaTime = big.NewInt(0), big.NewInt(0), big.NewInt(0), big.NewInt(0)
		cfg.GlamsterdamTime = nil
		cfg.Consensus = params.HotStuffConsensus
		for _, d := range internal.PragueSystemContractDeployments() {
			alloc[d.Address] = d.Account
		}
		alloc[params.BeaconRootsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: params.BeaconRootsCode}
		alloc[vm2.BuilderDepositRequestsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: []byte{0x00}}
		alloc[vm2.BuilderExitRequestsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: []byte{0x00}}
		if more != nil {
			more(cfg, alloc)
		}
	})
}

// On a Profile-1 chain the builder never packs a transaction of a refused
// type (standard C2: blob transactions are invalid in pool, builder and
// block): it skips the account and packs the rest.
func TestFillTransactionsProfile1SkipsRefusedTypes(t *testing.T) {
	f := profile1RulesFixture(t, nil)

	chainID := uint256.MustFromBig(f.Config.ChainID)
	signer := transaction.LatestSignerForChainID(f.Config.ChainID)
	to := types.Address{0xa0}
	datas := []transaction.TxData{
		&transaction.DynamicFeeTx{ChainID: chainID, GasTipCap: uint256.NewInt(3e9), GasFeeCap: uint256.NewInt(1e12), Gas: 21_000, To: &to, Value: uint256.NewInt(1)},
		&transaction.BlobTx{ChainID: chainID, GasTipCap: uint256.NewInt(4e9), GasFeeCap: uint256.NewInt(1e12), Gas: 21_000, To: to, Value: uint256.NewInt(1),
			BlobFeeCap: uint256.NewInt(1e12), BlobHashes: []types.Hash{{transaction.VersionedHashVersionKZG}}},
	}
	pending := map[types.Address][]*transaction.Transaction{}
	for i, data := range datas {
		tx, err := transaction.SignTx(transaction.NewTx(data), signer, f.SenderKeys[i])
		if err != nil {
			t.Fatalf("SignTx %d: %v", i, err)
		}
		tx.SetFrom(f.Senders[i])
		pending[f.Senders[i]] = []*transaction.Transaction{tx}
	}

	w := mnTNewIdleWorker(t, f, &mnTStubTxsPool{})
	w.setCoinbase(f.Coinbase)
	ibs, env := mnTPrepareEnvAndState(t, w, f)
	// The fixture chain cannot start as Profile 1 (it implies deferred
	// execution, which needs the native QMDB chain); the fill reads the
	// profile from the worker's config, switched here.
	w.chainConfig.N42Profile = params.N42Profile1
	if !w.chainConfig.IsProfile1() {
		t.Fatal("worker config is not Profile 1")
	}
	w.txsPool = &mnTStubTxsPool{pending: pending}
	getHeader := func(types.Hash, uint64) *block.Header { return nil }
	if err := w.fillTransactions(nil, env, ibs, getHeader, nil, newBuildStallWatchdog(false, ""), nil); err != nil {
		t.Fatalf("fillTransactions: %v", err)
	}
	if len(env.txs) != 1 || *env.txs[0].From() != f.Senders[0] {
		t.Fatalf("included %d txs, want only sender 0's transfer", len(env.txs))
	}
}

// PQ-1 amendment 8, point 2: with pqTxBlock 2 the pool may hold a type 0x05
// transaction for block 2 when the member builds another block 1. That block
// leaves it out; with pqTxBlock 1 it takes it. The builder works on the pool's
// copy, so the transaction stays in the pool.
func TestFillTransactionsBelowPQTxBlock(t *testing.T) {
	pk, sk, err := falcon.NewKeyFromSeed(bytes.Repeat([]byte{7}, falcon.SeedSize))
	if err != nil {
		t.Fatal(err)
	}
	pqSender := types.BytesToAddress(crypto.Keccak256(pk.Bytes())[12:])
	for pqTxBlock, want := range map[int64]int{2: 1, 1: 2} {
		f := profile1RulesFixture(t, func(cfg *params.ChainConfig, alloc conf.GenesisAlloc) {
			cfg.PQTxBlock = big.NewInt(pqTxBlock)
			alloc[pqSender] = conf.GenesisAccount{Balance: "1000000000000000000000"}
		})
		id, to := uint256.MustFromBig(f.Config.ChainID), types.Address{0xa0}
		inner := &transaction.PostQuantumTx{ChainID: id, GasTipCap: uint256.NewInt(4e9), GasFeeCap: uint256.NewInt(1e12), Gas: 21_000, To: &to, Value: uint256.NewInt(1), PubKeyData: pk.Bytes()}
		if err := transaction.SignPQTransaction(inner, sk); err != nil {
			t.Fatal(err)
		}
		pq := transaction.NewTx(inner)
		pq.SetFrom(pqSender)
		plain, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{ChainID: id, GasTipCap: uint256.NewInt(3e9), GasFeeCap: uint256.NewInt(1e12), Gas: 21_000, To: &to, Value: uint256.NewInt(1)}), transaction.LatestSignerForChainID(f.Config.ChainID), f.SenderKeys[0])
		if err != nil {
			t.Fatal(err)
		}
		plain.SetFrom(f.Senders[0])

		w := mnTNewIdleWorker(t, f, &mnTStubTxsPool{})
		w.setCoinbase(f.Coinbase)
		ibs, env := mnTPrepareEnvAndState(t, w, f)
		if n := env.header.Number.Uint64(); n != 1 {
			t.Fatalf("building block %d, want 1", n)
		}
		w.chainConfig.N42Profile = params.N42Profile1
		w.txsPool = &mnTStubTxsPool{pending: map[types.Address][]*transaction.Transaction{pqSender: {pq}, f.Senders[0]: {plain}}}
		if err := w.fillTransactions(nil, env, ibs, func(types.Hash, uint64) *block.Header { return nil }, nil, newBuildStallWatchdog(false, ""), nil); err != nil {
			t.Fatal(err)
		}
		if len(env.txs) != want {
			t.Errorf("pqTxBlock %d: block 1 holds %d transactions, want %d", pqTxBlock, len(env.txs), want)
		}
		for _, tx := range env.txs {
			if tx.Type() == transaction.PostQuantumTxType && pqTxBlock > 1 {
				t.Errorf("pqTxBlock %d: block 1 holds a type 0x05 transaction", pqTxBlock)
			}
		}
	}
}
