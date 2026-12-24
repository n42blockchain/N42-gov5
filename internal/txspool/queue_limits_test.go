// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package txspool

import (
	"encoding/binary"
	"runtime"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
)

func profile1Limits(t testing.TB) TxsPoolConfig {
	t.Helper()
	c := conf.DefaultTxPoolConfig()
	c.ClearLimits()
	c.FillLimits(true)
	return FromConf(c)
}

func queueAddr(i int) (a types.Address) {
	binary.BigEndian.PutUint32(a[:], uint32(i+1))
	return a
}

// senderR is a signature value of the sender's own: a hash doesn't cover the sender.
func senderR(from types.Address) *uint256.Int {
	return uint256.NewInt(uint64(binary.BigEndian.Uint32(from[:])))
}

func sizedTx(from types.Address, nonce, price uint64, data int) *transaction.Transaction {
	to := types.Address{9}
	return transaction.NewTx(&transaction.LegacyTx{Nonce: nonce, GasPrice: uint256.NewInt(price), Gas: 21000,
		From: &from, To: &to, Value: uint256.NewInt(1), Data: make([]byte, data), V: uint256.NewInt(27), R: senderR(from), S: uint256.NewInt(1)})
}

// limitsPool is a Profile 1 pool that takes transactions of senders 0 to n - 1.
func limitsPool(t *testing.T, n int) (*TxsPool, func(tx *transaction.Transaction)) {
	pool, state := newTestQueuesPool(t)
	pool.config = profile1Limits(t)
	pool.effectiveGlobalSlots.Store(pool.config.GlobalSlots)
	pool.chainconfig, _ = r7Configs()
	for i := range n {
		state.balances[queueAddr(i)] = uint256.NewInt(1e18)
	}
	return pool, func(tx *transaction.Transaction) {
		pool.all.Add(tx, false)
		pool.priced.Put(tx, false)
		if _, err := pool.enqueueTx(tx.Hash(), tx, false, false); err != nil {
			t.Fatal(err)
		}
	}
}

func (pool *TxsPool) settle() {
	accounts := make([]types.Address, 0, len(pool.queue))
	for a := range pool.queue {
		accounts = append(accounts, a)
	}
	pool.promoteExecutables(accounts)
	pool.truncatePending()
	pool.truncateQueue()
}

func queuedSlots(pool *TxsPool) (n uint64) {
	for _, l := range pool.queue {
		for _, tx := range l.Flatten() {
			n += uint64(numSlots(tx))
		}
	}
	return n
}

// Senders with a nonce gap cannot take the room of executable transactions,
// however large theirs are: each keeps its share, all together half the pool.
func TestGappedSendersDoNotTakeThePool(t *testing.T) {
	const honest, gapped = 200, 20
	for _, data := range []int{0, 40_000, txMaxSize - 512} {
		pool, add := limitsPool(t, honest+gapped)
		for i := range honest {
			for n := range uint64(5) {
				add(sizedTx(queueAddr(i), n, 10, 0))
			}
		}
		pool.settle()
		for i := honest; i < honest+gapped; i++ {
			for n := range pool.config.AccountQueue + 100 {
				add(sizedTx(queueAddr(i), 5+n, 11, data))
			}
			pool.settle()
			if l := pool.queue[queueAddr(i)]; l != nil {
				if s := pool.queueSize(l); s > pool.config.AccountQueue {
					t.Fatalf("data %d: a sender holds %d slots", data, s)
				}
			}
			if s := queuedSlots(pool); s > pool.config.GlobalQueue {
				t.Fatalf("data %d: %d slots wait, limit %d", data, s, pool.config.GlobalQueue)
			}
		}
		bytes := uint64(0)
		for _, l := range pool.queue {
			bytes += l.txs.bytes
		}
		// Large ones reach the limit in bytes, small ones that in slots.
		if s := queuedSlots(pool); s < pool.config.GlobalQueue-uint64(txMaxSize/txSlotSize) &&
			bytes < pool.config.QueueBytes-2*txMaxSize {
			t.Fatalf("data %d: %d slots and %d bytes wait, no limit was reached", data, s, bytes)
		}
		for i := range honest {
			if l := pool.pending[queueAddr(i)]; l == nil || l.Len() != 5 {
				t.Fatalf("data %d: sender %d lost executable transactions", data, i)
			}
		}
		if used := uint64(pool.all.Slots()); used > pool.config.GlobalQueue+5*honest {
			t.Fatalf("data %d: the pool counts %d slots", data, used)
		}
	}
}

// The lowest nonces stay when a sender is cut to its share, and off Profile 1 the
// limits count transactions.
func TestQueueLimitsCount(t *testing.T) {
	pool, add := limitsPool(t, 1)
	pool.config.AccountQueue, pool.config.GlobalQueue = 10, 100
	for n := range uint64(8) {
		add(sizedTx(queueAddr(0), 5+n, 10, 40_000)) // two slots each
	}
	pool.settle()
	l := pool.queue[queueAddr(0)].Flatten()
	if len(l) != 5 || l[0].Nonce() != 5 || l[4].Nonce() != 9 {
		t.Fatalf("%d left, want nonces 5 to 9", len(l))
	}
	pool.config.GlobalQueue = 7
	pool.truncateQueue()
	if n := pool.queue[queueAddr(0)].Len(); n != 3 {
		t.Fatalf("%d left, want 3 in 7 slots", n)
	}
	pool.config.GlobalQueue = 2 // four slots too many, in two of three transactions
	pool.truncateQueue()
	if n := pool.queue[queueAddr(0)].Len(); n != 1 {
		t.Fatalf("%d left, want 1 in 2 slots", n)
	}

	pool, add = limitsPool(t, 1)
	pool.chainconfig = nil
	pool.config.AccountQueue, pool.config.GlobalQueue = 4, 100
	for n := range uint64(8) {
		add(sizedTx(queueAddr(0), 5+n, 10, 40_000))
	}
	if pool.settle(); pool.queue[queueAddr(0)].Len() != 4 {
		t.Fatalf("off Profile 1: %d left, want 4", pool.queue[queueAddr(0)].Len())
	}
	pool.config.GlobalQueue = 1
	if pool.truncateQueue(); pool.queue[queueAddr(0)].Len() != 1 {
		t.Fatalf("off Profile 1: %d left, want 1", pool.queue[queueAddr(0)].Len())
	}
}

// TestPoolMemoryPerSlot: a slot stands for 32 KiB of a transaction as sent. With
// plain data it takes twice that, the encoding being kept beside the fields; a long
// access list takes about three times.
func TestPoolMemoryPerSlot(t *testing.T) {
	p1 := profile1Limits(t)
	slots := int(p1.GlobalSlots+p1.GlobalQueue) / 16
	for _, size := range []int{0, txMaxSize - 512} {
		pool, _ := newTestQueuesPool(t)
		pool.config = p1
		heap := func() uint64 {
			runtime.GC()
			runtime.GC()
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			return m.HeapAlloc
		}
		before, count := heap(), 0
		for ; ; count++ {
			tx := sizedTx(queueAddr(count/1024), uint64(5+count%1024), 10, size)
			if pool.all.Slots()+numSlots(tx) > slots {
				break
			}
			pool.all.Add(tx, false)
			pool.priced.Put(tx, false)
			if _, err := pool.enqueueTx(tx.Hash(), tx, false, false); err != nil {
				t.Fatal(err)
			}
		}
		perSlot := (heap() - before) / uint64(slots)
		t.Logf("%d transactions with %d data bytes: %d bytes a slot", count, size, perSlot)
		if perSlot > 2*txSlotSize+4096 {
			t.Fatalf("%d bytes a slot", perSlot)
		}
		runtime.KeepAlive(pool)
	}
}
