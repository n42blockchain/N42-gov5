// Copyright 2022-2026 The N42 Authors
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

// TestParallelEIP7702DelegationSetAndClear runs a block of more than four
// transactions through Process and ProcessParallel. One transaction is a
// type-4 transaction whose authorization either sets a delegation (target
// address) or clears it (zero address); the others are plain transfers.
// Both paths must commit the same write sets and leave the same code,
// code hash and nonce on the authority. The clear case starts from a
// genesis where the authority is already delegated (the state block 1
// leaves behind).
func TestParallelEIP7702DelegationSetAndClear(t *testing.T) {
	for _, clearCase := range []bool{false, true} {
		name := "set"
		if clearCase {
			name = "clear"
		}
		t.Run(name, func(t *testing.T) { parallel7702Case(t, clearCase) })
	}
}

func parallel7702Case(t *testing.T, clearCase bool) {
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	ctx := context.Background()
	db := memdb.NewTestDB(t)

	zero := big.NewInt(0)
	cfg := &params.ChainConfig{
		ChainID: big.NewInt(1337), Consensus: params.Faker,
		HomesteadBlock: zero, TangerineWhistleBlock: zero, SpuriousDragonBlock: zero,
		ByzantiumBlock: zero, ConstantinopleBlock: zero, PetersburgBlock: zero,
		IstanbulBlock: zero, BerlinBlock: zero, LondonBlock: zero,
		ShanghaiTime: zero, CancunTime: zero, PragueTime: zero, StorageNetChangeTime: zero,
	}
	const nSend = 5
	keys := make([]*ecdsa.PrivateKey, nSend)
	addrs := make([]types.Address, nSend)
	alloc := conf.GenesisAlloc{}
	for i := range keys {
		k, err := crypto.GenerateKey()
		require.NoError(t, err)
		keys[i], addrs[i] = k, crypto.PubkeyToAddress(k.PublicKey)
		alloc[addrs[i]] = conf.GenesisAccount{Balance: "0x56bc75e2d63100000"}
	}
	authKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	authority := crypto.PubkeyToAddress(authKey.PublicKey)
	target := types.HexToAddress("0x3d8e2d77bca8c0ed68f6d4860444bad2cc2cd661")
	alloc[target] = conf.GenesisAccount{Balance: "0x0", Code: types.Hex2Bytes("600160005500")}
	authNonce := uint64(0)
	if clearCase {
		authNonce = 1
		delegation := append([]byte{0xef, 0x01, 0x00}, target[:]...)
		alloc[authority] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: delegation}
	} else {
		alloc[authority] = conf.GenesisAccount{Balance: "0x0"}
	}
	for _, d := range PragueSystemContractDeployments() {
		alloc[d.Address] = d.Account
	}
	alloc[params.BeaconRootsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: params.BeaconRootsCode}

	coinbase := types.HexToAddress("0x1111111111111111111111111111111111111111")
	genesis := &GenesisBlock{GenesisConfig: &conf.Genesis{
		Config: cfg, Alloc: alloc, GasLimit: 30_000_000, Difficulty: uint256.NewInt(0), Timestamp: 1,
		BaseFee: uint256.NewInt(1), Coinbase: coinbase,
	}}
	var gb *block.Block
	require.NoError(t, db.Update(ctx, func(tx kv.RwTx) error {
		b, _, werr := genesis.Write(tx)
		gb = b
		return werr
	}))
	bcIface, err := NewBlockChain(ctx, gb, coreTFakerEngine{}, db, nil, cfg)
	require.NoError(t, err)
	bc := bcIface.(*BlockChain)
	defer bc.Close()

	signer := transaction.NewLondonSigner(cfg.ChainID)
	delegateTo := types.Address{}
	if !clearCase {
		delegateTo = target
	}
	auth := &transaction.Authorization{ChainID: *uint256.MustFromBig(cfg.ChainID), Address: delegateTo, Nonce: authNonce}
	sig, err := crypto.Sign(func() []byte { h := auth.SigningHash(); return h[:] }(), authKey)
	require.NoError(t, err)
	auth.R = new(uint256.Int).SetBytes(sig[:32])
	auth.S = new(uint256.Int).SetBytes(sig[32:64])
	auth.V = uint256.NewInt(uint64(sig[64]))

	var txs []*transaction.Transaction
	setTx, err := transaction.SignTx(transaction.NewTx(&transaction.SetCodeTx{
		ChainID: uint256.MustFromBig(cfg.ChainID), Nonce: 0, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(2),
		Gas: 200_000, To: &authority, Value: uint256.NewInt(0), AuthList: transaction.AuthorizationList{auth},
	}), signer, keys[0])
	require.NoError(t, err)
	txs = append(txs, setTx)
	for i := 1; i < nSend; i++ {
		to := types.BytesToAddress([]byte{0xE0, byte(i)})
		tx, serr := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID: uint256.MustFromBig(cfg.ChainID), Nonce: 0, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(2),
			Gas: 50_000, To: &to, Value: uint256.NewInt(1000),
		}), signer, keys[i])
		require.NoError(t, serr)
		txs = append(txs, tx)
	}
	require.Greater(t, len(txs), 4)

	parent := bc.CurrentBlock()
	ph := parent.Header().(*block.Header)
	header := &block.Header{
		ParentHash: parent.Hash(), Number: new(uint256.Int).AddUint64(ph.Number, 1), GasLimit: ph.GasLimit,
		Time: ph.Time + 10, Coinbase: coinbase, BaseFee: uint256.NewInt(1), Difficulty: uint256.NewInt(1),
	}
	requests := ExecutionRequestsHash(nil)
	header.RequestsHash = &requests
	hf := func(n uint64) types.Hash { return types.Hash{} }
	engine := coreTFakerEngine{}
	proc := NewStateProcessor(cfg, bc, engine)

	var gas uint64
	require.NoError(t, bc.ChainDB.View(ctx, func(tx kv.Tx) error {
		ibs := state.New(state.NewPlainStateReader(tx))
		gp := new(common.GasPool)
		gp.AddGas(header.GasLimit)
		for i, txn := range txs {
			ibs.Prepare(txn.Hash(), types.Hash{}, i)
			if _, _, aerr := ApplyTransaction(cfg, hf, engine, nil, gp, ibs, state.NewNoopWriter(), header, txn, &gas, vm2.Config{}); aerr != nil {
				return aerr
			}
		}
		return nil
	}))
	header.GasUsed = gas
	blk := block.NewBlockFromReceipt(header, txs, nil, nil, nil).(*block.Block)
	require.True(t, proc.ParallelApplicable(blk), "the parallel path must run for this block")

	type out struct {
		rec      writeSet
		gas      uint64
		code     []byte
		codeHash types.Hash
		nonce    uint64
	}
	run := func(parallel bool) out {
		var o out
		require.NoError(t, bc.ChainDB.View(ctx, func(tx kv.Tx) error {
			reader := state.NewPlainStateReader(tx)
			ibs := state.New(reader)
			var ferr error
			if parallel {
				require.True(t, proc.ParallelApplicable(blk), "the block would run serial")
				_, _, _, o.gas, ferr = proc.ProcessParallel(blk, ibs, reader, state.NewNoopWriter(), hf)
			} else {
				_, _, _, o.gas, ferr = proc.Process(blk, ibs, reader, state.NewNoopWriter(), hf)
			}
			if ferr != nil {
				return ferr
			}
			o.code = append([]byte(nil), ibs.GetCode(authority)...)
			o.codeHash = ibs.GetCodeHash(authority)
			o.nonce = ibs.GetNonce(authority)
			o.rec = commitWrites(t, ibs, cfg.Rules(header.Number.Uint64()))
			return nil
		}))
		return o
	}
	serial, par := run(false), run(true)
	require.Equal(t, serial.gas, par.gas, "gas")
	require.NotEmpty(t, serial.rec.acc, "serial write set is empty: harness broken")
	require.NotEmpty(t, par.rec.acc, "parallel write set is empty")
	require.Equal(t, authNonce+1, serial.nonce, "serial: the authorization must have been applied")
	if clearCase {
		require.Empty(t, serial.code, "serial: the delegation must be cleared")
	} else {
		require.Equal(t, append([]byte{0xef, 0x01, 0x00}, target[:]...), serial.code, "serial: the delegation must be set")
	}
	require.Equal(t, serial.nonce, par.nonce, "authority nonce")
	require.Equal(t, serial.code, par.code, "authority code")
	require.Equal(t, serial.codeHash, par.codeHash, "authority code hash")
	requireSameWrites(t, serial.rec, par.rec, "serial vs parallel")
}
