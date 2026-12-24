// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.
//
// Pending and queued sub-queue helpers for TxsPool. Implements
// promotion from queued to pending once gaps are filled, demotion
// back on reorg and eviction by lowest effective tip using the
// common/prque priced heap.

package txspool

import (
	"sort"
	"time"

	"github.com/n42blockchain/N42/common/prque"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// promoteTx adds a transaction to the pending (processable) list of transactions
// and returns whether it was inserted or an older was better.
//
// Note, this method assumes the pool lock is held!
func (pool *TxsPool) promoteTx(addr types.Address, hash types.Hash, tx *transaction.Transaction) bool {
	if pool.pending[addr] == nil {
		pool.pending[addr] = newTxsList(true)
	}
	list := pool.pending[addr]

	inserted, old := list.Add(tx, pool.config.PriceBump)
	if !inserted {
		pool.all.Remove(hash)
		pool.priced.Removed(1)
		return false
	}
	if old != nil {
		pool.all.Remove(old.Hash())
		pool.priced.Removed(1)
	} else {
		pendingGauge.Inc()
	}
	pool.pendingNonces.set(addr, tx.Nonce()+1)
	pool.beats[addr] = time.Now()
	return true
}

// enqueueTx inserts a new transaction into the non-executable transaction queue.
//
// Note, this method assumes the pool lock is held!
func (pool *TxsPool) enqueueTx(hash types.Hash, tx *transaction.Transaction, local bool, addAll bool) (bool, error) {
	fromPtr := tx.From()
	if fromPtr == nil {
		return false, ErrInvalidSender
	}
	from := *fromPtr

	if pool.queue[from] == nil {
		pool.queue[from] = newTxsList(false)
	}
	inserted, old := pool.queue[from].Add(tx, pool.config.PriceBump)
	if !inserted {
		return false, ErrReplaceUnderpriced
	}
	if old != nil {
		pool.all.Remove(old.Hash())
		pool.priced.Removed(1)
	} else {
		queuedGauge.Inc()
	}

	if pool.all.Get(hash) == nil && !addAll {
		log.Error("Missing transaction in lookup set, please report the issue", "hash", hash)
	}
	if addAll {
		pool.all.Add(tx, local)
		pool.priced.Put(tx, local)
	}
	if _, exist := pool.beats[from]; !exist {
		pool.beats[from] = time.Now()
	}
	return old != nil, nil
}

// queueCost is what a transaction takes of the two queue limits: itself, and on
// Profile 1 its slots, the unit the size of the whole pool is counted in.
func (pool *TxsPool) queueCost(tx *transaction.Transaction) uint64 {
	if pool.chainconfig.IsProfile1() {
		return uint64(numSlots(tx))
	}
	return 1
}

func (pool *TxsPool) queueSize(list *txsList) uint64 {
	if !pool.chainconfig.IsProfile1() {
		return uint64(list.Len())
	}
	return list.txs.slots
}

// queueFit is how many transactions of a sender, lowest nonces first, are within
// its share of the queue.
func (pool *TxsPool) queueFit(list *txsList) int {
	maxBytes := pool.queueBytesPerSender()
	if pool.queueSize(list) <= pool.config.AccountQueue && list.txs.bytes <= maxBytes {
		return list.Len()
	}
	size, bytes := uint64(0), uint64(0)
	for i, tx := range list.FlattenReadOnly() {
		size += pool.queueCost(tx)
		bytes += uint64(txWireSize(tx))
		if size > pool.config.AccountQueue || bytes > maxBytes {
			return i
		}
	}
	return list.Len()
}

// promoteExecutables moves transactions that have become processable from the
// future queue to the set of pending transactions. During this process, all
// invalidated transactions (low nonce, low balance) are deleted.
func (pool *TxsPool) promoteExecutables(accounts []types.Address) []*transaction.Transaction {
	var promoted []*transaction.Transaction

	// One read transaction for the accounts that have a queue (see
	// demoteUnexecutables for the measurement).
	queued := make([]types.Address, 0, len(accounts))
	for _, addr := range accounts {
		if pool.queue[addr] != nil {
			queued = append(queued, addr)
		}
	}
	infos := pool.currentState.GetAccountsInfo(queued)
	for _, addr := range accounts {
		list := pool.queue[addr]
		if list == nil {
			continue
		}
		nonce, balance := pool.accountState(addr, infos)
		// Drop all transactions that are deemed too old (low nonce)
		forwards := list.Forward(nonce)
		for _, tx := range forwards {
			pool.all.Remove(tx.Hash())
		}
		// Drop all transactions that are too costly (low balance or out of gas)
		drops, _ := list.Filter(*balance, pool.currentMaxGas)
		for _, tx := range drops {
			pool.all.Remove(tx.Hash())
		}

		// Gather all executable transactions and promote them. The state is ahead of
		// the pool's own next nonce when blocks brought transactions that were never
		// here; what is pending below it leaves with the next head.
		readies := list.Ready(max(nonce, pool.pendingNonces.get(addr)))
		for _, tx := range readies {
			if pool.promoteTx(addr, tx.Hash(), tx) {
				promoted = append(promoted, tx)
			}
		}
		queuedGauge.Add(-len(readies))

		// Drop all transactions over the allowed limit
		var caps []*transaction.Transaction
		if !pool.locals.contains(addr) {
			caps = list.Cap(pool.queueFit(list))
			for _, tx := range caps {
				pool.all.Remove(tx.Hash())
			}
		}
		// Every transaction dropped from `all` above is a stale entry in the
		// priced heaps; count them all, not only the caps, or included txs
		// leaving the queue are never reheaped out of the priced list.
		pool.priced.Removed(len(forwards) + len(drops) + len(caps))
		queuedGauge.Add(-(len(forwards) + len(drops) + len(caps)))
		if pool.locals.contains(addr) {
			localGauge.Add(-(len(forwards) + len(drops) + len(caps)))
		}
		if list.Empty() {
			delete(pool.queue, addr)
			delete(pool.beats, addr)
		}
	}
	return promoted
}

// truncatePending removes transactions from the pending queue if the pool is above the
// pending limit. The algorithm tries to reduce transaction counts by an approximately
// equal number for all accounts with many pending transactions.
func (pool *TxsPool) truncatePending() {
	if pool.boundedBySize() {
		pool.truncatePendingBySize()
		return
	}
	pending := uint64(0)
	for _, list := range pool.pending {
		pending += uint64(list.Len())
	}
	globalSlots := pool.EffectiveGlobalSlots()
	if pending <= globalSlots {
		return
	}

	// Assemble a spam order to penalize large transactors first
	spammers := prque.New(nil)
	for addr, list := range pool.pending {
		if !pool.locals.contains(addr) && uint64(list.Len()) > pool.config.AccountSlots {
			spammers.Push(addr, int64(list.Len()))
		}
	}

	// Gradually drop transactions from offenders
	offenders := []types.Address{}
	for pending > globalSlots && !spammers.Empty() {
		offender, _ := spammers.Pop()
		offenders = append(offenders, offender.(types.Address))

		if len(offenders) > 1 {
			threshold := pool.pending[offender.(types.Address)].Len()

			for pending > globalSlots && pool.pending[offenders[len(offenders)-2]].Len() > threshold {
				for i := 0; i < len(offenders)-1; i++ {
					list := pool.pending[offenders[i]]
					caps := list.Cap(list.Len() - 1)
					for _, tx := range caps {
						pool.all.Remove(tx.Hash())
						pool.pendingNonces.setIfLower(offenders[i], tx.Nonce())
						log.Debug("Removed fairness-exceeding pending transaction", "hash", tx.Hash())
					}
					pool.priced.Removed(len(caps))
					pendingGauge.Add(-len(caps))
					if pool.locals.contains(offenders[i]) {
						localGauge.Add(-len(caps))
					}
					pending--
				}
			}
		}
	}

	// If still above threshold, reduce to limit or min allowance
	if pending > globalSlots && len(offenders) > 0 {
		for pending > globalSlots && uint64(pool.pending[offenders[len(offenders)-1]].Len()) > pool.config.AccountSlots {
			for _, addr := range offenders {
				list := pool.pending[addr]
				caps := list.Cap(list.Len() - 1)
				for _, tx := range caps {
					pool.all.Remove(tx.Hash())
					pool.pendingNonces.setIfLower(addr, tx.Nonce())
					log.Debug("Removed fairness-exceeding pending transaction", "hash", tx.Hash())
				}
				pool.priced.Removed(len(caps))
				pendingGauge.Add(-len(caps))
				if pool.locals.contains(addr) {
					localGauge.Add(-len(caps))
				}
				pending--
			}
		}
	}
}

// evictStaleQueued drops queued transactions belonging to accounts that have
// been silent for longer than config.Lifetime.
//
// Lifetime was declared and never read: nothing in the pool aged anything out,
// so a queued transaction could only ever leave by becoming executable or by
// the queue overflowing its global limit. A transaction stranded above a nonce
// gap does neither. It is also persisted -- flushToDB writes local queued
// transactions and loadFromDB feeds them straight back -- so the set survives
// restarts and grows with every one. Measured on this fleet: 118,530 such
// transactions, all local, none executable, reloaded on every start with no
// path out.
//
// truncateQueue cannot serve as that path because it exempts locals entirely
// and only runs above the global limit. This applies to queued transactions
// only, local or not: a queued transaction is by definition not executable
// now, and an account that has sent nothing for a whole Lifetime has abandoned
// it. Pending transactions, including local ones, are untouched.
func (pool *TxsPool) evictStaleQueued() {
	lifetime := pool.config.Lifetime
	if lifetime <= 0 {
		return
	}
	var dropped int
	for addr, list := range pool.queue {
		beat, ok := pool.beats[addr]
		if !ok {
			// No heartbeat recorded: adopt now so the account ages from here
			// rather than being evicted on the strength of a zero timestamp.
			pool.beats[addr] = time.Now()
			continue
		}
		if time.Since(beat) <= lifetime {
			continue
		}
		for _, tx := range list.Flatten() {
			pool.removeTx(tx.Hash(), true)
			dropped++
		}
	}
	if dropped > 0 {
		log.Info("Evicted stale queued transactions", "count", dropped, "lifetime", lifetime)
	}
}

// truncateQueue brings the queue under its limits: the sender with the latest
// heartbeat first, from its highest nonce down. Local senders come after all
// others where the pool is bounded by size, else they are left alone.
func (pool *TxsPool) truncateQueue() {
	queued, bytes := uint64(0), uint64(0)
	for _, list := range pool.queue {
		queued += pool.queueSize(list)
		bytes += list.txs.bytes
	}
	over := func() bool {
		return queued > pool.config.GlobalQueue || pool.config.QueueBytes > 0 && bytes > pool.config.QueueBytes
	}
	if !over() {
		return
	}

	var remotes, locals addressesByHeartbeat
	for addr := range pool.queue {
		if !pool.locals.contains(addr) {
			remotes = append(remotes, addressByHeartbeat{addr, pool.beats[addr]})
		} else if pool.boundedBySize() {
			locals = append(locals, addressByHeartbeat{addr, pool.beats[addr]})
		}
	}
	for _, addresses := range []addressesByHeartbeat{remotes, locals} {
		sort.Sort(addresses)
		for i := len(addresses) - 1; i >= 0 && over(); i-- {
			addr := addresses[i].address
			list := pool.queue[addr]
			txs := list.FlattenReadOnly()
			keep := len(txs)
			for ; keep > 0 && over(); keep-- {
				queued -= pool.queueCost(txs[keep-1])
				bytes -= uint64(txWireSize(txs[keep-1]))
			}
			queuedGauge.Add(-pool.dropTail(addr, list, keep))
			if list.Empty() {
				delete(pool.queue, addr)
				delete(pool.beats, addr)
			}
		}
	}
}

// demoteUnexecutables removes invalid and processed transactions from the pools
// executable/pending queue and any subsequent transactions that become unexecutable
// are moved back into the future queue.
//
// Transactions dropped here are marked as removed in the priced list. Upstream
// geth skips that because its reset always reheaps via SetBaseFee, but here
// SetBaseFee only reheaps when the base fee changes; on a flat base fee every
// included transaction stayed referenced by the priced heaps forever (~700
// bytes per gossiped tx of live heap on a validator whose blocks mostly come
// from other proposers).
func (pool *TxsPool) demoteUnexecutables() {
	// One read transaction for every pending account's nonce and balance.
	// Round 28/29 measured the per-account getters -- two transactions each,
	// ~100 us apiece -- at 160-220 ms of a 0.5-0.85 s reorg on a 4,000-sender
	// pool, and the reorg's lag behind the head is what leaves already-mined
	// transactions in the pool for the next build to wade through.
	addrs := make([]types.Address, 0, len(pool.pending))
	for addr := range pool.pending {
		addrs = append(addrs, addr)
	}
	accounts := pool.currentState.GetAccountsInfo(addrs)
	for addr, list := range pool.pending {
		nonce, balance := pool.accountState(addr, accounts)

		// Drop all transactions that are deemed too old (low nonce)
		olds := list.Forward(nonce)
		for _, tx := range olds {
			pool.all.Remove(tx.Hash())
		}
		// Drop all transactions that are too costly, and queue any invalids back for later
		drops, invalids := list.Filter(*balance, pool.currentMaxGas)
		for _, tx := range drops {
			pool.all.Remove(tx.Hash())
		}
		pool.priced.Removed(len(olds) + len(drops))
		for _, tx := range invalids {
			pool.enqueueTx(tx.Hash(), tx, false, false)
		}
		pendingGauge.Add(-(len(olds) + len(drops) + len(invalids)))
		if pool.locals.contains(addr) {
			localGauge.Add(-(len(olds) + len(drops) + len(invalids)))
		}
		// Postpone what is above the first gap; a gap in front postpones all
		if last := list.LastElement(); last != nil && last.Nonce()-nonce+1 != uint64(list.Len()) {
			keep := 0
			for list.txs.Get(nonce+uint64(keep)) != nil {
				keep++
			}
			gapped := list.Cap(keep)
			line := log.Debug // a gap further up comes with a state that fell back
			if keep == 0 {
				line = log.Error
			}
			line("txpool: executable transactions wait behind a nonce gap", "sender", addr,
				"missingNonce", nonce+uint64(keep), "transactions", len(gapped))
			for _, tx := range gapped {
				pool.enqueueTx(tx.Hash(), tx, false, false)
			}
			pendingGauge.Add(-len(gapped))
		}
		if list.Empty() {
			delete(pool.pending, addr)
		}
	}
}
