// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"context"
	"math/big"
	"slices"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/miner/builder"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// droppingPool is a pool that takes transactions out on request.
type droppingPool struct {
	*mnTStubTxsPool
	dropped []types.Hash
}

func (p *droppingPool) DropTx(h types.Hash) { p.dropped = append(p.dropped, h) }

// malformedDeposit stores 7 in slot 3 of the deposit contract, then logs a
// DepositEvent without data, which no valid block may contain. Called with
// data, it stores and logs under another topic.
func malformedDeposit() []byte {
	code := hexutil.MustDecode("0x6007600355" + "36602e57" + "7f")
	code = append(code, vm2.DepositEventSignature[:]...)
	code = append(code, 0x5f, 0x5f, 0xa1, 0x00) // 0x2a: LOG1, STOP
	return append(code, 0x5b, 0x60, 0x01, 0x5f, 0x5f, 0xa1, 0x00)
}

// fillModes are the ways a leader fills a block; the names are the subtests'.
var fillModes = []string{"serial", "amsterdam", "parallel"}

// depositChain is a chain on the HotStuff engine, whose headers carry the real
// state root, with malformedDeposit as deposit contract.
func depositChain(t *testing.T, mode string) *mnTChainFixture {
	t.Helper()
	f := environmentChain(t, params.MainnetDepositContractAddress, malformedDeposit(), func(cfg *params.ChainConfig) {
		if mode != "amsterdam" { // the parallel fill refuses its rules
			cfg.OsakaTime, cfg.GlamsterdamTime = nil, nil
		}
		cfg.ShanghaiBlock, cfg.CancunBlock, cfg.StorageNetChangeTime = big.NewInt(0), big.NewInt(0), big.NewInt(0)
	})
	if mode == "parallel" {
		t.Setenv("N42_MINER_PARALLEL_FILL", "1")
		if !f.Chain.ParallelFillSupported(&block.Header{Number: uint256.NewInt(1), Time: 1}) {
			t.Fatal("the fill would run serial")
		}
	}
	return f
}

func (f *mnTChainFixture) call(t *testing.T, sender int, nonce, tipGwei uint64, to types.Address, value uint64, data []byte) *transaction.Transaction {
	t.Helper()
	tx, err := transaction.SignNewTx(f.SenderKeys[sender], transaction.LatestSignerForChainID(f.Config.ChainID), &transaction.DynamicFeeTx{
		ChainID: uint256.MustFromBig(f.Config.ChainID), Nonce: nonce, GasTipCap: uint256.NewInt(tipGwei * 1e9), GasFeeCap: uint256.NewInt(1e12),
		Gas: 1_000_000, To: &to, Value: uint256.NewInt(value), Data: data,
	})
	if err != nil {
		t.Fatal(err)
	}
	tx.SetFrom(f.Senders[sender])
	return tx
}

// A transaction whose log makes every block with it invalid is left out: the
// leader packs the others, a follower takes the block, and the pool loses the
// transaction. The sender's later ones wait for its nonce.
func TestLeaderLeavesOutBlockInvalidatingTransaction(t *testing.T) {
	for _, mode := range fillModes {
		t.Run(mode, func(t *testing.T) {
			f := depositChain(t, mode)
			deposit, to := f.Config.DepositContract(), types.HexToAddress("0xbeef")
			bad := f.call(t, 1, 1, 50, deposit, 0, nil)
			pending := map[types.Address][]*transaction.Transaction{
				f.Senders[0]: {f.call(t, 0, 0, 1, to, 5, nil), f.call(t, 0, 1, 1, deposit, 0, []byte{1}), f.call(t, 0, 2, 1, to, 6, nil)},
				f.Senders[1]: {f.call(t, 1, 0, 60, to, 7, nil), bad, f.call(t, 1, 2, 70, to, 8, nil)},
			}
			want := []types.Hash{pending[f.Senders[1]][0].Hash()}
			for _, tx := range pending[f.Senders[0]] {
				want = append(want, tx.Hash())
			}
			pool := &droppingPool{mnTStubTxsPool: &mnTStubTxsPool{pending: pending}}
			_, blk, receipts := leadAndFollowPool(t, f, pool, len(want))
			before := f.Chain.CurrentBlock().StateRoot()
			importLed(t, f, blk)
			if blk.StateRoot() == (types.Hash{}) || blk.StateRoot() == before {
				t.Fatalf("the header has no state root of its own: %x", blk.StateRoot())
			}

			for i, tx := range blk.Transactions() {
				if tx.Hash() != want[i] {
					t.Errorf("transaction %d is %x, want %x", i, tx.Hash(), want[i])
				}
				if receipts[i].Status != block.ReceiptStatusSuccessful {
					t.Errorf("transaction %d failed", i)
				}
			}
			if !slices.Equal(pool.dropped, []types.Hash{bad.Hash()}) {
				t.Errorf("the pool was asked to drop %x, want %x", pool.dropped, bad.Hash())
			}
			if err := f.DB.View(context.Background(), func(db kv.Tx) error {
				ibs := state.New(state.NewPlainStateReader(db))
				if n := ibs.GetNonce(f.Senders[1]); n != 1 {
					t.Errorf("nonce of the sender: %d, want 1", n)
				}
				if b := ibs.GetBalance(to); b.Uint64() != 5+6+7 {
					t.Errorf("recipient has %v", b)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Alone in the pool, it leaves an empty block, not a failed build. Nothing it
// wrote stays.
func TestLeaderBuildsWithOnlyABlockInvalidatingTransaction(t *testing.T) {
	for _, mode := range fillModes {
		t.Run(mode, func(t *testing.T) {
			f := depositChain(t, mode)
			pool := &droppingPool{mnTStubTxsPool: &mnTStubTxsPool{pending: mnTByAddr(f.Senders[0], f.call(t, 0, 0, 1, f.Config.DepositContract(), 0, nil))}}
			_, blk, _ := leadAndFollowPool(t, f, pool, 0)
			importLed(t, f, blk)
			if len(pool.dropped) != 1 {
				t.Errorf("%d transactions dropped, want 1", len(pool.dropped))
			}
		})
	}
}

// The same in a bundle: the block is built without the bundle.
func TestLeaderLeavesOutBundleWithBlockInvalidatingTransaction(t *testing.T) {
	f := depositChain(t, "serial")
	to := types.HexToAddress("0xbeef")
	good := f.call(t, 0, 0, 1, to, 5, nil)
	pool := &droppingPool{mnTStubTxsPool: &mnTStubTxsPool{pending: mnTByAddr(f.Senders[0], good)}}
	bundles := builder.NewBundlePool()
	if err := bundles.AddBundle(&builder.Bundle{BlockNumber: 1, Txs: []*transaction.Transaction{
		f.call(t, 1, 0, 60, to, 7, nil), f.call(t, 1, 1, 60, f.Config.DepositContract(), 0, nil),
	}}); err != nil {
		t.Fatal(err)
	}
	_, blk, _ := leadAndFollowPool(t, f, pool, 1, func(w *worker) { w.bundlePool = bundles })
	importLed(t, f, blk)
	if blk.Transactions()[0].Hash() != good.Hash() {
		t.Error("another transaction in the block")
	}
}
