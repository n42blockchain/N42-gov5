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
// State prefetcher. Runs concurrently with block execution,
// speculatively loading accounts and storage slots the predicted
// transaction workload will touch. Uses a context cancellation
// hook so the prefetch goroutines exit cleanly when a block
// commits or aborts.

package internal

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// prefetchRequestType distinguishes different kinds of prefetch requests.
type prefetchRequestType uint8

const (
	prefetchAccount prefetchRequestType = iota
	prefetchStorage
	prefetchCode
)

// prefetchRequest is a single I/O request dispatched to the async I/O pool.
type prefetchRequest struct {
	typ     prefetchRequestType
	address types.Address
	slot    types.Hash // only for prefetchStorage
}

// StatePrefetcher pre-loads state data from the database into cache before
// EVM execution begins. Request generation (parsing transactions) is decoupled
// from I/O execution (MDBX reads) via a bounded channel, enabling the I/O pool
// to batch and overlap reads independently of the parsing goroutines.
type StatePrefetcher struct {
	config    *params.ChainConfig
	predictor *PrefetchPredictor
	genWg     sync.WaitGroup // tracks request-generation goroutines
	ioWg      sync.WaitGroup // tracks I/O worker goroutines
	cancel    context.CancelFunc
	ioChan    chan prefetchRequest // bounded channel for async dispatch
	// feedDone is closed when the current run's feeder goroutine has waited
	// for genWg and closed ioChan. A new run (and Close) must wait for it
	// before touching genWg or ioChan again: the feeder's genWg.Wait may still
	// be in progress after another Wait on genWg returned, and reusing the
	// WaitGroup then panics ("WaitGroup is reused before previous Wait has
	// returned").
	feedDone chan struct{}

	// Metrics.
	accountsPrefetched  atomic.Int64
	storagePrefetched   atomic.Int64
	codePrefetched      atomic.Int64
	predictedPrefetched atomic.Int64
}

// NewStatePrefetcher creates a new prefetcher.
func NewStatePrefetcher(config *params.ChainConfig) *StatePrefetcher {
	return &StatePrefetcher{config: config}
}

// SetPredictor enables predictive slot prefetching based on historical access patterns.
func (p *StatePrefetcher) SetPredictor(pred *PrefetchPredictor) {
	p.predictor = pred
}

// Prefetch starts background goroutines that pre-load state for all
// transactions in the block. The stateReader should be a CachedStateReader
// (or chain: CachedStateReader → PlainStateReader) so that reads populate
// the shared cache.
//
// Architecture: request generators parse transactions and submit prefetchRequest
// structs to a bounded channel. A separate I/O pool drains the channel and
// performs actual MDBX reads.
func (p *StatePrefetcher) Prefetch(blk *block.Block, stateReader state.StateReader) {
	txs := blk.Transactions()
	if len(txs) == 0 {
		return
	}

	header, ok := blk.Header().(*block.Header)
	if !ok {
		return
	}
	if _, err := requireHeaderNumber(header, "header number unavailable"); err != nil {
		return
	}

	// Cancel any previous prefetch to avoid goroutine leak.
	if p.cancel != nil {
		p.cancel()
		p.waitRun()
	}

	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel

	signer := transaction.MakeSignerWithTimestamp(p.config, header.Number.ToBig(), header.Time)
	coinbase := header.Coinbase

	// I/O channel: bounded to decouple request generation from I/O.
	chanSize := len(txs) * 3 // ~3 requests per tx (sender + recipient + coinbase)
	if chanSize > 4096 {
		chanSize = 4096
	}
	p.ioChan = make(chan prefetchRequest, chanSize)
	ioChan := p.ioChan
	feedDone := make(chan struct{})
	p.feedDone = feedDone

	// RACE, UNFIXED: every worker below shares the ONE stateReader this method
	// was handed, and the caller goes on to use that same reader for the block's
	// actual execution. On the import path it is a state.PlainStateReader over
	// one kv.Tx, and MdbxTx.GetOne pulls a per-bucket cached cursor out of an
	// unsynchronised map and calls SeekExact on it -- so these goroutines race
	// each other AND the executor on a single MDBX cursor. Proven with the race
	// detector: lib/kv/mdbx TestGetOneIsNotConcurrencySafe (opt-in via
	// N42_PROVE_MDBX_RACE=1). The same defect halted the chain when the
	// Block-STM path shared a reader the same way; see internal/node/node.go
	// and docs/QS_TPS_BENCHMARK.md.
	//
	// Prefetch is off by default (conf.NodeCfg.Prefetch), which is the only
	// reason this has not been observed in a round. DO NOT ENABLE IT until each
	// worker reads through its OWN transaction -- the pattern the rest of the
	// codebase already uses for concurrent readers (per-worker RoTx in
	// ConcurrentMPTRootComputer, engine_state_adapter, witness_replay_worker).
	// That is a real change and not a comment: NumCPU/2 is 128 workers on the
	// bench box, so "one RoTx per worker" needs a worker count chosen for
	// transactions rather than for cores.
	//
	// SECOND DEFECT, and the one that changes what fixing the first is worth:
	// with the layered DB off, this prefetch WARMS NOTHING THE EXECUTOR READS.
	// The doc comment above says the reader "should be a CachedStateReader ...
	// so that reads populate the shared cache", but evmRecord builds it as
	//
	//     stateReader = state.NewPlainStateReader(tx)
	//     if cache := layered.ExtractCache(db); cache != nil { ...wrap... }
	//
	// and ExtractCache returns non-nil ONLY for a *layered.LayeredDB.
	// LayeredDBCfg.Enable defaults false, no CLI flag sets it, and a normal
	// datadir holds only chaindata/ with no statedb/ or historydb/ -- so on
	// every default deployment the reader handed in here is a bare
	// PlainStateReader with no shared cache behind it. These goroutines then
	// race the executor's cursor to populate a cache that does not exist. The
	// only surviving benefit is incidental MDBX/OS page-cache warming, which is
	// not the mechanism this code was written for and has never been measured.
	//
	// So per-worker RoTx is necessary and NOT sufficient: it would remove the
	// halt risk and leave a feature with no benefit path. Enabling this needs
	// either a cache of its own or LayeredDBCfg.Enable, plus a round showing
	// the warming is worth its cores -- and until then the honest options are
	// to refuse --prefetch when ExtractCache returns nil, or to delete this.
	//
	// Start I/O pool: fewer goroutines than generators.
	ioWorkers := runtime.NumCPU() / 2
	if ioWorkers < 2 {
		ioWorkers = 2
	}
	for i := 0; i < ioWorkers; i++ {
		p.ioWg.Add(1)
		go p.ioWorker(ctx, stateReader)
	}

	// Request generation workers.
	genWorkers := runtime.NumCPU()
	if genWorkers > len(txs) {
		genWorkers = len(txs)
	}

	work := make(chan *transaction.Transaction, len(txs))

	for i := 0; i < genWorkers; i++ {
		p.genWg.Add(1)
		go func() {
			defer p.genWg.Done()
			defer func() {
				if r := recover(); r != nil {
					log.Warn("State prefetcher panic recovered", "err", r)
				}
			}()
			for tx := range work {
				if ctx.Err() != nil {
					return
				}
				p.generateRequests(ctx, tx, signer, coinbase)
			}
		}()
	}

	// Feed transactions to generators, then close ioChan when all generators finish.
	go func() {
		defer close(feedDone)
	feed:
		for _, tx := range txs {
			select {
			case work <- tx:
			case <-ctx.Done():
				break feed
			}
		}
		close(work)
		p.genWg.Wait()
		close(ioChan)
	}()
}

// generateRequests parses a transaction and submits prefetch requests to the I/O channel.
// This method does NOT perform any I/O — it only generates request descriptors.
func (p *StatePrefetcher) generateRequests(ctx context.Context, tx *transaction.Transaction, signer transaction.Signer, coinbase types.Address) {
	sender, err := transaction.Sender(signer, tx)
	if err != nil {
		return
	}

	p.submit(ctx, prefetchRequest{typ: prefetchAccount, address: sender})

	if to := tx.To(); to != nil {
		p.submit(ctx, prefetchRequest{typ: prefetchAccount, address: *to})
		p.submit(ctx, prefetchRequest{typ: prefetchCode, address: *to})
	}

	if accessList := tx.AccessList(); len(accessList) > 0 {
		for _, tuple := range accessList {
			p.submit(ctx, prefetchRequest{typ: prefetchAccount, address: tuple.Address})
			for i := range tuple.StorageKeys {
				p.submit(ctx, prefetchRequest{
					typ:     prefetchStorage,
					address: tuple.Address,
					slot:    tuple.StorageKeys[i],
				})
			}
		}
	}

	p.submit(ctx, prefetchRequest{typ: prefetchAccount, address: coinbase})

	// Predictive prefetching: pre-load historically hot storage slots.
	if p.predictor != nil && tx.To() != nil {
		predicted := p.predictor.PredictSlots(*tx.To(), 8)
		p.predictedPrefetched.Add(int64(len(predicted)))
		for _, slot := range predicted {
			p.submit(ctx, prefetchRequest{
				typ:     prefetchStorage,
				address: *tx.To(),
				slot:    slot,
			})
		}
	}
}

// submit sends a prefetch request to the I/O channel, respecting cancellation.
func (p *StatePrefetcher) submit(ctx context.Context, req prefetchRequest) {
	select {
	case p.ioChan <- req:
	case <-ctx.Done():
	}
}

// ioWorker drains prefetch requests from the channel and performs actual MDBX reads.
func (p *StatePrefetcher) ioWorker(ctx context.Context, reader state.StateReader) {
	defer p.ioWg.Done()
	defer func() {
		if r := recover(); r != nil {
			log.Warn("Prefetch I/O worker panic recovered", "err", r)
		}
	}()

	for req := range p.ioChan {
		if ctx.Err() != nil {
			return
		}

		switch req.typ {
		case prefetchAccount:
			_, _ = reader.ReadAccountData(req.address)
			p.accountsPrefetched.Add(1)

		case prefetchStorage:
			acc, _ := reader.ReadAccountData(req.address)
			if acc != nil {
				slot := req.slot
				_, _ = reader.ReadAccountStorage(req.address, &slot)
				p.storagePrefetched.Add(1)
			}

		case prefetchCode:
			acc, _ := reader.ReadAccountData(req.address)
			if acc != nil && acc.CodeHash != (types.Hash{}) {
				_, _ = reader.ReadAccountCode(req.address, acc.CodeHash)
				p.codePrefetched.Add(1)
			}
		}
	}
}

// waitRun waits for every goroutine of the current run: the feeder (which
// itself waits for the generators) and the I/O workers.
func (p *StatePrefetcher) waitRun() {
	if p.feedDone != nil {
		<-p.feedDone
	}
	p.genWg.Wait()
	p.ioWg.Wait()
}

// Close cancels prefetching and waits for all goroutines to finish.
func (p *StatePrefetcher) Close() {
	if p.cancel != nil {
		p.cancel()
	}
	p.waitRun()

	accounts := p.accountsPrefetched.Load()
	storage := p.storagePrefetched.Load()
	code := p.codePrefetched.Load()
	predicted := p.predictedPrefetched.Load()
	if accounts+storage+code+predicted > 0 {
		log.Debug("State prefetch completed",
			"accounts", accounts,
			"storage", storage,
			"code", code,
			"predicted", predicted,
		)
	}
}
