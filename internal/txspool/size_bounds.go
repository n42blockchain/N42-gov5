// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package txspool

import (
	"container/heap"
	"math"
	"slices"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
)

const (
	// roomBytes and a quarter of the executable slots are what the pool takes
	// above its limits between two cuts.
	roomBytes = 16 << 20
	// queueSenderShare is the part of QueueBytes one sender may use.
	queueSenderShare = 16
)

// boundedBySize reports whether each class, executable and queued, is cut to its
// own limits, locals included. What does not fit into the room above the limits is
// refused, and a refused transaction drops nothing.
func (pool *TxsPool) boundedBySize() bool {
	return pool.chainconfig.IsProfile1() || pool.config.PendingBytes > 0 || pool.config.QueueBytes > 0
}

// hasRoom reports whether tx fits into the limits of both classes and the room
// above them. The next cut makes the room free again.
func (pool *TxsPool) hasRoom(tx *transaction.Transaction) bool {
	slots := pool.EffectiveGlobalSlots()
	if uint64(pool.all.Slots()+numSlots(tx)) > sumOrMax(slots, slots/4, pool.config.GlobalQueue) {
		return false
	}
	if pool.config.PendingBytes == 0 || pool.config.QueueBytes == 0 {
		return true
	}
	return pool.all.Bytes()+uint64(txWireSize(tx)) <= sumOrMax(pool.config.PendingBytes, pool.config.QueueBytes, roomBytes)
}

// sumOrMax is the sum of limits, or the largest number if they add up to more.
func sumOrMax(limits ...uint64) (sum uint64) {
	for _, l := range limits {
		if sum += l; sum < l {
			return math.MaxUint64
		}
	}
	return sum
}

// queueBytesPerSender is what one sender may use of the queue, at least one
// transaction of the largest size.
func (pool *TxsPool) queueBytesPerSender() uint64 {
	if pool.config.QueueBytes == 0 {
		return math.MaxUint64
	}
	return max(pool.config.QueueBytes/queueSenderShare, txMaxSize)
}

// dropTail removes all but the lowest keep nonces of list, a list of addr, from
// the pool and returns how many it removed.
func (pool *TxsPool) dropTail(addr types.Address, list *txsList, keep int) int {
	dropped := list.Cap(keep)
	for _, tx := range dropped {
		pool.all.Remove(tx.Hash())
	}
	pool.priced.Removed(len(dropped))
	txpoolDroppedTotal.Add(len(dropped))
	if pool.locals.contains(addr) {
		localGauge.Add(-len(dropped))
	}
	return len(dropped)
}

// sizeLimit is one limit of the executable class.
type sizeLimit struct {
	max  uint64
	size func(*txsList) uint64
	// spare reports whether the list is still above its floor without last.
	spare func(list *txsList, last *transaction.Transaction) bool
}

// truncatePendingBySize brings the executable transactions under the limits in
// slots and bytes. Local senders give way only when no other is left.
func (pool *TxsPool) truncatePendingBySize() {
	limits := []sizeLimit{{
		max: pool.EffectiveGlobalSlots(),
		size: func(l *txsList) uint64 {
			if pool.chainconfig.IsProfile1() {
				return l.txs.slots
			}
			return uint64(l.Len())
		},
		spare: func(l *txsList, last *transaction.Transaction) bool {
			if pool.chainconfig.IsProfile1() {
				return l.txs.slots >= sumOrMax(pool.config.AccountSlots, uint64(numSlots(last)))
			}
			return uint64(l.Len()) > pool.config.AccountSlots
		},
	}}
	if pool.config.PendingBytes > 0 {
		limits = append(limits, sizeLimit{
			max:   pool.config.PendingBytes,
			size:  func(l *txsList) uint64 { return l.txs.bytes },
			spare: func(l *txsList, _ *transaction.Transaction) bool { return l.Len() > 1 },
		})
	}
	for _, local := range []bool{false, true} {
		for _, limit := range limits {
			pool.cutLargeSenders(local, limit)
		}
	}
}

// cutLargeSenders cuts the local or the other senders until the class is within
// limit. What no block takes at the present base fee goes first, whoever sent it: a
// transaction with a lower fee cap and all of its sender above it, beginning at the
// sender with the lowest fee cap. Then only senders
// above an equal share lose anything, always their highest nonce: the largest first
// down to the floor, then the one with the lowest tip.
func (pool *TxsPool) cutLargeSenders(local bool, limit sizeLimit) {
	var senders []*cutSender
	total, others := uint64(0), uint64(0)
	for addr, list := range pool.pending {
		if size := limit.size(list); pool.locals.contains(addr) != local {
			others += size
		} else {
			total += size
			senders = append(senders, &cutSender{addr: addr, list: list, size: size})
		}
	}
	room := limit.max - min(limit.max, others)
	if total <= room {
		return
	}
	dropLast := func(s *cutSender) {
		last := s.list.LastElement()
		pendingGauge.Add(-pool.dropTail(s.addr, s.list, s.list.Len()-1))
		pool.pendingNonces.setIfLower(s.addr, last.Nonce())
		size := limit.size(s.list)
		total -= s.size - size
		if s.size = size; s.list.Empty() {
			delete(pool.pending, s.addr)
		}
	}
	if base := pool.priced.urgent.baseFee; base != nil {
		low := func(tx *transaction.Transaction) bool { return tx.GasFeeCapIntCmp(base) < 0 }
		type below struct {
			sender *cutSender
			keep   int                      // the transactions in front of the first low one
			lowest *transaction.Transaction // the one with the lowest fee cap
		}
		var order []below
		for _, s := range senders {
			txs := s.list.FlattenReadOnly()
			if keep := slices.IndexFunc(txs, low); keep >= 0 {
				order = append(order, below{s, keep, slices.MinFunc(txs[keep:], (*transaction.Transaction).GasFeeCapCmp)})
			}
		}
		slices.SortFunc(order, func(a, b below) int { return a.lowest.GasFeeCapCmp(b.lowest) })
		for _, b := range order {
			for total > room && b.sender.list.Len() > b.keep {
				dropLast(b.sender)
			}
		}
		if total <= room {
			return
		}
		senders = slices.DeleteFunc(senders, func(s *cutSender) bool { return s.list.Empty() })
	}
	n := uint64(len(senders))
	// While total is over room, one of the n senders is above room / n.
	large := func(s *cutSender) bool { return s.size*n > room }
	kept := senders[:0]
	for _, s := range senders {
		if large(s) {
			s.last = s.list.LastElement()
			kept = append(kept, s)
		}
	}
	tip := func(a, b *cutSender) int { return pool.priced.urgent.cmp(a.last, b.last) }
	cut := func(order cutHeap, may func(*cutSender) bool) {
		heap.Init(&order)
		for total > room && order.Len() > 0 {
			s := order.senders[0]
			if s.list.Empty() || !large(s) || !may(s) {
				heap.Pop(&order)
				continue
			}
			if dropLast(s); s.list.Empty() {
				heap.Pop(&order)
				continue
			}
			s.last = s.list.LastElement()
			heap.Fix(&order, 0)
		}
	}
	cut(cutHeap{append([]*cutSender(nil), kept...), func(a, b *cutSender) bool {
		if a.size != b.size {
			return a.size > b.size
		}
		return tip(a, b) < 0
	}}, func(s *cutSender) bool { return limit.spare(s.list, s.last) })
	cut(cutHeap{kept, func(a, b *cutSender) bool { return tip(a, b) < 0 }},
		func(*cutSender) bool { return true })
}

type cutSender struct {
	addr types.Address
	list *txsList
	size uint64
	last *transaction.Transaction // the highest nonce
}

type cutHeap struct {
	senders []*cutSender
	less    func(a, b *cutSender) bool
}

func (h cutHeap) Len() int           { return len(h.senders) }
func (h cutHeap) Less(i, j int) bool { return h.less(h.senders[i], h.senders[j]) }
func (h cutHeap) Swap(i, j int)      { h.senders[i], h.senders[j] = h.senders[j], h.senders[i] }
func (h *cutHeap) Push(x any)        { h.senders = append(h.senders, x.(*cutSender)) }
func (h *cutHeap) Pop() any {
	s := h.senders[len(h.senders)-1]
	h.senders = h.senders[:len(h.senders)-1]
	return s
}
