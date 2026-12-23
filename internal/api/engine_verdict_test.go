// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
)

// faultDB is a database whose write transactions fail as fail says.
type faultDB struct {
	kv.RwDB
	fail func(op, table string) error
}

func (d *faultDB) check(op, table string) error {
	if d.fail == nil {
		return nil
	}
	return d.fail(op, table)
}

func (d *faultDB) BeginRw(ctx context.Context) (kv.RwTx, error) {
	if err := d.check("begin", ""); err != nil {
		return nil, err
	}
	tx, err := d.RwDB.BeginRw(ctx)
	if err != nil {
		return nil, err
	}
	return &faultTx{tx, d}, nil
}

type faultTx struct {
	kv.RwTx
	db *faultDB
}

func (tx *faultTx) GetOne(table string, key []byte) ([]byte, error) {
	if err := tx.db.check("get", table); err != nil {
		return nil, err
	}
	return tx.RwTx.GetOne(table, key)
}

func (tx *faultTx) Put(table string, k, v []byte) error {
	if err := tx.db.check("put", table); err != nil {
		return err
	}
	return tx.RwTx.Put(table, k, v)
}

// Ruling 51: INVALID only for a reason that lies in the payload. A failure of
// this node gives an error and leaves no mark; the payload is valid once the
// failure is over.
func TestNewPayloadLocalErrorIsNoVerdict(t *testing.T) {
	modules.N42Init()
	prevTables := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevTables })
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	from := crypto.PubkeyToAddress(key.PublicKey)
	zero := func() *big.Int { return big.NewInt(0) }
	cfg := params.ChainConfig{
		ChainID: big.NewInt(1), Consensus: params.Faker, HomesteadBlock: zero(), TangerineWhistleBlock: zero(),
		SpuriousDragonBlock: zero(), ByzantiumBlock: zero(), ConstantinopleBlock: zero(), PetersburgBlock: zero(),
		IstanbulBlock: zero(), BerlinBlock: zero(), LondonBlock: zero(),
	}
	alloc := conf.GenesisAlloc{from: {Balance: "0xde0b6b3a7640000"}}
	to := types.Address{0x77}
	tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
		ChainID: uint256.NewInt(1), GasTipCap: uint256.NewInt(0), GasFeeCap: uint256.NewInt(7), Gas: 50_000, To: &to, Value: uint256.NewInt(5),
	}), transaction.NewLondonSigner(big.NewInt(1)), key)
	require.NoError(t, err)
	ctx, errLocal := context.Background(), errors.New("MDBX_MAP_FULL")

	rehash := func(p ExecutionPayloadV1) *ExecutionPayloadV1 {
		blk, err := executionPayloadV1ToBlock(&p)
		require.NoError(t, err)
		p.BlockHash = ethCompatibleBlockHash(blk, &cfg)
		return &p
	}
	for name, ethEL := range map[string]bool{"eth-el": true, "n42": false} {
		builder := newBranchNode(t, &cfg, alloc, ethEL)
		b1 := builder.build(t, builder.genesis, 10, 1, nil)
		b2 := builder.build(t, b1.BlockHash, 20, 2, nil)
		good := builder.build(t, b2.BlockHash, 30, 3, map[types.Address][]*transaction.Transaction{from: {tx}})
		start := func(t *testing.T) *branchNode {
			n := newBranchNode(t, &cfg, alloc, ethEL)
			n.requireValid(t, b1)
			n.requireValid(t, b2)
			return n
		}

		for fault, fail := range map[string]func(op, table string) error{
			"no transaction": func(op, _ string) error { return map[string]error{"begin": errLocal}[op] },
			"failed read":    func(op, table string) error { return map[string]error{"get" + modules.Account: errLocal}[op+table] },
			"failed write":   func(op, _ string) error { return map[string]error{"put": errLocal}[op] },
		} {
			t.Run(name+"/"+fault, func(t *testing.T) {
				n := start(t)
				db := &faultDB{RwDB: n.db, fail: fail}
				n.api.db, n.api.bc.(*canonicalCheckChainStub).db = db, db
				if ethEL {
					n.engine.SetStateAdapter(NewEngineStateAdapter(db, nil, &cfg, &apiTestEngine{}))
				}
				status, err := n.engine.NewPayloadV1(ctx, good)
				require.Nil(t, status)
				require.ErrorIs(t, err, errLocal)
				_, marked := n.api.engineOverlay.rejectedLatestValidHash(good.BlockHash)
				require.False(t, marked)
				db.fail = nil
				n.requireValid(t, good)
			})
		}
		// The payload's own faults keep their verdict and their mark.
		gas, twice := *good, *good
		gas.GasUsed++
		twice.Transactions = append(twice.Transactions[:1:1], twice.Transactions[0]) // nonce too low
		for fault, bad := range map[string]*ExecutionPayloadV1{"gas used": rehash(gas), "bad transaction": rehash(twice)} {
			t.Run(name+"/"+fault, func(t *testing.T) {
				n := start(t)
				status, err := n.engine.NewPayloadV1(ctx, bad)
				require.NoError(t, err)
				require.Equal(t, PayloadStatusInvalid, status.Status)
				_, marked := n.api.engineOverlay.rejectedLatestValidHash(bad.BlockHash)
				require.True(t, marked)
				if ethEL { // so does the devp2p path
					for _, p := range []*ExecutionPayloadV1{b1, b2} {
						blk, err := executionPayloadV1ToBlock(p)
						require.NoError(t, err)
						ok, _, err := n.adapter.ExecutePayloadFromWireWithFullVerification(blk.(*block.Block), nil)
						require.NoError(t, err)
						require.True(t, ok)
					}
					blk, err := executionPayloadV1ToBlock(bad)
					require.NoError(t, err)
					ok, _, err := n.adapter.ExecutePayloadFromWireWithFullVerification(blk.(*block.Block), nil)
					require.NoError(t, err)
					require.False(t, ok)
				}
			})
		}
	}
}
