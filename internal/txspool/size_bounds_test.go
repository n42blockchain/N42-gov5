// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package txspool

import (
	"context"
	"errors"
	"math"
	"math/big"
	"math/rand"
	"slices"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/params"
)

// sizePool is a Profile 1 pool with small limits. put enters a transaction without
// the checks of add.
func sizePool(t *testing.T) (pool *TxsPool, put func(tx *transaction.Transaction)) {
	pool, _ = limitsPool(t, 0)
	pool.config.GlobalSlots, pool.config.AccountSlots = 400, 16
	pool.config.GlobalQueue, pool.config.AccountQueue = 200, 64
	pool.config.PendingBytes, pool.config.QueueBytes = 8<<20, 4<<20
	pool.effectiveGlobalSlots.Store(pool.config.GlobalSlots)
	v := g49NewValidationPool()
	pool.bc, pool.gasPrice, pool.eip2718, pool.eip1559, pool.istanbul = v.bc, v.gasPrice, true, true, v.istanbul
	pool.ctx, pool.queueTxEventCh = context.Background(), make(chan *transaction.Transaction, 1<<15)
	currentBlock(pool.bc).(*txpoolBlockStub).gasLimit = pool.currentMaxGas
	state := pool.currentState.(*mockReadState)
	return pool, func(tx *transaction.Transaction) {
		local := pool.locals.containsTx(tx)
		state.balances[*tx.From()] = uint256.NewInt(1e18)
		pool.all.Add(tx, local)
		pool.priced.Put(tx, local)
		if _, err := pool.enqueueTx(tx.Hash(), tx, local, false); err != nil {
			t.Fatal(err)
		}
	}
}

// checkSums compares every running sum of the pool with a recount and each class with
// its limits, and requires the executable nonces of a sender to follow one another.
func checkSums(t *testing.T, pool *TxsPool) {
	t.Helper()
	count := func(lists map[types.Address]*txsList) (slots, bytes uint64, n int) {
		for addr, l := range lists {
			var s, b uint64
			for _, tx := range l.txs.items {
				s += uint64(numSlots(tx))
				b += uint64(txWireSize(tx))
				if pool.all.Get(tx.Hash()) != tx {
					t.Fatalf("nonce %d of %x is not in the lookup", tx.Nonce(), addr[:4])
				}
			}
			if s != l.txs.slots || b != l.txs.bytes || l.Len() == 0 {
				t.Fatalf("a list of %d counts %d slots %d bytes, has %d and %d", l.Len(), l.txs.slots, l.txs.bytes, s, b)
			}
			slots, bytes, n = slots+s, bytes+b, n+l.Len()
		}
		return
	}
	ps, pb, pn := count(pool.pending)
	qs, qb, qn := count(pool.queue)
	if uint64(pool.all.Slots()) != ps+qs || pool.all.Bytes() != pb+qb || pool.all.Count() != pn+qn {
		t.Fatalf("the lookup counts %d slots %d bytes %d transactions, the lists hold %d, %d, %d",
			pool.all.Slots(), pool.all.Bytes(), pool.all.Count(), ps+qs, pb+qb, pn+qn)
	}
	c := pool.config
	if ps > pool.EffectiveGlobalSlots() || pb > c.PendingBytes || qs > c.GlobalQueue || qb > c.QueueBytes {
		t.Fatalf("executable: %d slots %d bytes, queued: %d slots %d bytes; limits %+v", ps, pb, qs, qb, c)
	}
	for addr, l := range pool.pending {
		next := pool.currentState.GetNonce(addr)
		for _, tx := range l.FlattenReadOnly() {
			if tx.Nonce() != next {
				t.Fatalf("sender %x: nonce %d where %d is due", addr[:4], tx.Nonce(), next)
			}
			next++
		}
		if got := pool.pendingNonces.get(addr); got != next {
			t.Fatalf("sender %x: the next nonce is %d, want %d", addr[:4], got, next)
		}
	}
}

func listOf(pool *TxsPool, first uint64, i int) *txsList {
	if first == 0 {
		return pool.pending[queueAddr(i)]
	}
	return pool.queue[queueAddr(i)]
}

// classes are the two classes by the first nonce of a sender.
var classes = map[string]uint64{"executable": 0, "queued": 5}

// Many senders with few small transactions: the class is filled up to its limit in
// slots. Of the executable ones those with the best tips stay whole.
func TestSizeLimitsManySmallSenders(t *testing.T) {
	for name, first := range classes {
		pool, put := sizePool(t)
		for i := range 1000 {
			for n := range uint64(5) {
				put(sizedTx(queueAddr(i), first+n, uint64(5000-i), 0))
			}
		}
		pool.settle()
		checkSums(t, pool)
		want := pool.config.GlobalQueue
		if first == 0 {
			want = pool.config.GlobalSlots
		}
		if n := uint64(pool.all.Count()); n != want {
			t.Fatalf("%s: %d left, want %d", name, n, want)
		}
		for i := 0; first == 0 && i < 80; i++ {
			if l := listOf(pool, first, i); l == nil || l.Len() != 5 {
				t.Fatalf("the sender with tip %d was cut", 5000-i)
			}
		}
	}
}

// Few senders with large transactions are cut, those with small ones are not. The
// executable class ends at its limit in bytes with the large senders alike; a queued
// one keeps its share.
func TestSizeLimitsFewLargeSenders(t *testing.T) {
	const small = 60
	for name, first := range classes {
		pool, put := sizePool(t)
		pool.config.GlobalSlots = 1000 // only the bytes bind
		pool.effectiveGlobalSlots.Store(1000)
		for i := range small {
			for n := range uint64(2) {
				put(sizedTx(queueAddr(i), first+n, 1, 0))
			}
		}
		pool.settle()
		size := uint64(0)
		for i := small; i < small+3; i++ {
			for n := range uint64(60) {
				tx := sizedTx(queueAddr(i), first+n, 1000, 100_000)
				size = uint64(txWireSize(tx))
				put(tx)
			}
		}
		pool.settle()
		checkSums(t, pool)
		for i := range small {
			if l := listOf(pool, first, i); l == nil || l.Len() != 2 {
				t.Fatalf("%s: small sender %d was cut", name, i)
			}
		}
		var lens []int
		for i := small; i < small+3; i++ {
			lens = append(lens, listOf(pool, first, i).Len())
		}
		if first != 0 {
			if share := int(pool.config.QueueBytes / queueSenderShare / size); slices.Min(lens) != share || slices.Max(lens) != share {
				t.Fatalf("queued: the large senders hold %v, their share is %d", lens, share)
			}
			continue
		}
		if slices.Max(lens)-slices.Min(lens) > 1 {
			t.Fatalf("the large senders hold %v", lens)
		}
		if used := pool.all.Bytes(); used+size <= pool.config.PendingBytes {
			t.Fatalf("%d bytes are left in the class, %d were allowed", used, pool.config.PendingBytes)
		}
	}
}

// Senders with a single large transaction each give way before small ones that pay
// less: a sender under an equal share loses nothing.
func TestSizeLimitsSingleLargeTransactions(t *testing.T) {
	pool, put := sizePool(t)
	pool.config.PendingBytes = 1 << 20
	for i := range 50 {
		put(sizedTx(queueAddr(i), 0, 1, 0))
	}
	for i := 50; i < 70; i++ {
		put(sizedTx(queueAddr(i), 0, uint64(1000+i), 120_000))
	}
	pool.settle()
	checkSums(t, pool)
	for i := range 70 {
		if l := pool.pending[queueAddr(i)]; (l != nil) != (i < 50 || i >= 62) {
			t.Fatalf("sender %d: in the pool %v", i, l != nil)
		}
	}
}

// Local senders are bounded too. They keep everything while others can give way.
func TestSizeLimitsLocals(t *testing.T) {
	for name, first := range classes {
		for _, data := range []int{0, 100_000} {
			pool, put := sizePool(t)
			for i := range 3 {
				pool.locals.add(queueAddr(i))
			}
			fill := func(i, n int) {
				for n := range uint64(n) {
					put(sizedTx(queueAddr(i), first+n, uint64(10+i), data))
				}
			}
			for i := range 3 {
				fill(i, 10)
			}
			for i := 3; i < 20; i++ {
				fill(i, 40)
			}
			pool.settle()
			checkSums(t, pool)
			for i := range 3 {
				if l := listOf(pool, first, i); l == nil || l.Len() != 10 {
					t.Fatalf("%s, data %d: local sender %d was cut before the others", name, data, i)
				}
			}
			pool, put = sizePool(t)
			for i := range 3 {
				pool.locals.add(queueAddr(i))
				fill(i, 300)
			}
			pool.settle()
			checkSums(t, pool)
			if pool.all.Count() == 0 || pool.all.Count() == 900 {
				t.Fatalf("%s, data %d: %d left", name, data, pool.all.Count())
			}
		}
	}
}

// Queued transactions, however many and whatever they pay, take none of the
// executable ones out, and those of one sender don't take the place of another's.
func TestQueuedLeaveExecutableAlone(t *testing.T) {
	pool, put := sizePool(t)
	for i := range 80 {
		for n := range uint64(5) {
			put(sizedTx(queueAddr(i), n, 1, 0))
		}
	}
	pool.settle()
	for i := 80; i < 200; i++ {
		for n := range uint64(20) {
			put(sizedTx(queueAddr(i), 5+n, 1000, 60_000))
		}
	}
	pool.settle()
	checkSums(t, pool)
	for i := range 80 {
		if l := pool.pending[queueAddr(i)]; l == nil || l.Len() != 5 {
			t.Fatalf("sender %d lost executable transactions", i)
		}
	}
}

// While the pool is full add refuses what comes, local or not and whatever it pays,
// and drops nothing. After the next cut there is room again.
func TestAddRefusesWhileFull(t *testing.T) {
	for _, data := range []int{0, 100_000} {
		pool, _ := sizePool(t)
		if data > 0 {
			pool.config.GlobalSlots = 4000
			pool.effectiveGlobalSlots.Store(4000)
		}
		state := pool.currentState.(*mockReadState)
		add := func(i int, n, price uint64, local bool) error {
			state.balances[queueAddr(i)] = uint256.NewInt(1e18)
			_, err := pool.add(poolTx(queueAddr(i), n, price, data), local, nil)
			return err
		}
		n := 0
		for ; ; n++ {
			if err := add(n/50, uint64(n%50), 10, false); errors.Is(err, ErrTxPoolOverflow) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
		}
		limit := pool.config.PendingBytes + pool.config.QueueBytes + roomBytes
		if data > 0 && (pool.all.Bytes() > limit || pool.all.Bytes()+110_000 < limit) {
			t.Fatalf("full at %d bytes, want %d", pool.all.Bytes(), limit)
		}
		if data == 0 && pool.all.Slots() != 400+100+200 {
			t.Fatalf("full at %d slots, want 700", pool.all.Slots())
		}
		for _, local := range []bool{false, true} {
			if err := add(900, 0, 1_000_000, local); !errors.Is(err, ErrTxPoolOverflow) || pool.all.Count() != n {
				t.Fatalf("local %v: %v, %d left of %d", local, err, pool.all.Count(), n)
			}
		}
		pool.settle()
		checkSums(t, pool)
		if err := add(900, 0, 1_000_000, true); err != nil {
			t.Fatal(err)
		}
		pool.settle()
		checkSums(t, pool)
		if pool.pending[queueAddr(900)] == nil {
			t.Fatal("the local transaction is not executable")
		}
	}
}

// What a build took from the pool doesn't change when the pool cuts the sender and
// takes in other transactions at the same nonces.
func TestCutLeavesTheSnapshotAlone(t *testing.T) {
	pool, put := sizePool(t)
	a := queueAddr(0)
	for n := range uint64(10) {
		put(sizedTx(a, n, 10, 0))
	}
	pool.settle()
	pool.publishPendingSnapshot()
	snap := (*pool.pendingSnap.Load())[a]
	before := slices.Clone(snap)
	pool.config.PendingBytes = uint64(txWireSize(before[0])) * 4
	pool.settle()
	checkSums(t, pool)
	kept := pool.pending[a].Len()
	if kept >= 10 || kept == 0 {
		t.Fatalf("%d left", kept)
	}
	pool.config.PendingBytes = 8 << 20
	for n := kept; n < 10; n++ {
		put(sizedTx(a, uint64(n), 99, 0))
	}
	pool.settle()
	if pool.pending[a].Len() != 10 || !slices.Equal(snap, before) {
		t.Fatal("the snapshot changed")
	}
}

// Transactions with a fee cap below the base fee, and what their senders have above
// them, give way before all others while the class is over its limits, and only so many
// as the limits ask for.
func TestCutStartsBelowTheBaseFee(t *testing.T) {
	for name, low := range map[string][]uint64{"single": {1}, "a high price above a low one": {1, 1000}, "a low price at the end": {5, 1}} {
		for _, c := range []struct{ bytes, local bool }{{false, false}, {true, false}, {false, true}} {
			bytes := c.bytes
			pool, put := sizePool(t)
			for i := 0; c.local && i < 470; i++ {
				pool.locals.add(queueAddr(i))
			}
			pool.priced.SetBaseFee(uint256.NewInt(5))
			if bytes {
				pool.config.GlobalSlots = 4000
				pool.effectiveGlobalSlots.Store(4000)
				pool.config.PendingBytes = 400 * uint64(txWireSize(sizedTx(queueAddr(0), 0, 5, 0)))
			}
			for i := range 70 {
				for n := range uint64(5) {
					put(sizedTx(queueAddr(i), n, 5, 0))
				}
			}
			for i := 70; i < 470; i++ {
				for n, price := range low {
					put(sizedTx(queueAddr(i), uint64(n), price, 0))
				}
			}
			pool.settle()
			checkSums(t, pool)
			for i := range 70 {
				if l := pool.pending[queueAddr(i)]; name != "a low price at the end" && (l == nil || l.Len() != 5) {
					t.Fatalf("%s, %+v: sender %d at the base fee was cut", name, c, i)
				}
			}
			below := 0
			for i := 70; i < 470; i++ {
				if l := pool.pending[queueAddr(i)]; l != nil && l.LastElement().GasPrice().Uint64() == 1 {
					below++
				}
			}
			if name == "a low price at the end" && below != 0 {
				t.Fatalf("%+v: %d below the base fee are left, others gave way", c, below)
			}
			left := pool.config.GlobalSlots - uint64(pool.all.Slots())
			if bytes {
				left = (pool.config.PendingBytes - pool.all.Bytes()) / 200
			}
			if left != 0 {
				t.Fatalf("%s, %+v: room for %d more is left", name, c, left)
			}
		}
	}
}

// Below the base fee those with the lowest fee cap give way first, whatever the order of
// the senders and wherever in its list a sender has the low one.
func TestCutBelowTheBaseFeeStartsAtTheLowest(t *testing.T) {
	pool, put := sizePool(t)
	pool.priced.SetBaseFee(uint256.NewInt(100))
	for i := range 60 {
		for n := range uint64(5) {
			put(sizedTx(queueAddr(i), n, 99, 0))
		}
	}
	for i := 60; i < 260; i++ {
		for n, price := range []uint64{99, 1} {
			put(sizedTx(queueAddr(i), uint64(n), price, 0))
		}
	}
	pool.settle()
	checkSums(t, pool)
	for i := range 60 {
		if l := pool.pending[queueAddr(i)]; l == nil || l.Len() != 5 {
			t.Fatalf("sender %d just below the base fee was cut", i)
		}
	}
	if n := pool.all.Count(); n != 400 {
		t.Fatalf("%d left, 400 have room", n)
	}
}

// A pool knows the base fee of the next block from its start on, where there is one, and
// a new head changes it.
func TestNewPoolHasTheBaseFee(t *testing.T) {
	p1, _ := r7Configs()
	london, before := *p1, *p1
	london.LondonBlock, before.LondonBlock = big.NewInt(0), nil
	header := &block.Header{Number: uint256.NewInt(1), Difficulty: uint256.NewInt(0), GasLimit: 30_000_000, GasUsed: 30_000_000, BaseFee: uint256.NewInt(8000)}
	for want, cfg := range map[uint64]*params.ChainConfig{9000: &london, 0: &before} {
		stub := &p1ChainStub{cfg: cfg, g49ConstructableChainStub: g49ConstructableChainStub{db: memdb.NewTestPoolDB(t),
			txpoolChainStub: txpoolChainStub{current: block.NewBlock(header, nil), blocks: map[types.Hash]block.IBlock{}}}}
		c := DefaultTxPoolConfig
		c.DynamicSizing, c.NoLocals = false, true
		ipool, err := NewTxsPoolWithConfig(context.Background(), stub, nil, c)
		if err != nil {
			t.Fatal(err)
		}
		pool := ipool.(*TxsPool)
		check := func(want uint64) {
			t.Helper()
			pool.mu.Lock()
			defer pool.mu.Unlock()
			if got := pool.priced.urgent.baseFee; (got == nil) != (want == 0) || got != nil && got.Uint64() != want {
				t.Fatalf("base fee %v, want %d", got, want)
			}
		}
		check(want)
		next := block.CopyHeader(header)
		next.Number, next.GasUsed = uint256.NewInt(2), next.GasLimit/2
		r7Reset(pool, nil, block.NewBlock(next, nil))
		check(want / 9 * 8)
		if err := pool.Stop(); err != nil {
			t.Fatal(err)
		}
	}
}

// Senders that lost everything for their price don't make the equal share of the others
// smaller.
func TestDroppedSendersHaveNoShare(t *testing.T) {
	pool, put := sizePool(t)
	pool.config.AccountSlots = 1000 // cut by tip only
	pool.priced.SetBaseFee(uint256.NewInt(5))
	for i, price := range []uint64{100, 50} {
		for n := range uint64(300 - 150*i) {
			put(sizedTx(queueAddr(i), n, price, 0))
		}
	}
	for i := 2; i < 12; i++ {
		put(sizedTx(queueAddr(i), 0, 1, 0))
	}
	pool.settle()
	checkSums(t, pool)
	if a, b := pool.pending[queueAddr(0)].Len(), pool.pending[queueAddr(1)].Len(); a != 250 || b != 150 {
		t.Fatalf("%d and %d left, want 250 and 150", a, b)
	}
}

// Below the limits nothing is dropped for its price.
func TestNoCutBelowTheLimits(t *testing.T) {
	pool, put := sizePool(t)
	pool.priced.SetBaseFee(uint256.NewInt(5))
	for i := range 400 {
		put(sizedTx(queueAddr(i), 0, 1, 0))
	}
	if pool.settle(); pool.all.Count() != 400 {
		t.Fatalf("%d of 400 left", pool.all.Count())
	}
}

// The largest sender does not lose its only transaction for its size: among senders
// with one each the lowest tip gives way.
func TestSizeLimitsKeepTheOnlyTransaction(t *testing.T) {
	pool, put := sizePool(t)
	pool.config.PendingBytes = 350_000
	for i, data := range []int{120_000, 100_000, 100_000, 100_000} {
		put(sizedTx(queueAddr(i), 0, uint64(100-i), data))
	}
	pool.settle()
	checkSums(t, pool)
	if pool.pending[queueAddr(0)] == nil || pool.pending[queueAddr(3)] != nil {
		t.Fatal("not the lowest tip gave way")
	}
}

// Off Profile 1 the limits in slots count transactions, whatever their size.
func TestSizeLimitsCountOffProfile1(t *testing.T) {
	pool, put := sizePool(t)
	pool.chainconfig = nil
	pool.config.GlobalSlots, pool.config.AccountSlots = 20, 2
	pool.effectiveGlobalSlots.Store(20)
	for i := range 4 {
		for n := range uint64(5) {
			put(sizedTx(queueAddr(i), n, 10, 40_000)) // two slots each
		}
	}
	if pool.settle(); pool.all.Count() != 20 {
		t.Fatalf("%d of 20 left", pool.all.Count())
	}
	put(sizedTx(queueAddr(4), 0, 10, 40_000))
	if pool.settle(); pool.all.Count() != 20 {
		t.Fatalf("%d left, want 20", pool.all.Count())
	}
}

// The largest number is no limit, in each of the limits that are added up.
func TestLargestLimitsAreNoLimits(t *testing.T) {
	for name, set := range map[string]func(c *TxsPoolConfig){
		"pendingbytes": func(c *TxsPoolConfig) { c.PendingBytes = math.MaxUint64 },
		"both bytes":   func(c *TxsPoolConfig) { c.PendingBytes, c.QueueBytes = math.MaxUint64, math.MaxUint64 },
		"globalqueue":  func(c *TxsPoolConfig) { c.GlobalQueue = math.MaxUint64 },
		"globalslots":  func(c *TxsPoolConfig) { c.GlobalSlots = math.MaxUint64 },
	} {
		pool, put := sizePool(t)
		pool.config.GlobalSlots = 4000
		set(&pool.config)
		pool.effectiveGlobalSlots.Store(pool.config.GlobalSlots)
		size := 100_000
		if name == "globalqueue" {
			size = 0
		}
		for i := range 6000 {
			if put(sizedTx(queueAddr(i), 0, 10, size)); size > 0 && i == 250 {
				break
			}
		}
		if !pool.hasRoom(poolTx(queueAddr(6000), 0, 10, size)) {
			t.Fatalf("%s: no room above %d slots, %d bytes", name, pool.all.Slots(), pool.all.Bytes())
		}
	}
	pool, put := sizePool(t)
	pool.config.AccountSlots = math.MaxUint64 // the first pass takes nothing, the second cuts by tip
	for i, n := range []uint64{200, 150, 100} {
		for nonce := range n {
			put(sizedTx(queueAddr(i), nonce, uint64(10-i), 0))
		}
	}
	pool.settle()
	checkSums(t, pool)
	if n := pool.pending[queueAddr(0)].Len(); n != 167 { // the next one ends at its share, 133
		t.Fatalf("the sender with the best tip holds %d, want 167", n)
	}
}

// poolTx is a transaction that add takes on the test chain.
func poolTx(from types.Address, nonce, price uint64, data int) *transaction.Transaction {
	p1, _ := r7Configs()
	to := types.Address{9}
	return transaction.NewTx(&transaction.LegacyTx{Nonce: nonce, GasPrice: uint256.NewInt(price), Gas: 21000 + 64*uint64(data),
		From: &from, To: &to, Value: uint256.NewInt(1), Data: make([]byte, data),
		V: uint256.NewInt(p1.ChainID.Uint64()*2 + 35), R: senderR(from), S: uint256.NewInt(1)})
}

// A flood of all kinds, with blocks, reorgs, replacements, removals and senders that
// run out of money: the pool never holds more than its limits and the room, and the
// running sums equal a recount.
func TestSizeLimitsUnderFlood(t *testing.T) {
	for seed := range int64(4) {
		rng := rand.New(rand.NewSource(seed))
		pool, _ := sizePool(t)
		state := pool.currentState.(*mockReadState)
		const senders = 60
		if seed%2 == 1 { // the bytes bind, not the slots
			pool.config.GlobalSlots, pool.config.GlobalQueue, pool.config.AccountQueue = 4000, 2000, 1000
			pool.effectiveGlobalSlots.Store(4000)
		}
		c := pool.config
		var refused, replaced, removed, mostBytes, mostSlots uint64
		for step := range 6_000 {
			i := rng.Intn(senders)
			a := queueAddr(i)
			if state.balances[a] == nil {
				state.balances[a] = uint256.NewInt(1e18)
			}
			nonce := state.nonces[a] + uint64(rng.Intn(40))
			if i%3 == 0 { // a nonce gap that never closes
				nonce += 100
			}
			data := []int{0, 200, 30_000, 120_000}[rng.Intn(4)]
			if seed%2 == 1 {
				data = 120_000
			}
			rep, err := pool.add(poolTx(a, nonce, uint64(1+rng.Intn(1000)), data), i < 4, nil)
			switch {
			case errors.Is(err, ErrTxPoolOverflow):
				refused++
			case err != nil && !errors.Is(err, ErrReplaceUnderpriced) && !errors.Is(err, ErrInsufficientFunds) && !errors.Is(err, ErrAlreadyKnown):
				t.Fatal(err)
			case rep:
				replaced++
			}
			mostBytes, mostSlots = max(mostBytes, pool.all.Bytes()), max(mostSlots, uint64(pool.all.Slots()))
			if pool.all.Bytes() > c.PendingBytes+c.QueueBytes+roomBytes || uint64(pool.all.Slots()) > c.GlobalSlots+c.GlobalSlots/4+c.GlobalQueue {
				t.Fatalf("seed %d, step %d: %d bytes, %d slots", seed, step, pool.all.Bytes(), pool.all.Slots())
			}
			if step%50 == 0 {
				if l := pool.pending[a]; l != nil {
					txs := l.FlattenReadOnly()
					pool.removeTx(txs[rng.Intn(len(txs))].Hash(), true)
					removed++
				}
			}
			if step%1000 != 999 {
				continue
			}
			for j := range senders {
				b := queueAddr(j)
				switch rng.Intn(6) {
				case 0, 1: // a block includes some
					state.nonces[b] += uint64(rng.Intn(5))
				case 2: // a reorg takes some back
					state.nonces[b] -= min(state.nonces[b], uint64(rng.Intn(3)))
				case 3:
					state.balances[b] = uint256.NewInt(uint64(rng.Intn(2)) * 1e18)
				}
			}
			done := make(chan struct{})
			pool.runReorg(done, &txspoolResetRequest{}, nil, map[types.Address]*txsSortedMap{})
			checkSums(t, pool)
		}
		t.Logf("seed %d: %d refused, %d replaced, %d removed, at most %d bytes and %d slots", seed, refused, replaced, removed, mostBytes, mostSlots)
		if refused == 0 || replaced == 0 || removed == 0 {
			t.Fatal("the flood misses a case")
		}
	}
}

// The same transaction in another form takes the old one's place in the sums.
func TestReplacedFormIsCounted(t *testing.T) {
	old, tx := sizedTx(queueAddr(0), 3, 10, 0), sizedTx(queueAddr(0), 3, 10, 100_000)
	l := newTxsList(true)
	l.Add(old, 10)
	l.txs.replace(old, tx)
	if l.txs.bytes != uint64(txWireSize(tx)) || l.txs.slots != uint64(numSlots(tx)) {
		t.Fatalf("%d bytes and %d slots after the replacement", l.txs.bytes, l.txs.slots)
	}
	lookup := newTxLookup()
	lookup.Add(old, false)
	if !lookup.replace(old, tx) || lookup.Bytes() != uint64(txWireSize(tx)) || lookup.Slots() != numSlots(tx) {
		t.Fatalf("the lookup counts %d bytes and %d slots", lookup.Bytes(), lookup.Slots())
	}
}
