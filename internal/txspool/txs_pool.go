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
// TxsPool: main N42 transaction pool. Orchestrates validation,
// per-account sorted lists, promotion between queued and pending
// sub-pools, replay-on-reorg handling and event broadcasts. Exposes
// Add/AddLocal, Pending, ContentFrom and Stop lifecycle APIs used by
// the miner, JSON-RPC and P2P fanout paths.

package txspool

import (
	"context"
	"errors"
	"maps"
	"math"
	"math/big"
	"os"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/contracts/deposit"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/internal/tracing"
	"github.com/n42blockchain/N42/lib/common/fixedgas"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	event "github.com/n42blockchain/N42/modules/event/v2"
	"github.com/n42blockchain/N42/params"
)

// NewTxsPool creates a new transaction pool to gather, sort and filter inbound
// transactions from the network.
// NewTxsPool builds a pool with the built-in default configuration. Prefer
// NewTxsPoolWithConfig: the defaults hold about 6,000 transactions, which is
// smaller than one block above a ~126M gas ceiling.
func NewTxsPool(ctx context.Context, bc common.IBlockChain, depositContract *deposit.Deposit) (common.ITxsPool, error) {
	return NewTxsPoolWithConfig(ctx, bc, depositContract, DefaultTxPoolConfig)
}

// NewTxsPoolWithConfig builds a pool with an explicit configuration.
func NewTxsPoolWithConfig(ctx context.Context, bc common.IBlockChain, depositContract *deposit.Deposit, config TxsPoolConfig) (common.ITxsPool, error) {
	c, cancel := context.WithCancel(ctx)

	pool := &TxsPool{
		chainconfig: bc.Config(),
		config:      config,
		ctx:         c,
		cancel:      cancel,
		bc:          bc,
		deposit:     depositContract,
		locals:      newAccountSet(),
		pending:     make(map[types.Address]*txsList),
		queue:       make(map[types.Address]*txsList),
		beats:       make(map[types.Address]time.Time),
		all:         newTxLookup(),

		reqResetCh:     make(chan *txspoolResetRequest),
		reqPromoteCh:   make(chan *accountSet),
		queueTxEventCh: make(chan *transaction.Transaction),
		reorgDoneCh:    make(chan chan struct{}),
		gasPrice:       uint256.NewInt(config.PriceLimit),
	}

	// Profile 1 applies a proposal before it is committed, and a refused one
	// stays applied: the pool must read the canonical head's state, or an
	// operator's same-nonce replacement is refused "nonce too low".
	if bc.Config().IsProfile1() {
		pool.currentState = CanonicalStateClient(ctx, bc.DB())
	} else {
		pool.currentState = StateClient(ctx, bc.DB())
	}
	pool.pendingNonces = newTxNoncer(pool.currentState)
	pool.priced = newTxPricedList(pool.all)
	pool.reset(nil, bc.CurrentBlock())
	pool.setNextBaseFee(bc.CurrentBlock())

	// Initialize effective slots to configured maximum.
	pool.effectiveGlobalSlots.Store(pool.config.GlobalSlots)

	// Set before the goroutine starts, not inside it: the flag means "a drainer
	// for reqPromoteCh exists", and the unbuffered send simply waits for the
	// goroutine to be scheduled. Setting it from inside would race with the
	// restore below and skip a legitimate one.
	pool.schedulerLive.Store(true)
	pool.wg.Add(1)
	go pool.scheduleLoop()

	pool.wg.Add(1)
	go pool.blockChangeLoop()

	// Start dynamic sizing monitor if enabled.
	if pool.config.DynamicSizing {
		pool.wg.Add(1)
		go pool.dynamicSizingLoop()
		log.Info("TxPool dynamic sizing enabled",
			"maxSlots", pool.config.GlobalSlots,
			"minSlots", pool.config.MinGlobalSlots,
			"memoryLimitMB", pool.config.MemoryLimitMB)
	}

	// Restore the persisted journal only AFTER scheduleLoop is running. The
	// restore goes through addTxs, which ends in requestPromoteExecutables ->
	// an unbuffered send on reqPromoteCh; nothing reads that channel until
	// scheduleLoop exists. Restoring first therefore blocked NewTxsPool
	// forever the moment the journal was non-empty — a latent wedge that only
	// surfaced once the shutdown flush started producing non-empty journals.
	if loaded := pool.loadFromDB(); loaded > 0 {
		log.Info("Restored persisted transactions", "count", loaded)
	}

	return pool, nil
}

// Stop terminates the transaction pool.
// Persists local and pending transactions to DB before shutdown.
func (pool *TxsPool) Stop() error {
	if err := pool.flushToDB(); err != nil {
		log.Warn("Failed to persist transaction pool", "err", err)
	}
	pool.cancel()
	pool.wg.Wait()
	log.Info("Transaction pool stopped")
	return nil
}

// --- Public entry points ---

// AddLocals enqueues a batch of transactions into the pool if they are valid,
// marking the senders as local ones.
//
// Validation is synchronous — the returned errors are real verdicts — but the
// promotion pass is NOT awaited (matching geth's AddLocal). Waiting for it
// bought the caller nothing (the transaction is already admitted and indexed;
// promotion only moves it queue→pending) and cost the submission path its
// throughput: every RPC submit blocked on a promote round shared with block
// import, capping intake at ~17k tx/s with 64 concurrent submitters while the
// chain could consume more.
func (pool *TxsPool) AddLocals(txs []*transaction.Transaction) []error {
	return pool.addTxs(txs, !pool.config.NoLocals, false)
}

// AddLocal enqueues a single local transaction into the pool.
func (pool *TxsPool) AddLocal(tx *transaction.Transaction) error {
	return pool.AddLocals([]*transaction.Transaction{tx})[0]
}

// AddRemotes enqueues a batch of transactions into the pool if they are valid.
func (pool *TxsPool) AddRemotes(txs []*transaction.Transaction) []error {
	return pool.addTxs(txs, false, false)
}

// Has returns whether the pool has a transaction cached with the given hash.
func (pool *TxsPool) Has(hash types.Hash) bool {
	return pool.all.Get(hash) != nil
}

// GetTx returns a specific transaction from the pool.
func (pool *TxsPool) GetTx(hash types.Hash) *transaction.Transaction {
	return pool.all.Get(hash)
}

// GetTxs resolves a batch of hashes into dst. Missing entries are nil. The
// references remain valid after eviction; no sender assertion is implied.
func (pool *TxsPool) GetTxs(hashes []types.Hash, dst []*transaction.Transaction) {
	pool.all.GetBatch(hashes, dst)
}

// GetTransaction retrieves all pending transactions as a flat list.
func (pool *TxsPool) GetTransaction() (txs []*transaction.Transaction, err error) {
	pending := pool.Pending(false)
	heads := make([]*transaction.Transaction, 0, len(pending))
	for _, accTxs := range pending {
		heads = append(heads, accTxs...)
	}
	return heads, nil
}

// Pending retrieves all currently processable transactions, grouped by origin
// account and sorted by nonce.
func (pool *TxsPool) Pending(enforceTips bool) map[types.Address][]*transaction.Transaction {
	if !enforceTips && pendingSnapshotEnabled() {
		if snap := pool.pendingSnap.Load(); snap != nil {
			// Shallow copy: the builder reslices and deletes entries.
			out := make(map[types.Address][]*transaction.Transaction, len(*snap))
			for addr, txs := range *snap {
				out[addr] = txs
			}
			return out
		}
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()

	pending := make(map[types.Address][]*transaction.Transaction)
	for addr, list := range pool.pending {
		txs := list.FlattenReadOnly()

		if enforceTips && !pool.locals.contains(addr) {
			for i, tx := range txs {
				if tx.EffectiveGasTipIntCmp(pool.gasPrice, pool.priced.urgent.baseFee) < 0 {
					txs = txs[:i]
					break
				}
			}
		}
		if len(txs) > 0 {
			pending[addr] = txs
		}
	}
	return pending
}

// Content retrieves the pending and queued transactions grouped by account.
func (pool *TxsPool) Content() (map[types.Address][]*transaction.Transaction, map[types.Address][]*transaction.Transaction) {
	pool.mu.Lock()
	defer pool.mu.Unlock()

	pending := make(map[types.Address][]*transaction.Transaction)
	for addr, list := range pool.pending {
		pending[addr] = list.Flatten()
	}
	queued := make(map[types.Address][]*transaction.Transaction)
	for addr, list := range pool.queue {
		queued[addr] = list.Flatten()
	}
	return pending, queued
}

// Nonce returns the next expected nonce for the given address.
//
// This is a read-only query reachable from RPC (eth_getTransactionCount with
// the "pending" tag) with caller-supplied addresses, so it uses getReadOnly to
// avoid caching unknown addresses — otherwise a flood of queries for random
// addresses would grow the pending-nonce map until the next pool reset.
func (pool *TxsPool) Nonce(addr types.Address) uint64 {
	pool.mu.RLock()
	defer pool.mu.RUnlock()

	return pool.pendingNonces.getReadOnly(addr)
}

// Stats returns counts of pending/queued addresses and transactions.
func (pool *TxsPool) Stats() (int, int, int, int) {
	pool.mu.RLock()
	defer pool.mu.RUnlock()

	return pool.statsLocked()
}

// statsLocked returns stats. Caller must hold at least pool.mu.RLock().
func (pool *TxsPool) statsLocked() (int, int, int, int) {
	pendingTxs := 0
	pendingAddresses := len(pool.pending)
	for _, list := range pool.pending {
		pendingTxs += list.Len()
	}
	queuedTxs := 0
	queuedAddresses := len(pool.queue)
	for _, list := range pool.queue {
		queuedTxs += list.Len()
	}
	return pendingAddresses, pendingTxs, queuedAddresses, queuedTxs
}

// StatsPrint logs the current pool stats at debug level.
func (pool *TxsPool) StatsPrint() {
	pool.mu.RLock()
	defer pool.mu.RUnlock()

	pendingAddresses, pendingTxs, queuedAddresses, queuedTxs := pool.statsLocked()
	log.Debugf("txs pool: pendingAddresses count: %d pendingTxs count: %d", pendingAddresses, pendingTxs)
	log.Debugf("txs pool: queuedAddresses count: %d queuedTxs count: %d", queuedAddresses, queuedTxs)
}

// ResetState is a no-op placeholder for state reset by block hash.
func (pool *TxsPool) ResetState(blockHash types.Hash) error {
	return nil
}

// --- Internal transaction add/remove ---

// addTxs attempts to queue a batch of transactions if they are valid.
func (pool *TxsPool) addTxs(txs []*transaction.Transaction, local, sync bool) []error {
	// OpenTelemetry: trace transaction ingestion.
	txTracer := tracing.Tracer("txpool")
	_, span := tracing.StartSpan(pool.ctx, txTracer, "txpool.addTxs")
	span.SetAttributes(
		tracing.Int64Attr("txpool.batch_size", int64(len(txs))),
	)
	defer span.End()

	var (
		errs = make([]error, len(txs))
		news = make([]*transaction.Transaction, 0, len(txs))
	)
	// Recover senders for the whole batch up front, in parallel. The loop
	// below then hits the per-transaction memo instead of paying for an ECDSA
	// recovery each. Recovery is the batch's only expensive step (~50 µs a
	// transaction, and at saturation it was the single largest identifiable
	// piece of application CPU), it needs no pool state, and it happens outside
	// the pool lock -- so serialising it only left cores idle: the fleet ran at
	// 4 busy cores out of 32 while the profile sat in scheduler park/spin.
	// Drop the transactions the pool already holds BEFORE recovering anything.
	// prewarmSenders used to run over the whole batch, so every duplicate paid
	// a full secp256k1 recovery for a transaction the very next line was about
	// to reject as ErrAlreadyKnown.
	//
	// How much that is worth depends entirely on how many duplicates reach the
	// pool, and the measurement says: under the sharded bench profile, almost
	// none. Splitting the flood across the seven nodes gives each one mostly
	// transactions it has never seen, and moving the dedup ahead of the warm
	// took prewarmSenders from 43.07s to 42.31s of a saturated 30s profile --
	// inside the noise. This is not the 33.8% of node CPU that prewarmSenders
	// costs there; that cost is first-time recoveries, and it stays.
	//
	// It is kept because it is free and because the case it protects is the
	// one the sharded profile cannot show: with gossip or a broadcasting
	// submitter every node sees every transaction up to seven times over, and
	// then the duplicates are the batch. That configuration OOMs this box at
	// bench supply (~10.4 GB RSS a node against 4.8 GB sharded), so the payoff
	// is UNMEASURED -- claimed by mechanism, not by a number.
	//
	// Nothing else moves. The dedup test is the same pool.all.Get on the same
	// hash, and everything after it -- validateSender, EncodedSize, the pool
	// lock -- sees exactly the transactions it saw before.
	warm := make([]*transaction.Transaction, 0, len(txs))
	for i, tx := range txs {
		if pool.all.Get(tx.Hash()) != nil {
			errs[i] = ErrAlreadyKnown
			continue
		}
		warm = append(warm, tx)
	}
	pool.prewarmSenders(warm)
	for i, tx := range txs {
		if errs[i] != nil {
			continue
		}
		if !pool.validateSender(tx) {
			errs[i] = ErrInvalidSender
			continue
		}
		// Memoize the wire-encoding length for the block builder's size
		// budget. Batches were warmed in parallel above (memo hit here);
		// this covers the single-transaction path (local RPC submits),
		// whose candidates otherwise pay a fresh encoding inside the
		// leader's fillTx critical path. ~8µs on the ingest flow.
		_, _ = tx.EncodedSize()
		news = append(news, tx)
	}
	if len(news) == 0 {
		return errs
	}

	// Nonce and balance for the whole batch in ONE read transaction, taken
	// BEFORE the lock. validateTx used to call GetNonce and GetBalance per
	// transaction, and each of those opens its own MDBX read transaction — so
	// admitting a 200-transaction batch opened 400 of them, every one inside
	// pool.mu, with the block builder waiting on the same lock. Under load the
	// RPC ingest path was 19.3% of all mutex delay against InsertChain's 1.3%,
	// and MdbxTx cursor/transaction objects were ~22% of everything the node
	// allocated.
	//
	// The snapshot is read a lock-acquisition earlier than the values it
	// replaces, which widens an existing staleness window: the two getters were
	// already separate transactions, so nonce and balance never came from one
	// consistent view to begin with. A transaction admitted against a nonce
	// that has since moved is dropped by the builder when it executes, which is
	// what already happens to every transaction the pool outlives.
	accounts := pool.accountsFor(news)

	// A reorg waiting for the lock goes first: with two generators (~250
	// insert batches a second, each holding the lock ~2 ms) the mutex's FIFO
	// hand-off made the reorg wait 1.4 s behind the queued inserters (round
	// 35j), promotion lagged, and the A leg's second window ran at 72%
	// occupancy with 400k transactions pending.
	for pool.reorgWaiting.Load() {
		time.Sleep(200 * time.Microsecond)
	}
	// Inserters serialise on insertGate BEFORE pool.mu, so at most one of
	// them is ever queued on the pool lock: the reorg then waits behind one
	// batch (~3 ms), not the ~200 batches the RPC concurrency had queued
	// (round 35j-35l: lockWait 0.75-2.2 s, promotion a block behind, and
	// with a leader tenure the same node's pool supplies four blocks in a
	// row -- 35l B1 filled them to 26-30%). Insert throughput is unchanged:
	// the batches were serialised by pool.mu anyway.
	pool.insertGate.Lock()
	pool.mu.Lock()
	newErrs, dirtyAddrs := pool.addTxsLocked(news, local, accounts)
	pool.mu.Unlock()
	pool.insertGate.Unlock()

	nilSlot := 0
	for _, err := range newErrs {
		for errs[nilSlot] != nil {
			nilSlot++
		}
		errs[nilSlot] = err
		nilSlot++
	}
	if local {
		var localTxs []*transaction.Transaction
		for i, err := range errs {
			if err == nil {
				localTxs = append(localTxs, txs[i])
			}
		}
		// TrySend, not Send: the subscriber is the tx gossip broadcaster
		// (internal/sync/tx_broadcaster.go, 256-event buffer), whose
		// publish can wait up to 8 s per batch when the transaction topic
		// has no peers (p2p PublishToTopic with MinSyncPeers > 0), so peers
		// leaving the topic could make every local submission wait here,
		// and the promotion below with it. On a full buffer the oldest
		// announcement is evicted: its transactions stay in the pool and
		// are only not gossiped (event_trysend_evicted_total).
		event.GlobalEvent.TrySend(common.NewLocalTxsEvent{Txs: localTxs})
	}

	done := pool.requestPromoteExecutables(dirtyAddrs)
	if sync {
		<-done
	}
	return errs
}

// addTxsLocked attempts to queue a batch of transactions if they are valid.
// The transaction pool lock must be held.
func (pool *TxsPool) addTxsLocked(txs []*transaction.Transaction, local bool, accounts map[types.Address]*AccountInfo) ([]error, *accountSet) {
	dirty := newAccountSet()
	errs := make([]error, len(txs))
	for i, tx := range txs {
		replaced, err := pool.add(tx, local, accounts)
		errs[i] = err
		if err == nil && !replaced {
			dirty.addTx(tx)
			txpoolAddedTotal.Inc()
		} else if err != nil {
			txpoolRejectedTotal.Inc()
			switch {
			case errors.Is(err, ErrUnderpriced) || errors.Is(err, ErrReplaceUnderpriced):
				txpoolUnderpricedTotal.Inc()
			case errors.Is(err, ErrTxPoolOverflow):
				txpoolOverflowTotal.Inc()
			}
		}
	}
	pool.noteUnpromoted(dirty)
	return errs, dirty
}

// noteUnpromoted adds senders to those that the next run promotes. The pool lock
// must be held.
func (pool *TxsPool) noteUnpromoted(senders *accountSet) {
	if pool.unpromoted == nil {
		// A copy: scheduleLoop merges into the caller's set without the lock.
		pool.unpromoted = &accountSet{accounts: maps.Clone(senders.accounts)}
		return
	}
	pool.unpromoted.merge(senders)
}

// add validates a transaction and inserts it into the non-executable queue for later
// pending promotion and execution.
func (pool *TxsPool) add(tx *transaction.Transaction, local bool, accounts map[types.Address]*AccountInfo) (replaced bool, err error) {
	hash := tx.Hash()
	gasPrice := tx.GasPrice()

	if pool.all.Get(hash) != nil {
		log.Debug("Discarding already known transaction", "hash", hash)
		return false, ErrAlreadyKnown
	}

	isLocal := local || pool.locals.containsTx(tx)

	if err := pool.validateTx(tx, isLocal, accounts); err != nil {
		return false, err
	}

	// If the transaction pool is full, discard underpriced transactions.
	// Use effective slots (may be reduced under memory pressure).
	effectiveSlots := pool.EffectiveGlobalSlots()
	if pool.boundedBySize() {
		if !pool.hasRoom(tx) {
			log.Debug("Refusing transaction, the pool is full", "hash", hash)
			return false, ErrTxPoolOverflow
		}
	} else if uint64(pool.all.Slots()+numSlots(tx)) > effectiveSlots+pool.config.GlobalQueue {
		if !isLocal && pool.priced.Underpriced(tx) {
			log.Debug("Discarding underpriced transaction", "hash", hash, "gasTipCap", gasPrice, "gasFeeCap", gasPrice)
			return false, ErrUnderpriced
		}
		if pool.changesSinceReorg > int(effectiveSlots/4) {
			return false, ErrTxPoolOverflow
		}

		drop, success := pool.priced.Discard(pool.all.Slots()-int(effectiveSlots+pool.config.GlobalQueue)+numSlots(tx), isLocal)
		if !isLocal && !success {
			log.Debug("Discarding overflown transaction", "hash", hash)
			return false, ErrTxPoolOverflow
		}
		pool.changesSinceReorg += len(drop)
		for _, tx := range drop {
			log.Debug("Discarding freshly underpriced transaction", "hash", hash, "gasTipCap", gasPrice, "gasFeeCap", gasPrice)
			pool.removeTx(tx.Hash(), false)
		}
	}

	// Try to replace an existing transaction in the pending pool
	fromPtr := tx.From()
	if fromPtr == nil {
		return false, errors.New("transaction sender is nil")
	}
	from := *fromPtr

	if list := pool.pending[from]; list != nil && list.Overlaps(tx) {
		inserted, old := list.Add(tx, pool.config.PriceBump)
		if !inserted {
			return false, ErrReplaceUnderpriced
		}
		if old != nil {
			pool.all.Remove(old.Hash())
			pool.priced.Removed(1)
		}
		pool.all.Add(tx, isLocal)
		pool.priced.Put(tx, isLocal)
		pool.queueTxEvent(tx)
		log.Debug("Pooled new executable transaction", "hash", hash, "from", from, "to", tx.To)
		pool.beats[from] = time.Now()
		return old != nil, nil
	}

	// New transaction isn't replacing a pending one, push into queue
	replaced, err = pool.enqueueTx(hash, tx, isLocal, true)
	if err != nil {
		return false, err
	}
	if local && !pool.locals.contains(from) {
		log.Infof("Setting new local account address %v", from)
		pool.locals.add(from)
		pool.priced.Removed(pool.all.RemoteToLocals(pool.locals))
	}
	if isLocal {
		localGauge.Inc()
	}
	return replaced, nil
}

// DropTx takes one transaction out of the pool; the sender's later ones go back
// to the queue.
func (pool *TxsPool) DropTx(hash types.Hash) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.removeTx(hash, true)
}

// removeTx removes a single transaction from the queue, moving all subsequent
// transactions back to the future queue.
func (pool *TxsPool) removeTx(hash types.Hash, outofbound bool) {
	tx := pool.all.Get(hash)
	if tx == nil {
		return
	}
	txpoolDroppedTotal.Inc()
	from := tx.From()
	if from == nil {
		return
	}
	addr := *from

	pool.all.Remove(hash)
	if outofbound {
		pool.priced.Removed(1)
	}
	if pool.locals.contains(addr) {
		localGauge.Dec()
	}

	// Remove from pending lists and reset account nonce
	if pending := pool.pending[addr]; pending != nil {
		if removed, invalids := pending.Remove(tx); removed {
			if pending.Empty() {
				delete(pool.pending, addr)
			}
			for _, tx := range invalids {
				pool.enqueueTx(tx.Hash(), tx, false, false)
			}
			pool.pendingNonces.setIfLower(addr, tx.Nonce())
			pendingGauge.Add(-(1 + len(invalids)))
			return
		}
	}

	// Transaction is in the future queue
	if future := pool.queue[addr]; future != nil {
		if removed, _ := future.Remove(tx); removed {
			queuedGauge.Dec()
		}
		if future.Empty() {
			delete(pool.queue, addr)
			delete(pool.beats, addr)
		}
	}
}

// --- Validation ---

// validateTx checks whether a transaction is valid according to the consensus
// rules and adheres to some heuristic limits of the local node (price and size).
// accountsFor reads nonce and balance for every distinct sender in txs, in one
// read transaction. Call it OUTSIDE pool.mu.
func (pool *TxsPool) accountsFor(txs []*transaction.Transaction) map[types.Address]*AccountInfo {
	if pool.currentState == nil || len(txs) == 0 {
		return nil
	}
	addrs := make([]types.Address, 0, len(txs))
	seen := make(map[types.Address]struct{}, len(txs))
	for _, tx := range txs {
		from := tx.From()
		if from == nil {
			continue
		}
		if _, ok := seen[*from]; ok {
			continue
		}
		seen[*from] = struct{}{}
		addrs = append(addrs, *from)
	}
	if len(addrs) == 0 {
		return nil
	}
	return pool.currentState.GetAccountsInfo(addrs)
}

// accountState answers from the batch snapshot when it has the address, and
// falls back to the single-address getters for the paths that have no snapshot
// (single submits, reorg re-injection) or whose account failed to decode.
func (pool *TxsPool) accountState(addr types.Address, accounts map[types.Address]*AccountInfo) (uint64, *uint256.Int) {
	if info, ok := accounts[addr]; ok && info != nil && info.Balance != nil {
		return info.Nonce, info.Balance
	}
	return pool.currentState.GetNonce(addr), pool.currentState.GetBalance(addr)
}

func (pool *TxsPool) validateTx(tx *transaction.Transaction, local bool, accounts map[types.Address]*AccountInfo) error {
	// Accept only legacy transactions until EIP-2718/2930 activates.
	if !pool.eip2718 && tx.Type() != transaction.LegacyTxType {
		return internal.ErrTxTypeNotSupported
	}
	// Reject dynamic fee transactions until EIP-1559 activates.
	if !pool.eip1559 && tx.Type() == transaction.DynamicFeeTxType {
		return internal.ErrTxTypeNotSupported
	}
	// Profile 1 holds every fee field in 128 bits (tx_decode); block
	// validity and the vote check refuse a wider one, so the pool does too.
	if err := internal.CheckProfile1FeeWidth(pool.chainconfig, tx); err != nil {
		return err
	}
	// Standard Profile 1 admits types 0, 1, 2 and 4, and 0x05 from pqTxBlock on; block validity
	// refuses the rest, so the pool (and the ingest, which feeds it) does too.
	next, _ := pool.nextBlockNumber()
	if err := internal.CheckProfile1TxType(pool.chainconfig, next, tx.Type()); err != nil {
		return err
	}
	// Profile 1 refuses a legacy transaction without a chain id, as the
	// builder and the vote check do.
	if err := internal.CheckProfile1Protected(pool.chainconfig, tx); err != nil {
		if errors.Is(err, internal.ErrProfile1Unprotected) {
			return ErrProfile1UnprotectedLegacy
		}
		return err
	}
	gasPrice := tx.GasPrice()

	fromPtr := tx.From()
	if fromPtr == nil {
		return ErrInvalidSender
	}
	addr := *fromPtr

	if uint64(txWireSize(tx)) > txMaxSize {
		return ErrOversizedData
	}
	if tx.Value().Sign() < 0 {
		return ErrNegativeValue
	}
	if pool.currentMaxGas < tx.Gas() {
		return ErrGasLimit
	}
	if gasPrice.BitLen() > 256 {
		return ErrFeeCapVeryHigh
	}
	if tx.GasTipCap().BitLen() > 256 {
		return internal.ErrTipVeryHigh
	}
	if tx.GasFeeCapIntCmp(tx.GasTipCap()) < 0 {
		return ErrTipAboveFeeCap
	}

	if !local && gasPrice.Cmp(pool.gasPrice) < 0 {
		return ErrUnderpriced
	}
	nonce, balance := pool.accountState(addr, accounts)
	if nonce > tx.Nonce() {
		return ErrNonceTooLow
	}
	const MaxNonce uint64 = 1<<63 - 1
	if tx.Nonce() > MaxNonce {
		return ErrNonceTooHigh
	}
	if balance.Cmp(tx.Cost()) < 0 {
		return ErrInsufficientFunds
	}

	current := pool.bc.CurrentBlock()
	var at uint64
	if current != nil {
		at = pool.nextBlockTime(current.Time())
	}
	isPrague := pool.chainconfig != nil && current != nil && pool.chainconfig.IsPrague(at)
	isShanghai := pool.chainconfig != nil && current != nil && current.Number64() != nil && pool.chainconfig.IsShanghai(current.Number64().Uint64()+1)
	isGlamsterdam := pool.chainconfig != nil && current != nil && pool.chainconfig.IsGlamsterdam(at)
	isOsaka := pool.chainconfig != nil && current != nil && pool.chainconfig.IsOsaka(at)
	if sc := tx.BlobTxSidecar(); isOsaka && sc != nil && sc.Version == transaction.BlobSidecarVersion0 {
		return ErrLegacyBlobSidecar
	}
	if err := pool.checkForkGas(tx, addr, isShanghai, isPrague, isOsaka, isGlamsterdam); err != nil {
		return err
	}

	// SetCode (EIP-7702) transactions are only valid from Prague, must target an
	// address (no contract creation) and must carry at least one authorization.
	// The block/engine validator already enforces this; rejecting here too keeps
	// invalid SetCode txs out of the pool entirely (mirrors go-ethereum's txpool
	// validation, geth #35094 / legacypool).
	if err := validateSetCodeStructure(tx, isPrague); err != nil {
		return err
	}
	// Profile 1: a self-sponsored authorization can never be included (the
	// vote check's authority_is_sender rule), so keep it out of the pool.
	if err := validateProfile1SelfSponsored(pool.chainconfig, tx, addr); err != nil {
		return err
	}

	// EIP-7702 authorization restrictions (Prague+): at most one in-flight tx
	// for a delegated account / pending authority, and an authority cannot be
	// reserved by more than one in-flight transaction. Runs for every tx once
	// Prague is active (a plain tx from a delegated account is also restricted);
	// the authority-side check is a no-op for non-SetCode txs.
	// Profile 1: a sender with code (a delegation included) is refused before
	// the in-flight rules, which would otherwise answer first.
	if pool.chainconfig.IsProfile1() && pool.hasCode(addr) {
		return ErrProfile1SenderCode
	}
	if isPrague {
		if err := pool.validateAuth(tx); err != nil {
			return err
		}
	}

	if pool.deposit != nil {
		var depositInfo *deposit.Info
		if err := pool.bc.DB().View(pool.ctx, func(tx kv.Tx) (err error) {
			depositInfo, err = deposit.GetDepositInfo(tx, addr)
			return err
		}); err != nil {
			log.Warn("Failed to query deposit info from database", "addr", addr, "err", err)
		}
		if depositInfo != nil && pool.deposit.IsDepositAction(tx) {
			return internal.ErrAlreadyDeposited
		}
	}
	return nil
}

// checkForkGas applies the gas and initcode rules a fork sets for every
// transaction, by the given forks.
func (pool *TxsPool) checkForkGas(tx *transaction.Transaction, from types.Address, isShanghai, isPrague, isOsaka, isGlamsterdam bool) error {
	profile1 := pool.chainconfig.IsProfile1()
	// Per-transaction gas cap, as the state transition enforces it: EIP-7825
	// from Osaka (not on Profile 1, AM51 rule 7), EIP-8037's
	// TX_MAX_TOTAL_GAS_LIMIT from Glamsterdam. A transaction above it would
	// fail every block build while it sat here.
	if isGlamsterdam {
		if tx.Gas() > params.MaxTxTotalGasEIP8037 {
			return internal.ErrGasLimitTooHigh
		}
	} else if isOsaka && !profile1 && tx.Gas() > fixedgas.MaxTxnGasLimit {
		return internal.ErrGasLimitTooHigh
	}
	// Profile 1 caps the initcode of a creation from block 0, as execution
	// does (C6).
	if err := internal.CheckProfile1InitCode(pool.chainconfig, isGlamsterdam, tx.To() == nil, len(tx.Data())); err != nil {
		return err
	}
	hasValue := tx.Value() != nil && !tx.Value().IsZero()
	isSelfTransfer := tx.To() != nil && *tx.To() == from
	intrGas, err := internal.IntrinsicGas(tx.Data(), tx.AccessList(), tx.AuthList(), tx.To() == nil, true, pool.istanbul, isShanghai, isPrague, isGlamsterdam, hasValue, isSelfTransfer)
	if err != nil {
		return err
	}
	if tx.Gas() < intrGas {
		return internal.ErrIntrinsicGas
	}
	// Profile 1: from Amsterdam the calldata floor and the 2^24 cap on
	// max(intrinsic, floor) are static includability rules; a transaction
	// breaking them is never included, so refuse it here with the same
	// computation. Before it there is no floor (AM51 rule 11).
	if isGlamsterdam && profile1 {
		return internal.CheckGlamsterdamFloorAndCap(from, tx.To(), tx.Value(), tx.Data(), tx.AccessList(), tx.Gas(), intrGas)
	}
	return nil
}

// nextBlockTime is the time whose fork rules admission applies: the head's,
// and on Profile 1 the next slot's, the time of the block to be built (AM51).
func (pool *TxsPool) nextBlockTime(head uint64) uint64 {
	if ms := pool.chainconfig.Profile1SlotMs(); ms != 0 {
		return params.Profile1SlotStartMs(head, ms, head, time.Now()) / 1000
	}
	return head
}

// dropRefusedByAmsterdam removes, once, at the first reset onto an Amsterdam
// head of a Profile 1 chain, the transactions admitted before amsterdamTime
// that Amsterdam's gas rules refuse. Admission judges by the next slot, so
// none is added after that. Call it with pool.mu held.
func (pool *TxsPool) dropRefusedByAmsterdam(head block.IBlock) {
	if pool.amsterdamSwept || head == nil || !pool.chainconfig.IsProfile1() || !pool.chainconfig.IsGlamsterdam(head.Time()) {
		return
	}
	pool.amsterdamSwept = true
	var refused []types.Hash
	pool.all.Range(func(hash types.Hash, tx *transaction.Transaction, _ bool) bool {
		if from := tx.From(); from != nil && pool.checkForkGas(tx, *from, true, true, true, true) != nil {
			refused = append(refused, hash)
		}
		return true
	}, true, true)
	for _, hash := range refused {
		pool.removeTx(hash, true)
	}
	if len(refused) > 0 {
		log.Info("Dropped transactions Amsterdam refuses", "count", len(refused))
	}
}

// nextBlockNumber is the height of the block a transaction admitted now can be
// included in at the earliest; false without a head.
func (pool *TxsPool) nextBlockNumber() (uint64, bool) {
	head := currentBlock(pool.bc)
	if head == nil || head.Number64() == nil {
		return 0, false
	}
	return head.Number64().Uint64() + 1, true
}

// validateSender verifies that the transaction signature is valid and, when the
// transaction declares a sender, that it is the one the signature recovers to.
//
// The signature is the authority on who sent a transaction; a declared From is
// a claim. It used to be REQUIRED here, which quietly coupled the pool to a
// wire format that carried one: transactions gossiped in the standard Ethereum
// encoding have no From field at all, so every one of them was rejected as
// having a "nil From address" -- at Debug level, on a fleet running at Info, so
// the whole mempool gossip pipeline was silently dead again. A missing From is
// now filled in from the recovery, and a present one still has to match.
func (pool *TxsPool) validateSender(tx *transaction.Transaction) bool {
	declaredFrom := tx.From()
	if tx.Type() == transaction.PostQuantumTxType {
		next, ok := pool.nextBlockNumber()
		if !ok || !pool.eip1559 || !pool.chainconfig.IsPQTx(next) {
			return false
		}
		sender, err := transaction.Sender(transaction.NewFalconTransactionSigner(pool.chainconfig.ChainID), tx)
		if err != nil || (declaredFrom != nil && sender != *declaredFrom) {
			return false
		}
		tx.SetFrom(sender)
		return true
	}

	v, r, s := tx.RawSignatureValues()
	if v == nil || r == nil || s == nil {
		log.Debug("Transaction has nil signature values")
		return false
	}
	if r.IsZero() || s.IsZero() {
		log.Debug("Transaction has zero R or S signature value")
		return false
	}

	// Derive recovery ID from V. For EIP-155 protected transactions,
	// V = chainId*2 + 35 + parity, so we need to extract parity (0 or 1).
	vVal := v.Uint64()
	var vByte byte
	if vVal >= 35 {
		// EIP-155: parity = (V - 35) % 2
		vByte = byte((vVal - 35) % 2)
	} else if vVal >= 27 {
		// Unprotected: V is 27 or 28
		vByte = byte(vVal - 27)
	} else {
		vByte = byte(vVal)
	}
	if !crypto.ValidateSignatureValues(vByte, r, s, true) {
		log.Debug("Transaction signature values are invalid", "v", vVal, "vByte", vByte)
		return false
	}

	signer := transaction.LatestSignerForChainID(pool.chainconfig.ChainID)
	recoveredAddr, err := transaction.Sender(signer, tx)
	if err != nil {
		log.Debug("Failed to recover sender from signature", "err", err)
		return false
	}
	if declaredFrom == nil {
		// No claim to check: adopt what the signature recovered, so the rest of
		// the pool and the miner can read tx.From().
		tx.SetFrom(recoveredAddr)
	} else if recoveredAddr != *declaredFrom {
		log.Debug("Recovered sender does not match declared From",
			"recovered", recoveredAddr, "declared", *declaredFrom)
		return false
	}
	return true
}

// --- Scheduling and lifecycle ---

// requestReset requests a pool reset to the new head block.
func (pool *TxsPool) requestReset(oldBlock block.IBlock, newBlock block.IBlock) <-chan struct{} {
	select {
	case pool.reqResetCh <- &txspoolResetRequest{oldBlock, newBlock}:
		select {
		case done := <-pool.reorgDoneCh:
			return done
		case <-pool.ctx.Done():
			return pool.ctx.Done()
		}
	case <-pool.ctx.Done():
		return pool.ctx.Done()
	}
}

// requestPromoteExecutables requests transaction promotion checks for the given addresses.
func (pool *TxsPool) requestPromoteExecutables(set *accountSet) <-chan struct{} {
	select {
	case pool.reqPromoteCh <- set:
		select {
		case done := <-pool.reorgDoneCh:
			return done
		case <-pool.ctx.Done():
			return pool.ctx.Done()
		}
	case <-pool.ctx.Done():
		return pool.ctx.Done()
	}
}

// queueTxEvent enqueues a transaction event to be sent in the next reorg run.
func (pool *TxsPool) queueTxEvent(tx *transaction.Transaction) {
	select {
	case pool.queueTxEventCh <- tx:
	case <-pool.ctx.Done():
	}
}

// reset reinitializes the pool to match the new blockchain head.
func (pool *TxsPool) reset(oldBlock, newBlock block.IBlock) {
	var reinject []*transaction.Transaction

	if newBlock == nil {
		newBlock = currentBlock(pool.bc)
	}
	if newBlock == nil {
		log.Warn("Skipping txpool reset with unavailable current block")
		return
	}

	if oldBlock != nil {
		oldHeader := oldBlock.Header()
		if oldHeader == nil {
			log.Warn("Skipping transaction reset with missing old header", "new", newBlock.Hash())
		} else if oldHeader.Hash().String() != newBlock.ParentHash().String() {
			oldNum, oldNumErr := requireBlockNumber(oldBlock, "old block number unavailable")
			newNum, newNumErr := requireBlockNumber(newBlock, "new block number unavailable")
			if oldNumErr != nil || newNumErr != nil {
				log.Warn("Skipping transaction reset with unavailable head number", "oldErr", oldNumErr, "newErr", newNumErr)
			} else if depth := uint64(math.Abs(float64(oldNum.Uint64()) - float64(newNum.Uint64()))); depth > 64 {
				log.Debug("Skipping deep transaction reorg", "depth", depth)
			} else if pool.linearExtension(oldHeader.Hash(), oldNum.Uint64(), newBlock, newNum.Uint64()) {
				// The old head is an ancestor of the new one: the pool merely
				// lagged the chain by a block or more, nothing was discarded and
				// there is nothing to reinject. The walk below would read every
				// intermediate block's body to compute an empty difference --
				// 250-480 ms of a 0.8-1.1 s reorg at 100k-transaction blocks
				// (round 35g, node0), and that lag is what leaves already-mined
				// transactions in pending for the next build to trim.
			} else {
				var discarded, included []*transaction.Transaction
				rem := oldBlock
				add := newBlock
				reorgComplete := true

				for reorgComplete {
					remNum, remErr := requireBlockNumber(rem, "old chain block number unavailable")
					addNum, addErr := requireBlockNumber(add, "new chain block number unavailable")
					if remErr != nil || addErr != nil {
						log.Warn("Skipping transaction reset with unavailable reorg block number", "oldErr", remErr, "newErr", addErr)
						reorgComplete = false
						break
					}
					if remNum.Cmp(addNum) != 1 {
						break
					}
					discarded = append(discarded, rem.Body().Transactions()...)
					if rem, _ = pool.bc.GetBlockByHash(rem.ParentHash()); rem == nil {
						log.Error("Unrooted old chain seen by tx pool", "block", oldNum, "hash", oldBlock.Hash())
						return
					}
				}
				for reorgComplete {
					remNum, remErr := requireBlockNumber(rem, "old chain block number unavailable")
					addNum, addErr := requireBlockNumber(add, "new chain block number unavailable")
					if remErr != nil || addErr != nil {
						log.Warn("Skipping transaction reset with unavailable reorg block number", "oldErr", remErr, "newErr", addErr)
						reorgComplete = false
						break
					}
					if addNum.Cmp(remNum) != 1 {
						break
					}
					included = append(included, add.Body().Transactions()...)
					if add, _ = pool.bc.GetBlockByHash(add.ParentHash()); add == nil {
						log.Error("Unrooted new chain seen by tx pool", "block", newNum, "hash", newBlock.Hash())
						return
					}
				}
				if reorgComplete {
					for rem.Hash() != add.Hash() {
						discarded = append(discarded, rem.Body().Transactions()...)
						if rem, _ = pool.bc.GetBlockByHash(rem.ParentHash()); rem == nil {
							log.Error("Unrooted old chain seen by tx pool", "block", oldNum, "hash", oldBlock.Header().Hash())
							return
						}
						included = append(included, add.Body().Transactions()...)
						if add, _ = pool.bc.GetBlockByHash(add.ParentHash()); add == nil {
							log.Error("Unrooted new chain seen by tx pool", "block", newNum, "hash", newBlock.Hash())
							return
						}
					}
					log.Debugf("start to reset txs pool4 discarded %d , included %d, old number :%d ,new number:%d",
						len(discarded), len(included), oldNum.Uint64(), newNum.Uint64())
					reinject = pool.txDifference(discarded, included)
				}
			}
		}
	}

	pool.currentMaxGas = newBlock.GasLimit()
	authorities, fullSweep := pool.newBlockAuthorities(oldBlock, newBlock)

	if len(reinject) > 0 {
		log.Debugf("Reinjecting stale transactions count %d", len(reinject))
	}
	// nil snapshot: reset already holds the lock, and re-injected transactions
	// are revalidated against the state of the block that just arrived, so they
	// read it directly rather than through a batch taken before it.
	pool.addTxsLocked(reinject, false, nil)
	pool.dropRefusedByAmsterdam(newBlock)
	pool.evictCodeSenders(authorities, fullSweep)

	// Update all fork indicators by next pending block number.
	next := big.NewInt(1)
	if blockNumber := newBlock.Number64(); blockNumber != nil {
		next = new(big.Int).Add(blockNumber.ToBig(), big.NewInt(1))
	}
	pool.istanbul = pool.chainconfig.IsIstanbul(next.Uint64())
	pool.eip2718 = pool.chainconfig.IsBerlin(next.Uint64())
	pool.eip1559 = pool.chainconfig.IsLondon(next.Uint64())
}

// slowReorgThreshold is the pool-reorg cost above which the phase breakdown is
// logged at Info. A reorg runs on every new head, so anything lower would put a
// line in the log per block for a path that is normally a few milliseconds.
// headerByHashReader is what linearExtension needs from the chain; the pool's
// IBlockChain does not declare it, BlockChain implements it.
type headerByHashReader interface {
	GetHeaderByHash(hash types.Hash) (block.IHeader, error)
}

// linearExtension reports whether the block at oldHash/oldNum is an ancestor
// of newBlock, walking headers only (no bodies). False when it cannot tell.
func (pool *TxsPool) linearExtension(oldHash types.Hash, oldNum uint64, newBlock block.IBlock, newNum uint64) bool {
	if newNum <= oldNum {
		return false
	}
	hr, ok := pool.bc.(headerByHashReader)
	if !ok {
		return false
	}
	h := newBlock.ParentHash()
	for n := newNum - 1; n > oldNum; n-- {
		hdr, err := hr.GetHeaderByHash(h)
		if err != nil || hdr == nil {
			return false
		}
		ch, ok := hdr.(*block.Header)
		if !ok || ch == nil {
			return false
		}
		h = ch.ParentHash
	}
	return h == oldHash
}

// setNextBaseFee sets the base fee of the block after head, where it has one.
func (pool *TxsPool) setNextBaseFee(head block.IBlock) {
	if head == nil {
		return
	}
	number := head.Number64()
	if number == nil || !pool.chainconfig.IsLondon(number.Uint64()+1) {
		return
	}
	if header, ok := head.Header().(*block.Header); ok && header != nil {
		baseFee, _ := uint256.FromBig(misc.CalcBaseFee(pool.chainconfig, header))
		pool.priced.SetBaseFee(baseFee)
	}
}

// pendingSnapshotEnabled gates Pending(false) on the reorg-published
// snapshot (N42_POOL_PENDING_SNAPSHOT=0 restores the locked walk).
func pendingSnapshotEnabled() bool {
	return os.Getenv("N42_POOL_PENDING_SNAPSHOT") != "0"
}

// publishPendingSnapshot stores the pending map for lock-free Pending(false).
// Called under pool.mu at the end of every reorg.
func (pool *TxsPool) publishPendingSnapshot() {
	snap := make(map[types.Address][]*transaction.Transaction, len(pool.pending))
	for addr, list := range pool.pending {
		if txs := list.FlattenReadOnly(); len(txs) > 0 {
			snap[addr] = txs
		}
	}
	pool.pendingSnap.Store(&snap)
}

const slowReorgThreshold = 200 * time.Millisecond

// runReorg runs reset and promoteExecutables on behalf of scheduleLoop.
func (pool *TxsPool) runReorg(done chan struct{}, reset *txspoolResetRequest, dirtyAccounts *accountSet, events map[types.Address]*txsSortedMap) {
	defer close(done)

	var promoteAddrs []types.Address

	// Phase timings for the reorg the pool runs on every new head. Under load
	// this is the path that decides how many transactions become eligible
	// before the next block is built: at a 2s interval every other block came
	// out empty, and at 4s none did, with identical throughput either way --
	// meaning the pool, not the block schedule, sets the ceiling. Without a
	// breakdown there is no way to tell which phase owns it.
	tStart := time.Now()
	var dReset, dPromote, dDemote, dNonces, dTruncate, dSnapshot, dBaseFee time.Duration
	nQueue, nPending := 0, 0

	pool.reorgWaiting.Store(true)
	pool.mu.Lock()
	pool.reorgWaiting.Store(false)
	tLocked := time.Now()
	if reset != nil {
		tR := time.Now()
		pool.reset(reset.oldBlock, reset.newBlock)
		dReset = time.Since(tR)

		// Nonces were reset, discard any events that became stale
		for addr := range events {
			events[addr].Forward(pool.pendingNonces.get(addr))
			if events[addr].Len() == 0 {
				delete(events, addr)
			}
		}
		promoteAddrs = make([]types.Address, 0, len(pool.queue))
		for addr := range pool.queue {
			promoteAddrs = append(promoteAddrs, addr)
		}
	} else {
		// A batch may have come in between the start of this run and the lock. Its
		// senders are promoted here too: truncateQueue below counts what is still
		// queued, executable or not.
		if dirtyAccounts != nil {
			pool.noteUnpromoted(dirtyAccounts)
		}
		if pool.unpromoted != nil {
			promoteAddrs = pool.unpromoted.flatten()
		}
	}
	pool.unpromoted = nil

	tP := time.Now()
	promoted := pool.promoteExecutables(promoteAddrs)
	dPromote = time.Since(tP)

	if reset != nil {
		tD := time.Now()
		pool.demoteUnexecutables()
		dDemote = time.Since(tD)

		tF := time.Now()
		pool.setNextBaseFee(reset.newBlock)
		dBaseFee = time.Since(tF)
		tN := time.Now()
		nonces := make(map[types.Address]uint64, len(pool.pending))
		for addr, list := range pool.pending {
			if highestPending := list.LastElement(); highestPending != nil {
				nonces[addr] = highestPending.Nonce() + 1
			}
		}
		pool.pendingNonces.setAll(nonces)
		dNonces = time.Since(tN)
	}
	tT := time.Now()
	pool.evictStaleQueued()
	pool.truncatePending()
	pool.truncateQueue()
	dTruncate = time.Since(tT)
	tS := time.Now()
	pool.publishPendingSnapshot()
	dSnapshot = time.Since(tS)
	nQueue, nPending = len(pool.queue), len(pool.pending)
	pool.changesSinceReorg = 0
	pool.mu.Unlock()

	if reset != nil && reset.newBlock != nil {
		pool.maybeConvertLegacySidecars(reset.newBlock)
	}

	// Info only when the reorg is slow enough to explain a missed block, Debug
	// otherwise: it runs on every new head and the interesting case is the
	// outlier. Measured on a saturated fleet this is 4-38 ms, comfortably
	// inside a 2s interval -- the pool is not what limits block occupancy.
	if total := time.Since(tStart); reset != nil {
		emit := log.Debug
		if total >= slowReorgThreshold {
			emit = log.Info
		}
		emit("txpool reorg phases",
			"total", total, "lockWait", tLocked.Sub(tStart),
			"reset", dReset, "promote", dPromote, "demote", dDemote,
			"nonces", dNonces, "truncate", dTruncate, "snapshot", dSnapshot, "basefee", dBaseFee,
			"promoted", len(promoted), "queueAccts", nQueue, "pendingAccts", nPending)
	}

	// Notify subsystems for newly added transactions
	for _, tx := range promoted {
		sender := tx.From()
		if sender == nil {
			continue
		}
		addr := *sender
		if _, ok := events[addr]; !ok {
			events[addr] = newTxSortedMap()
		}
		events[addr].Put(tx)
	}
	if len(events) > 0 {
		var txs []*transaction.Transaction
		for _, set := range events {
			txs = append(txs, set.Flatten()...)
		}
		event.GlobalEvent.Send(common.NewTxsEvent{Txs: txs})
	}
}

// scheduleLoop is the main scheduling loop for reorg and promote requests.
func (pool *TxsPool) scheduleLoop() {
	defer pool.wg.Done()

	var (
		curDone       chan struct{}
		nextDone      = make(chan struct{})
		launchNextRun bool
		reset         *txspoolResetRequest
		dirtyAccounts *accountSet
		queuedEvents  = make(map[types.Address]*txsSortedMap)
	)

	for {
		if curDone == nil && launchNextRun {
			// Capture variables before clearing them, to avoid race with the goroutine.
			rReset := reset
			rDirty := dirtyAccounts
			rEvents := queuedEvents
			rDone := nextDone

			go func() {
				defer func() {
					if r := recover(); r != nil {
						log.Errorf("panic in txpool runReorg: %v", r)
						close(rDone)
					}
				}()
				pool.runReorg(rDone, rReset, rDirty, rEvents)
			}()

			curDone, nextDone = nextDone, make(chan struct{})
			launchNextRun = false
			reset, dirtyAccounts = nil, nil
			queuedEvents = make(map[types.Address]*txsSortedMap)
		}

		select {
		case req := <-pool.reqResetCh:
			if reset == nil {
				reset = req
			} else {
				reset.newBlock = req.newBlock
			}
			launchNextRun = true
			// The requester abandons this handshake on pool.ctx.Done (see
			// requestReset), so an unconditional send here blocks forever at
			// shutdown — wg.Wait() in Stop() then hangs and the node dies on
			// the shutdown watchdog. Give the send the same escape.
			select {
			case pool.reorgDoneCh <- nextDone:
			case <-pool.ctx.Done():
				return
			}

		case req := <-pool.reqPromoteCh:
			if dirtyAccounts == nil {
				dirtyAccounts = req
			} else {
				dirtyAccounts.merge(req)
			}
			launchNextRun = true
			select {
			case pool.reorgDoneCh <- nextDone:
			case <-pool.ctx.Done():
				return
			}

		case tx := <-pool.queueTxEventCh:
			sender := tx.From()
			if sender == nil {
				continue
			}
			addr := *sender
			if _, ok := queuedEvents[addr]; !ok {
				queuedEvents[addr] = newTxSortedMap()
			}
			queuedEvents[addr].Put(tx)

		case <-curDone:
			curDone = nil

		case <-pool.ctx.Done():
			if curDone != nil {
				<-curDone
			}
			close(nextDone)
			return
		}
	}
}

// headEventBuffer sizes the pool's ChainHighestBlock channel. The commit
// path publishes heads with TrySend, which never waits: when this buffer is
// full the oldest queued head is evicted for the newest, so the loop always
// sees the latest head. Skipping intermediate heads is safe here: the loop
// resets from the last head it handled to the chain's CURRENT head, and reset
// covers a multi-block gap (a linear extension needs no reinject; a reorg
// walks both branches back to the common ancestor).
const headEventBuffer = 16

// blockChangeLoop listens for new block events and triggers pool resets.
func (pool *TxsPool) blockChangeLoop() {
	defer pool.wg.Done()

	highestBlockCh := make(chan common.ChainHighestBlock, headEventBuffer)
	highestSub, _ := event.GlobalEvent.Subscribe(highestBlockCh)

	oldBlock := pool.bc.CurrentBlock()

	for {
		select {
		case err := <-highestSub.Err():
			// Check if we are shutting down
			select {
			case <-pool.ctx.Done():
				highestSub.Unsubscribe()
				return
			default:
			}
			log.Error("txpool block subscription error, resubscribing", "err", err)
			highestSub.Unsubscribe()
			// Backoff before resubscribing to avoid tight loop
			select {
			case <-time.After(time.Second):
			case <-pool.ctx.Done():
				return
			}
			highestBlockCh = make(chan common.ChainHighestBlock, headEventBuffer)
			highestSub, _ = event.GlobalEvent.Subscribe(highestBlockCh)
		case <-pool.ctx.Done():
			highestSub.Unsubscribe()
			return
		case highestBlock, ok := <-highestBlockCh:
			// Coalesce: the reset targets the chain's current head, so any
			// heads queued behind this one are already covered by it.
			for drained := false; ok && !drained; {
				select {
				case next := <-highestBlockCh:
					highestBlock.Inserted = highestBlock.Inserted || next.Inserted
				default:
					drained = true
				}
			}
			if ok && highestBlock.Inserted {
				head := pool.bc.CurrentBlock()
				// A block write fires this before the block is canonical; for an
				// own block the head has not moved, and a reset from a head to
				// itself still ran promote/demote over every pending account
				// under pool.mu. The next move of the head resets the whole range.
				if oldBlock != nil && head != nil && oldBlock.Hash() == head.Hash() {
					continue
				}
				pool.requestReset(oldBlock, head)
				oldBlock = head
			}
		}
	}
}

// txDifference returns the transactions in a that are not in b.
func (pool *TxsPool) txDifference(a, b []*transaction.Transaction) []*transaction.Transaction {
	remove := make(map[types.Hash]struct{}, len(b))
	for _, tx := range b {
		remove[tx.Hash()] = struct{}{}
	}

	keep := make([]*transaction.Transaction, 0, len(a))
	for _, tx := range a {
		if _, ok := remove[tx.Hash()]; !ok {
			keep = append(keep, tx)
		}
	}
	return keep
}
