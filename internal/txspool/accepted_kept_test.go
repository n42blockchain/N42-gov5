// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package txspool

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
)

// fullQueuePool is a pool that validates and whose queue is at its limit with
// transactions above a nonce gap.
func fullQueuePool(t *testing.T) (*TxsPool, *mockReadState) {
	pool, state := newTestQueuesPool(t)
	pool.config = profile1Limits(t)
	pool.config.AccountQueue, pool.config.GlobalQueue = 64, 256
	pool.effectiveGlobalSlots.Store(pool.config.GlobalSlots)
	pool.chainconfig, _ = r7Configs()
	v := g49NewValidationPool()
	pool.bc, pool.gasPrice, pool.eip2718, pool.eip1559, pool.istanbul = v.bc, v.gasPrice, true, true, v.istanbul
	pool.ctx, pool.cancel = context.WithCancel(context.Background())
	currentBlock(pool.bc).(*txpoolBlockStub).gasLimit = pool.currentMaxGas
	var gapped []*transaction.Transaction
	for range 4 {
		gapped = append(gapped, pool.newSenderTxs(t, state, 5, 64)...)
	}
	pool.lockedAdd(t, gapped...)
	pool.runReorg(make(chan struct{}), nil, nil, map[types.Address]*txsSortedMap{})
	if n := queuedSlots(pool); n != pool.config.GlobalQueue {
		t.Fatalf("%d queued, want %d", n, pool.config.GlobalQueue)
	}
	return pool, state
}

// newSenderTxs signs count transactions of a new sender, from nonce first on.
func (pool *TxsPool) newSenderTxs(t *testing.T, state *mockReadState, first uint64, count int) []*transaction.Transaction {
	key, from := generateTestKey()
	state.balances[from] = uint256.NewInt(1e18)
	signer := transaction.LatestSignerForChainID(pool.chainconfig.ChainID)
	txs := make([]*transaction.Transaction, count)
	for i := range txs {
		tx, err := transaction.SignNewTx(key, signer, &transaction.LegacyTx{Nonce: first + uint64(i), GasPrice: uint256.NewInt(10),
			Gas: 21000, To: &types.Address{9}, Value: uint256.NewInt(1)})
		if err != nil {
			t.Fatal(err)
		}
		tx.SetFrom(from)
		txs[i] = tx
	}
	return txs
}

func (pool *TxsPool) lockedAdd(t *testing.T, txs ...*transaction.Transaction) *accountSet {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	errs, dirty := pool.addTxsLocked(txs, false, nil)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("transaction %d: %v", i, err)
		}
	}
	return dirty
}

// A batch that comes in after a run was started and before it has the lock is
// executable after that run, although the queue is full; its own run finds nothing left
// to do. The same for a run with a new head.
func TestBatchBeforeTheLockOfARunIsKept(t *testing.T) {
	for name, reset := range map[string]*txspoolResetRequest{"batch": nil, "head": {}} {
		pool, state := fullQueuePool(t)
		txs := pool.newSenderTxs(t, state, 0, 5)
		from := *txs[0].From()
		own := pool.lockedAdd(t, txs...)
		check := func(run string) {
			t.Helper()
			if l := pool.pending[from]; l == nil || l.Len() != len(txs) || pool.queue[from] != nil {
				t.Fatalf("%s, %s run: not all %d are executable", name, run, len(txs))
			}
			if n := queuedSlots(pool); n != pool.config.GlobalQueue || pool.unpromoted != nil {
				t.Fatalf("%s, %s run: %d queued, senders left %v", name, run, n, pool.unpromoted)
			}
		}
		pool.runReorg(make(chan struct{}), reset, newAccountSet(queueAddr(0)), map[types.Address]*txsSortedMap{})
		check("earlier")
		pool.runReorg(make(chan struct{}), nil, own, map[types.Address]*txsSortedMap{})
		check("own")
	}
}

// Many callers send executable transactions while the queue is full: what the pool
// accepts is executable when the callers are done.
func TestAcceptedTransactionsAreKept(t *testing.T) {
	pool, state := fullQueuePool(t)
	pool.reqResetCh, pool.reqPromoteCh = make(chan *txspoolResetRequest), make(chan *accountSet)
	pool.reorgDoneCh, pool.queueTxEventCh = make(chan chan struct{}), make(chan *transaction.Transaction)
	const callers, batches = 16, 40
	var txs [callers][batches][]*transaction.Transaction
	for c := range callers {
		for b := range batches {
			txs[c][b] = pool.newSenderTxs(t, state, 0, 2)
		}
	}
	pool.wg.Add(1)
	pool.schedulerLive.Store(true)
	go pool.scheduleLoop()
	defer pool.wg.Wait()
	defer pool.cancel()
	var callersDone sync.WaitGroup
	for c := range callers {
		callersDone.Add(1)
		go func() {
			defer callersDone.Done()
			for _, batch := range txs[c] {
				for _, err := range pool.AddRemotes(batch) {
					if err != nil {
						t.Error(err)
					}
				}
			}
		}()
	}
	callersDone.Wait()
	select {
	case <-pool.requestPromoteExecutables(newAccountSet()):
	case <-time.After(30 * time.Second):
		t.Fatal("no run")
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	kept := 0
	for _, l := range pool.pending {
		kept += l.Len()
	}
	if want := 2 * callers * batches; kept != want {
		t.Fatalf("%d of %d accepted transactions are executable", kept, want)
	}
}

// A run promotes the senders it was started with, noted by the pool or not.
func TestRunPromotesItsOwnSenders(t *testing.T) {
	pool, state := newTestQueuesPool(t)
	from := queueAddr(0)
	state.balances[from] = uint256.NewInt(1e18)
	tx := sizedTx(from, 0, 10, 0)
	if _, err := pool.enqueueTx(tx.Hash(), tx, false, true); err != nil {
		t.Fatal(err)
	}
	pool.runReorg(make(chan struct{}), nil, newAccountSet(from), map[types.Address]*txsSortedMap{})
	if l := pool.pending[from]; l == nil || l.Len() != 1 {
		t.Fatal("not promoted")
	}
}
