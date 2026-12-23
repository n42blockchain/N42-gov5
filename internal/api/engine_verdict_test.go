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
	cfg, alloc, from, sign := verdictSetup(t)
	tx := sign(0, types.Address{0x77})
	ctx, errLocal := context.Background(), errors.New("MDBX_MAP_FULL")

	rehash := func(p ExecutionPayloadV1) *ExecutionPayloadV1 {
		blk, err := executionPayloadV1ToBlock(&p)
		require.NoError(t, err)
		p.BlockHash = ethCompatibleBlockHash(blk, cfg)
		return &p
	}
	for name, ethEL := range map[string]bool{"eth-el": true, "n42": false} {
		builder := newBranchNode(t, cfg, alloc, ethEL)
		b1 := builder.build(t, builder.genesis, 10, 1, nil)
		b2 := builder.build(t, b1.BlockHash, 20, 2, nil)
		good := builder.build(t, b2.BlockHash, 30, 3, map[types.Address][]*transaction.Transaction{from: {tx}})
		start := func(t *testing.T) *branchNode {
			n := newBranchNode(t, cfg, alloc, ethEL)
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
					n.engine.SetStateAdapter(NewEngineStateAdapter(db, nil, cfg, &apiTestEngine{}))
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

// verdictSetup is a chain with one funded account and its signer.
func verdictSetup(t *testing.T) (*params.ChainConfig, conf.GenesisAlloc, types.Address, func(nonce uint64, to types.Address) *transaction.Transaction) {
	t.Helper()
	modules.N42Init()
	prevTables := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevTables })
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	from := crypto.PubkeyToAddress(key.PublicKey)
	zero := func() *big.Int { return big.NewInt(0) }
	cfg := &params.ChainConfig{
		ChainID: big.NewInt(1), Consensus: params.Faker, HomesteadBlock: zero(), TangerineWhistleBlock: zero(),
		SpuriousDragonBlock: zero(), ByzantiumBlock: zero(), ConstantinopleBlock: zero(), PetersburgBlock: zero(),
		IstanbulBlock: zero(), BerlinBlock: zero(), LondonBlock: zero(),
	}
	return cfg, conf.GenesisAlloc{from: {Balance: "0xde0b6b3a7640000"}}, from, func(nonce uint64, to types.Address) *transaction.Transaction {
		tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID: uint256.NewInt(1), Nonce: nonce, GasTipCap: uint256.NewInt(0), GasFeeCap: uint256.NewInt(7), Gas: 100_000, To: &to, Value: uint256.NewInt(5),
		}), transaction.NewLondonSigner(big.NewInt(1)), key)
		require.NoError(t, err)
		return tx
	}
}

// brokenNode puts n on a database that fails as fail says.
func brokenNode(n *branchNode, cfg *params.ChainConfig, ethEL bool, fail func(op, table string) error) *faultDB {
	db := &faultDB{RwDB: n.db, fail: fail}
	n.api.db, n.api.bc.(*canonicalCheckChainStub).db = db, db
	if ethEL {
		n.engine.SetStateAdapter(NewEngineStateAdapter(db, nil, cfg, &apiTestEngine{}))
	}
	return db
}

func (n *branchNode) requireNoVerdict(t *testing.T, p *ExecutionPayloadV1, want error) {
	t.Helper()
	status, err := n.engine.NewPayloadV1(context.Background(), p)
	require.Nil(t, status)
	require.ErrorIs(t, err, want)
	_, marked := n.api.engineOverlay.rejectedLatestValidHash(p.BlockHash)
	require.False(t, marked)
}

// Failed reads that used to look like "no code" and "no head block": the
// payload then ran on an empty contract, or on the state of its sibling.
func TestNewPayloadFailedCodeAndHeadReads(t *testing.T) {
	cfg, alloc, from, sign := verdictSetup(t)
	contract := types.Address{0xcc}
	alloc[contract] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: []byte{0x60, 1, 0x60, 0, 0x55, 0x00}} // SSTORE(0, 1)
	errLocal := errors.New("input/output error")
	failGet := func(want string) func(op, table string) error {
		return func(op, table string) error {
			if op == "get" && table == want {
				return errLocal
			}
			return nil
		}
	}
	for name, ethEL := range map[string]bool{"eth-el": true, "n42": false} {
		other := newBranchNode(t, cfg, alloc, ethEL)
		b1 := other.build(t, other.genesis, 10, 1, nil)
		b2 := other.build(t, b1.BlockHash, 21, 9, map[types.Address][]*transaction.Transaction{from: {sign(0, contract)}})
		t.Run(name+"/code", func(t *testing.T) {
			n := newBranchNode(t, cfg, alloc, ethEL)
			n.requireValid(t, b1)
			db := brokenNode(n, cfg, ethEL, failGet(modules.Code))
			n.requireNoVerdict(t, b2, errLocal)
			db.fail = nil
			n.requireValid(t, b2)
		})
		for _, table := range []string{modules.HeadBlockKey, modules.HeaderNumber} {
			t.Run(name+"/sibling/"+table, func(t *testing.T) {
				n := newBranchNode(t, cfg, alloc, ethEL)
				require.Equal(t, b1.BlockHash, n.build(t, n.genesis, 10, 1, nil).BlockHash)
				n.build(t, b1.BlockHash, 20, 2, map[types.Address][]*transaction.Transaction{from: {sign(0, types.Address{0x77})}})
				db := brokenNode(n, cfg, ethEL, failGet(table))
				n.requireNoVerdict(t, b2, errLocal)
				db.fail = nil
				n.requireValid(t, b2)
			})
		}
	}
}

// The root computation panics on a failed write; its own message must reach
// the caller, which recovers it.
func TestNewPayloadRootPanicKeepsItsMessage(t *testing.T) {
	cfg, alloc, from, sign := verdictSetup(t)
	n := newBranchNode(t, cfg, alloc, true)
	b1 := n.build(t, n.genesis, 10, 1, nil)
	other := newBranchNode(t, cfg, alloc, true)
	other.build(t, other.genesis, 10, 1, nil)
	b2 := other.build(t, b1.BlockHash, 20, 2, map[types.Address][]*transaction.Transaction{from: {sign(0, types.Address{0x77})}})
	brokenNode(n, cfg, true, func(op, table string) error {
		if op == "put" && table == kv.HashedAccounts {
			return errors.New("MDBX_MAP_FULL")
		}
		return nil
	})
	defer func() { require.Contains(t, recover(), "MDBX_MAP_FULL") }()
	_, err := n.engine.NewPayloadV1(context.Background(), b2)
	require.ErrorContains(t, err, "MDBX_MAP_FULL")
	panic("MDBX_MAP_FULL") // an error instead of the panic is as good
}

// A local error while forkchoice persists a staged block leaves the block as
// it came: the next forkchoice persists it.
func TestForkchoicePersistRetriesAfterLocalError(t *testing.T) {
	cfg, alloc, from, sign := verdictSetup(t)
	other := newBranchNode(t, cfg, alloc, true)
	b1 := other.build(t, other.genesis, 10, 1, map[types.Address][]*transaction.Transaction{from: {sign(0, types.Address{0x77})}})
	for _, table := range []string{modules.Account, kv.HashedAccounts, modules.HeaderCanonical} {
		t.Run(table, func(t *testing.T) {
			n := newBranchNode(t, cfg, alloc, true)
			db := brokenNode(n, cfg, true, nil)
			n.requireValid(t, b1)
			forkchoice := func() (status string, err error) {
				defer func() {
					if r := recover(); r != nil {
						err = errors.New("panic")
					}
				}()
				r, err := n.engine.ForkchoiceUpdatedV1(context.Background(), &ForkchoiceStateV1{HeadBlockHash: b1.BlockHash}, nil)
				if err != nil {
					return "", err
				}
				return r.PayloadStatus.Status, nil
			}
			db.fail = func(op, tb string) error {
				if op == "put" && tb == table {
					return errors.New("MDBX_MAP_FULL")
				}
				return nil
			}
			status, err := forkchoice()
			require.NotEqual(t, PayloadStatusInvalid, status)
			t.Logf("with the fault: %q, %v", status, err)
			db.fail = nil
			status, err = forkchoice()
			require.NoError(t, err)
			require.Equal(t, PayloadStatusValid, status)
		})
	}
}
