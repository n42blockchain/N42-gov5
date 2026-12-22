// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// Balance credits saturate at 2^256-1 on every chain. This block credits
// accounts near the ceiling through the serial Process and the Block-STM
// ProcessParallel and requires both to land on the same balances and root:
//
//   - two blind transfers to an account at max-3 clamp it to max within
//     each transaction (full writes in the parallel executor);
//   - two blind transfers of 5 to an account at max-8 do not clamp alone,
//     so they are delta writes whose composition clamps;
//   - an account at max-3 spends 100 + fee while five transfers credit it,
//     so a delta computed against a stale speculative base would under-credit;
//   - the coinbase, empty, takes two tips of nearly 2^256 each from senders
//     holding 2^256-1, so the deferred fee total itself must saturate.
func TestSaturatingCreditSerialMatchesParallel(t *testing.T) {
	modules.N42Init()
	prevTables := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevTables })

	zero := big.NewInt(0)
	cfg := &params.ChainConfig{
		ChainID: big.NewInt(1337), Consensus: params.Faker,
		HomesteadBlock: zero, TangerineWhistleBlock: zero, SpuriousDragonBlock: zero,
		ByzantiumBlock: zero, ConstantinopleBlock: zero, PetersburgBlock: zero,
		IstanbulBlock: zero, BerlinBlock: zero, LondonBlock: zero,
		ShanghaiTime: zero, CancunTime: zero, PragueTime: zero, StorageNetChangeTime: zero,
	}
	max := new(uint256.Int).SetAllOne()
	hex := func(v *uint256.Int) string { return v.Hex() }

	newKey := func() *ecdsa.PrivateKey {
		k, err := crypto.GenerateKey()
		require.NoError(t, err)
		return k
	}
	const senders = 10
	keys := make([]*ecdsa.PrivateKey, senders)
	alloc := conf.GenesisAlloc{}
	for i := range keys {
		keys[i] = newKey()
		alloc[crypto.PubkeyToAddress(keys[i].PublicKey)] = conf.GenesisAccount{Balance: "0x56bc75e2d63100000"}
	}
	richKey := newKey()
	rich := crypto.PubkeyToAddress(richKey.PublicKey)
	alloc[rich] = conf.GenesisAccount{Balance: hex(new(uint256.Int).SubUint64(max, 3))}
	near := types.Address{0x5a, 0x7e}
	alloc[near] = conf.GenesisAccount{Balance: hex(new(uint256.Int).SubUint64(max, 3))}
	near2 := types.Address{0x5a, 0x7f}
	alloc[near2] = conf.GenesisAccount{Balance: hex(new(uint256.Int).SubUint64(max, 8))}
	coinbase := types.Address{0xc0, 0x1b}
	whales := []*ecdsa.PrivateKey{newKey(), newKey()}
	for _, k := range whales {
		alloc[crypto.PubkeyToAddress(k.PublicKey)] = conf.GenesisAccount{Balance: hex(max)}
	}
	for _, d := range PragueSystemContractDeployments() {
		alloc[d.Address] = d.Account
	}
	alloc[params.BeaconRootsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: params.BeaconRootsCode}

	db := memdb.NewTestDB(t)
	genesis := &GenesisBlock{GenesisConfig: &conf.Genesis{
		Config: cfg, Alloc: alloc, GasLimit: 60_000_000,
		Difficulty: uint256.NewInt(0), Timestamp: 1, BaseFee: uint256.NewInt(1),
	}}
	var genesisBlock *block.Block
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		blk, _, err := genesis.Write(tx)
		genesisBlock = blk
		return err
	}))

	signer := transaction.LatestSignerForChainID(cfg.ChainID)
	sendFee := func(k *ecdsa.PrivateKey, to types.Address, value uint64, tip, feeCap *uint256.Int) *transaction.Transaction {
		tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID: uint256.MustFromBig(cfg.ChainID), GasTipCap: tip,
			GasFeeCap: feeCap, Gas: 21_000, To: &to, Value: uint256.NewInt(value),
		}), signer, k)
		require.NoError(t, err)
		return tx
	}
	send := func(k *ecdsa.PrivateKey, to types.Address, value uint64) *transaction.Transaction {
		return sendFee(k, to, value, uint256.NewInt(1), uint256.NewInt(10))
	}
	// The largest fee cap a 2^256-1 balance pays for 21000 gas plus 1 wei.
	whaleCap := new(uint256.Int).Div(new(uint256.Int).SubUint64(max, 1), uint256.NewInt(21_000))
	txs := []*transaction.Transaction{send(richKey, types.Address{0xe0, 0x01}, 100)}
	for i := 0; i < 5; i++ {
		txs = append(txs, send(keys[i], rich, 5))
	}
	txs = append(txs, send(keys[5], near, 5), send(keys[6], near, 5), send(keys[7], types.Address{0xe0, 0x02}, 1))
	txs = append(txs, send(keys[8], near2, 5), send(keys[9], near2, 5))
	for i, k := range whales {
		txs = append(txs, sendFee(k, types.Address{0xe0, 0x10, byte(i)}, 1, whaleCap, whaleCap))
	}

	parent := genesisBlock.Header().(*block.Header)
	beaconRoot := types.Hash{0x42}
	excess, blobUsed := uint64(0), uint64(0)
	noRequests := ExecutionRequestsHash(nil)
	header := &block.Header{
		ParentHash: genesisBlock.Hash(), Number: uint256.NewInt(1), GasLimit: parent.GasLimit,
		Time: parent.Time + 12, BaseFee: uint256.NewInt(1), Difficulty: uint256.NewInt(0),
		Coinbase: coinbase, ParentBeaconRoot: &beaconRoot, ExcessBlobGas: &excess,
		BlobGasUsed: &blobUsed, RequestsHash: &noRequests,
	}
	engine := coreTFakerEngine{}
	blockHashFunc := func(uint64) types.Hash { return types.Hash{} }
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		ibs := state.New(state.NewPlainStateReader(tx))
		gp := new(common.GasPool).AddGas(header.GasLimit)
		var cumulative uint64
		for i, txn := range txs {
			ibs.Prepare(txn.Hash(), types.Hash{}, i)
			if _, _, err := ApplyTransaction(cfg, blockHashFunc, engine, nil, gp, ibs, state.NewNoopWriter(), header, txn, &cumulative, vm2.Config{}); err != nil {
				return err
			}
		}
		header.GasUsed = cumulative
		return nil
	}))
	blk := block.NewBlockFromReceipt(header, txs, nil, nil, nil).(*block.Block)
	bcIface, err := NewBlockChain(context.Background(), genesisBlock, engine, db, nil, cfg)
	require.NoError(t, err)
	proc := NewStateProcessor(cfg, bcIface.(*BlockChain), engine)

	type result struct {
		root                        types.Hash
		rich, near, near2, coinbase uint256.Int
	}
	run := func(parallel bool) result {
		var r result
		require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
			reader := state.NewPlainStateReader(tx)
			ibs := state.New(reader)
			var err error
			if parallel {
				require.True(t, proc.ParallelApplicable(blk), "the block would run serial")
				_, _, _, _, err = proc.ProcessParallel(blk, ibs, reader, state.NewNoopWriter(), blockHashFunc)
			} else {
				_, _, _, _, err = proc.Process(blk, ibs, reader, state.NewNoopWriter(), blockHashFunc)
			}
			if err != nil {
				return err
			}
			r.rich, r.near, r.near2, r.coinbase = *ibs.GetBalance(rich), *ibs.GetBalance(near), *ibs.GetBalance(near2), *ibs.GetBalance(coinbase)
			r.root = ibs.IntermediateRoot()
			return nil
		}))
		return r
	}

	serial := run(false)
	// max-3 - 100 - 21000*2 (fee at price 2) + 5*5, no clamp.
	wantRich := new(uint256.Int).SubUint64(max, 3+100+42_000-25)
	require.Equal(t, hex(wantRich), hex(&serial.rich), "serial: spending account")
	require.Equal(t, hex(max), hex(&serial.near), "serial: max-3 + 5 + 5")
	require.Equal(t, hex(max), hex(&serial.near2), "serial: max-8 + 5 + 5")
	require.Equal(t, hex(max), hex(&serial.coinbase), "serial: coinbase tips")

	for i := 0; i < 3; i++ {
		par := run(true)
		require.Equal(t, hex(&serial.rich), hex(&par.rich), "parallel: spending account")
		require.Equal(t, hex(&serial.near), hex(&par.near), "parallel: blind credits")
		require.Equal(t, hex(&serial.near2), hex(&par.near2), "parallel: composed deltas")
		require.Equal(t, hex(&serial.coinbase), hex(&par.coinbase), "parallel: coinbase tips")
		require.Equal(t, serial.root, par.root, "parallel root")
	}
}
