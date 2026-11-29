// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common"
	avmcommon "github.com/n42blockchain/N42/common/avmutil"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	internalcore "github.com/n42blockchain/N42/internal"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// SSTORE(calldata[0:32], calldata[32:64]); STOP.
var boundaryStoreRuntime = []byte{0x60, 0x20, 0x35, 0x60, 0x00, 0x35, 0x55, 0x00}

var boundaryContract = types.HexToAddress("0x5800000000000000000000000000000000000058")

type boundaryChain struct {
	cfg     *params.ChainConfig
	keys    []*ecdsa.PrivateKey
	addrs   []types.Address
	genesis *internalcore.GenesisBlock
}

func newBoundaryChain(t *testing.T) *boundaryChain {
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	c := &boundaryChain{cfg: &params.ChainConfig{
		ChainID: big.NewInt(1337), Consensus: params.Faker,
		HomesteadBlock: big.NewInt(0), TangerineWhistleBlock: big.NewInt(0), SpuriousDragonBlock: big.NewInt(0),
		ByzantiumBlock: big.NewInt(0), ConstantinopleBlock: big.NewInt(0), PetersburgBlock: big.NewInt(0),
		IstanbulBlock: big.NewInt(0), BerlinBlock: big.NewInt(0), LondonBlock: big.NewInt(0),
	}}
	alloc := conf.GenesisAlloc{boundaryContract: conf.GenesisAccount{Balance: "0x0", Code: boundaryStoreRuntime}}
	for i := 0; i < 2; i++ {
		k, err := crypto.ToECDSA(bytes.Repeat([]byte{byte(0x61 + i)}, 32))
		require.NoError(t, err)
		c.keys = append(c.keys, k)
		c.addrs = append(c.addrs, crypto.PubkeyToAddress(k.PublicKey))
		alloc[c.addrs[i]] = conf.GenesisAccount{Balance: "0x56bc75e2d63100000"}
	}
	c.genesis = &internalcore.GenesisBlock{GenesisConfig: &conf.Genesis{
		Config: c.cfg, Alloc: alloc, GasLimit: 30_000_000, Difficulty: uint256.NewInt(0),
		Timestamp: 1, BaseFee: uint256.NewInt(1), Coinbase: types.HexToAddress("0x1111111111111111111111111111111111111111"),
	}}
	return c
}

func (c *boundaryChain) open(t *testing.T) (kv.RwDB, *internalcore.BlockChain) {
	db := memdb.NewTestDB(t)
	var g *block.Block
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		blk, _, err := c.genesis.Write(tx)
		g = blk
		return err
	}))
	bcIface, err := internalcore.NewBlockChain(context.Background(), g, apiXFakerEngine{}, db, nil, c.cfg)
	require.NoError(t, err)
	bc := bcIface.(*internalcore.BlockChain)
	t.Cleanup(func() { bc.Close() })
	return db, bc
}

// build imports n blocks on bc (history inline). Every block moves a balance
// and rewrites slot 0, so each height has its own answer. It returns decoded
// copies for a second import.
func (c *boundaryChain) build(t *testing.T, db kv.RwDB, bc *internalcore.BlockChain, n int) []*block.Block {
	signer := transaction.NewLondonSigner(c.cfg.ChainID)
	var out []*block.Block
	for b := 1; b <= n; b++ {
		var slot, val [32]byte
		val[31] = byte(b)
		mk := func(from int, nonce uint64, to types.Address, value uint64, data []byte) *transaction.Transaction {
			tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
				ChainID: uint256.MustFromBig(c.cfg.ChainID), Nonce: nonce, GasTipCap: uint256.NewInt(1),
				GasFeeCap: uint256.NewInt(2), Gas: 200_000, To: &to, Value: uint256.NewInt(value), Data: data,
			}), signer, c.keys[from])
			require.NoError(t, err)
			return tx
		}
		txs := []*transaction.Transaction{
			mk(0, uint64(2*(b-1)), c.addrs[1], uint64(1000*b), nil),
			mk(0, uint64(2*(b-1)+1), boundaryContract, 0, append(slot[:], val[:]...)),
		}
		parent := bc.CurrentBlock()
		ph := parent.Header().(*block.Header)
		header := &block.Header{
			ParentHash: parent.Hash(), Number: uint256.NewInt(ph.Number.Uint64() + 1), GasLimit: ph.GasLimit,
			Time: ph.Time + 10, Coinbase: ph.Coinbase, BaseFee: uint256.NewInt(1), Difficulty: uint256.NewInt(1),
		}
		var (
			receipts block.Receipts
			used     uint64
			ibs      *state.IntraBlockState
		)
		require.NoError(t, db.View(context.Background(), func(rtx kv.Tx) error {
			ibs = state.New(state.NewPlainStateReader(rtx))
			gp := new(common.GasPool)
			gp.AddGas(header.GasLimit)
			for i, tx := range txs {
				ibs.Prepare(tx.Hash(), types.Hash{}, i)
				r, _, err := internalcore.ApplyTransaction(c.cfg, nil, apiXFakerEngine{}, nil, gp, ibs, state.NewNoopWriter(), header, tx, &used, vm2.Config{})
				if err != nil {
					return err
				}
				receipts = append(receipts, r)
			}
			return nil
		}))
		header.GasUsed, header.Root = used, ibs.IntermediateRoot()
		header.ReceiptHash, header.Bloom = hash.DeriveSha(receipts), block.CreateBloom(receipts)
		bi, _, _, err := apiXFakerEngine{}.FinalizeAndAssemble(bc, header, ibs, txs, nil, receipts)
		require.NoError(t, err)
		blk := bi.(*block.Block)
		raw, err := blk.Marshal()
		require.NoError(t, err)
		cp := new(block.Block)
		require.NoError(t, cp.Unmarshal(raw))
		k, err := bc.InsertChain([]block.IBlock{blk})
		require.NoError(t, err)
		require.Equal(t, 1, k)
		out = append(out, cp)
	}
	return out
}

type boundaryAnswer struct {
	balance, storage string
	err              error
}

func boundaryQuery(t *testing.T, bca *BlockChainAPI, addr types.Address, bn jsonrpc.BlockNumberOrHash) boundaryAnswer {
	ctx := context.Background()
	bal, err := bca.GetBalance(ctx, avmcommon.Address(addr), bn)
	if err != nil {
		_, serr := bca.GetStorageAt(ctx, boundaryContract, "0x0", bn)
		require.ErrorIs(t, serr, changeset.ErrHistoryNotYetAvailable, "storage must be refused with balance")
		return boundaryAnswer{err: err}
	}
	st, err := bca.GetStorageAt(ctx, boundaryContract, "0x0", bn)
	require.NoError(t, err, "storage refused while balance answered")
	return boundaryAnswer{balance: bal.String(), storage: st.String()}
}

// A node imports blocks A..B with deferred catch-up history (blocks before A
// inline, after B live while the index lag lasts). At A-1, A, B and B+1 it
// refuses historical state before the backfill; latest is answered; after
// the backfill every height answers exactly what the inline node answers.
func TestHistoricalStateAtGapBoundary(t *testing.T) {
	const (
		n    = 14
		gapA = 5
		gapB = 9
	)
	c := newBoundaryChain(t)
	refDB, refBC := c.open(t)
	blocks := c.build(t, refDB, refBC, n)

	db, bc := c.open(t)
	bc.SetCatchUpDeferHistory(true)
	var release func()
	for i, b := range blocks {
		num := uint64(i + 1)
		if num == gapA {
			release = bc.DeferHistoryForCatchUp()
		}
		k, err := bc.InsertChain([]block.IBlock{b})
		require.NoError(t, err)
		require.Equal(t, 1, k)
		if num == gapB {
			release()
		}
	}
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		from, to, ok, err := changeset.StagedRange(tx)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []uint64{gapA, gapB}, []uint64{from, to})
		lag, ok, err := changeset.ReadHistoryLag(tx)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, changeset.HistoryLag{From: gapA, To: n}, lag)
		return nil
	}))

	newAPI := func(db kv.RwDB, bc *internalcore.BlockChain) *BlockChainAPI {
		return NewBlockChainAPI(&API{db: db, bc: bc, engine: apiXFakerEngine{}, chainConfig: c.cfg, txspool: &mockEngineTxPool{}})
	}
	ref, got := newAPI(refDB, refBC), newAPI(db, bc)
	heights := []struct {
		name string
		bn   jsonrpc.BlockNumberOrHash
	}{
		{"A-1", jsonrpc.BlockNumberOrHashWithNumber(gapA - 1)},
		{"A", jsonrpc.BlockNumberOrHashWithNumber(gapA)},
		{"B", jsonrpc.BlockNumberOrHashWithNumber(gapB)},
		{"B+1", jsonrpc.BlockNumberOrHashWithNumber(gapB + 1)},
		{"head", jsonrpc.BlockNumberOrHashWithNumber(n)},
		{"latest", jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.LatestBlockNumber)},
	}
	addr := c.addrs[1]
	seen := map[string]bool{}
	for _, h := range heights {
		want := boundaryQuery(t, ref, addr, h.bn)
		require.NoError(t, want.err, "inline node at %s", h.name)
		seen[want.balance+want.storage] = true
	}
	require.Len(t, seen, 5, "each height must have its own answer (latest == head)")

	// Before the backfill: every height below the head is refused, the head
	// and latest are answered and match.
	for _, h := range heights {
		a := boundaryQuery(t, got, addr, h.bn)
		switch h.name {
		case "head", "latest":
			require.NoError(t, a.err, h.name)
			require.Equal(t, boundaryQuery(t, ref, addr, h.bn), a, h.name)
		default:
			require.ErrorIs(t, a.err, changeset.ErrHistoryNotYetAvailable, h.name)
			require.Contains(t, a.err.Error(), "history not yet available", h.name)
		}
	}

	bf := internalcore.NewHistoryGapBackfiller(db, nil)
	for i := 0; ; i++ {
		var g changeset.HistoryGap
		require.NoError(t, db.View(context.Background(), func(tx kv.Tx) (err error) {
			g, err = changeset.ReadHistoryGap(tx)
			return err
		}))
		if !g.Active {
			break
		}
		require.Less(t, i, 1000, "backfill did not finish")
		_, err := bf.Step()
		require.NoError(t, err)
	}

	// After: every height answers exactly what the inline node answers.
	for _, h := range heights {
		want, a := boundaryQuery(t, ref, addr, h.bn), boundaryQuery(t, got, addr, h.bn)
		require.NoError(t, a.err, h.name)
		require.Equal(t, want, a, h.name)
	}
}
