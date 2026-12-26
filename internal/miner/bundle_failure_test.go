// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/miner/builder"
)

// A bundle whose second transaction cannot run leaves nothing of itself in the block,
// and the block is built all the same. One whose first cannot run costs nothing.
func TestFailedBundle(t *testing.T) {
	for _, c := range []struct {
		name  string
		ran   bool // the first transaction of the bundle that fails can run
		other bool // the other bundle is in the block
	}{
		{"the second transaction fails", true, false},
		{"the first transaction fails", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := mnTNewChainFixture(t)
			pending := f.mnTSignedTransfer(t, 0, f.Senders[1], uint256.NewInt(1_000))
			w := mnTBareWorker(t, f, &mnTStubTxsPool{pending: mnTByAddr(f.Senders[0], pending)})
			w.coinbase, w.resubmitAdjustCh = f.Coinbase, make(chan *intervalAdjust, 10)
			w.bundlePool = builder.NewBundlePool()
			atomic.StoreInt32(&w.running, 1)
			sign := func(sender int, nonce, tip uint64) *transaction.Transaction {
				tx, err := transaction.SignNewTx(f.SenderKeys[sender], transaction.LatestSignerForChainID(f.Config.ChainID), &transaction.LegacyTx{
					Nonce: nonce, GasPrice: uint256.NewInt(tip), Gas: 21000, To: &f.Coinbase, Value: uint256.NewInt(7),
				})
				if err != nil {
					t.Fatal(err)
				}
				tx.SetFrom(f.Senders[sender])
				return tx
			}
			first := []*transaction.Transaction{sign(1, 9, 3e12)} // a gap in the nonces
			if c.ran {
				first = []*transaction.Transaction{sign(1, 0, 3e12), sign(1, 9, 3e12)}
			}
			good := sign(1, 0, 2e12)
			for _, txs := range [][]*transaction.Transaction{first, {good}} {
				if err := w.bundlePool.AddBundle(&builder.Bundle{BlockNumber: 1, Txs: txs}); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.commitWorkGuarded(&newWorkReq{base: w.committedBase(), timestamp: time.Now().Unix()}); err != nil {
				t.Fatal(err)
			}
			var led *task
			select {
			case led = <-w.taskCh:
			default:
				t.Fatal("no block was built")
			}
			want := []types.Hash{pending.Hash()}
			if c.other {
				want = []types.Hash{good.Hash(), pending.Hash()}
			}
			txs := led.block.Transactions()
			if len(txs) != len(want) {
				t.Fatalf("%d transactions in the block, want %d", len(txs), len(want))
			}
			for i, tx := range txs {
				if tx.Hash() != want[i] {
					t.Errorf("transaction %d is %s, want %s", i, tx.Hash(), want[i])
				}
			}
			if _, err := f.Chain.InsertChain([]block.IBlock{led.block}); err != nil {
				t.Errorf("the block is not valid: %v", err)
			}
		})
	}
}
