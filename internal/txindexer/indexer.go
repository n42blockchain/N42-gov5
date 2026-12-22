// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Package txindexer keeps the transaction-lookup index off the consensus path:
// newest blocks in memory, older ones in mmap'd RecSplit segments, oldest in
// the MDBX table they were always written to.
//
// It lives outside the blockchain package on purpose. internal/txlookup reaches
// internal/ethel for the eth-el body decoder, and ethel imports the blockchain
// package, so having the blockchain package own this would close an import
// cycle. Keeping the index behind an interface the blockchain package declares
// for itself is also the better shape: committing a block should not need to
// know what an index is.
//
// CommitToCanonical used to write one MDBX row per transaction, keyed by
// transaction hash, inside the write transaction that advances the committed
// head. Measured across 193 committed blocks at a 480M gas ceiling: 2,700 ms in
// mdbx_txn_commit against 149 ms of work, roughly 77% of a 3.53 s block cycle.
// 22,857 hash-keyed rows touch nearly that many separate B-tree leaves and
// every one has to be written out and fsynced.
//
// Writing the same rows off the consensus path did not help -- MDBX has one
// writer, so the index transaction blocked block building instead and
// throughput fell from 6,476 to 4,025 TPS. The write has to stop, not move.
//
// Enabled by N42_TXINDEX_TAIL=1. Off, nothing here runs and the commit path is
// byte-for-byte what it was.
//
// N42_TXINDEX_TAIL_MAX_TX (perf only, default off) limits the tail: see
// internal/txtailcap. Add never waits on the limit.

package txindexer

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/txlookup"
	"github.com/n42blockchain/N42/internal/txtailcap"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// Chain is the block access the indexer needs.
type Chain interface {
	CurrentBlock() block.IBlock
	GetBlockByNumber(number *uint256.Int) (block.IBlock, error)
}

// Indexer owns the two newer tiers.
type Indexer struct {
	chain       Chain
	db          kv.RwDB
	ctx         context.Context
	txIndexDir  string
	txTail      *txlookup.Tail
	txSegments  *txlookup.Service
	txIndexMu   sync.RWMutex
	txIndexStop chan struct{}
	txIndexDone chan struct{}
	tailCap     *txtailcap.Gate // nil unless N42_TXINDEX_TAIL_MAX_TX is set
}

// New returns an indexer that is not started. Start reports whether the tier
// came up; when it did not, the caller keeps writing the MDBX table.
func New(ctx context.Context, chain Chain, db kv.RwDB, segmentDir string) *Indexer {
	return &Indexer{ctx: ctx, chain: chain, db: db, txIndexDir: segmentDir}
}

// Enabled reports whether the tier is switched on and running.
func (x *Indexer) Enabled() bool { return x != nil && x.txTail != nil }

const (
	// txIndexSealMinTx is how many transactions a segment is worth building
	// for. Small enough that a seal is seconds of background work, large
	// enough that segments do not proliferate.
	txIndexSealMinTx = 1_000_000

	// txIndexSealMaxBlocks seals on block count too, whichever comes first.
	//
	// What a restart costs is set by blocks, not transactions: rebuilding the
	// tail re-reads every unsealed block in full to recover its hashes, and
	// that measured 1.25 GB of allocation -- the largest single source in the
	// node. A transaction threshold alone leaves that unbounded when blocks
	// are small, which is exactly the ordinary case.
	txIndexSealMaxBlocks = 256

	// txIndexKeepBlocks stay in the tail behind the seal point. Sealing reads
	// their hashes and building takes time; a block has to stay answerable
	// throughout, and the newest are the ones most likely to be asked about.
	txIndexKeepBlocks = 64

	// txIndexKeepTx bounds the same keep-behind by transactions. 64 blocks of
	// 163,000 transactions are 10.4M hashes, ~1.1 GB of heap on the qs fleet
	// (round 35zzo); the newest million transactions stay in the tail either way.
	txIndexKeepTx = 1_000_000

	// txIndexSealMaxPerTick is how many seal batches one tick may run back to
	// back. One segment per 15 s tick sealed ~67k transactions a second while a
	// full-block flood commits ~116k; the loop stops as soon as nothing is
	// sealable.
	txIndexSealMaxPerTick = 8

	// txIndexSealWorkers is how many segments one batch builds concurrently.
	// One builder seals a 1M-transaction segment in ~4 s, ~250k transactions a
	// second, and the qs fleet commits 290k: the tail grew without bound, to
	// 2 GB of a node's heap at +150 s (S97). Builds of different ranges are
	// independent; only appending them to the store is ordered.
	txIndexSealWorkers = 3

	// txIndexSealInterval is how often the sealer looks for work. Short, so
	// the tail holds about one segment's worth beyond the keep-behind: a
	// 15 s tick let 4M transactions pile up between looks at 290k a second.
	txIndexSealInterval = 2 * time.Second

	// txIndexMaxRebuildBlocks bounds what a restart will re-read into the tail
	// before it starts sealing instead. Without a bound a node that was down
	// for a long time would try to hold every unsealed block in memory.
	txIndexMaxRebuildBlocks = 4096
)

// txIndexStartKey records the first block whose lookup entries went to the
// tail instead of the table. Blocks below it are in the table and must stay
// readable from there; blocks above it exist only in the tail or a segment, so
// a restart that could not tell them apart would lose them.
var txIndexStartKey = []byte("txindex-tail-start")

// txIndexEnabled reports whether the tail tier is switched on.
func txIndexEnabled() bool {
	v, _ := strconv.ParseBool(os.Getenv("N42_TXINDEX_TAIL"))
	return v
}

// txIndexKeepBlocksVar / txIndexSealMinTxVar (S60, docs/QS_BLOCK_TIME_BUDGET.md
// 6fb) override txIndexKeepBlocks (64) / txIndexSealMinTx (1_000_000) for the
// qs bench's own memory experiments: N42_TXINDEX_KEEP_BLOCKS shrinks how many
// of the newest blocks stay in the in-memory tail behind the seal point
// (64 blocks of 163,000-tx blocks is ~1.1 GB, 6dm); N42_TXINDEX_SEAL_MIN_TX
// exists because SealRangeKeepTx's own sealable range grows as keepBlocks
// shrinks (fewer of the newest blocks are held back), so a smaller keep
// window can also change how many transactions accumulate before a seal
// actually fires -- exposed so keepBlocks can be lowered without also
// having to accept whatever seal cadence that produces. Unset = today,
// byte-for-byte identical (both env reads are no-ops when unset or
// invalid).
func txIndexKeepBlocksVar() int {
	return txIndexEnvInt("N42_TXINDEX_KEEP_BLOCKS", txIndexKeepBlocks)
}

// txIndexSealWorkersVar overrides txIndexSealWorkers (N42_TXINDEX_SEAL_WORKERS).
func txIndexSealWorkersVar() int {
	return txIndexEnvInt("N42_TXINDEX_SEAL_WORKERS", txIndexSealWorkers)
}

func txIndexSealMinTxVar() int {
	return txIndexEnvInt("N42_TXINDEX_SEAL_MIN_TX", txIndexSealMinTx)
}

func txIndexEnvInt(name string, def int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// LookupTx implements rawdb.TxLookupResolver over the tail and the segments.
func (x *Indexer) LookupTx(txHash types.Hash) (uint64, bool) {
	if x.txTail == nil {
		return 0, false
	}
	if n, ok := x.txTail.Lookup(txHash); ok {
		return n, true
	}
	// Keep the reader alive for the whole lookup. Reopen and Stop take the
	// write lock before closing a service, so its mmap cannot disappear under
	// an RPC already using it.
	x.txIndexMu.RLock()
	defer x.txIndexMu.RUnlock()
	if x.txSegments == nil {
		return 0, false
	}
	n, err := x.txSegments.Lookup(nil, txHash)
	if err != nil || n == nil {
		return 0, false
	}
	return *n, true
}

// txSegmentVerifier rejects a segment's phantom hits.
//
// The segments' existence fingerprint is 8 bits, so roughly one out-of-set
// hash in 256 resolves in a segment that does not hold it, and the
// newest-first probe would stop there — measured at 28 wrong blocks in 7,680
// transactions across three segments. Confirming the candidate against the
// block's own transactions is what makes a multi-segment answer trustworthy.
func (x *Indexer) txSegmentVerifier(blockNum uint64, txHash types.Hash) (uint64, bool) {
	blk, err := x.chain.GetBlockByNumber(uint256.NewInt(blockNum))
	if err != nil || blk == nil {
		return 0, false
	}
	for i, tx := range blk.Transactions() {
		if tx.Hash() == txHash {
			return uint64(i), true
		}
	}
	return 0, false
}

// initTxIndex prepares the tail tier. A failure here leaves the chain on the
// table-only path rather than starting with a lookup that answers nothing.
// warnDisabledWithWatermark shouts when the node boots WITHOUT the tail tier
// although a watermark says the tier was on before.
//
// That combination silently loses transaction lookups. Blocks produced while
// the tier was on went to the volatile tail, which is deliberately not
// persisted because the next start re-derives it -- but only if the tier is
// on. Booting with it off skips the rebuild, and the window between the last
// sealed segment and the previous shutdown is then indexed NOWHERE: not in a
// segment, and not in the MDBX table either, because the table path was
// bypassed while the tier was live. Re-enabling later does not fix it on its
// own -- the rebuild resumes from SealedEnd, which has since moved past the
// window.
//
// Cheap to detect, invisible otherwise: it cost a ~330-block hole in
// eth_getTransactionByHash across six nodes before anyone noticed.
func (x *Indexer) warnDisabledWithWatermark() {
	if x.db == nil {
		return
	}
	var mark uint64
	if err := x.db.View(x.ctx, func(tx kv.Tx) error {
		v, err := tx.GetOne(modules.ChainConfig, txIndexStartKey)
		if err == nil && len(v) == 8 {
			mark = binary.BigEndian.Uint64(v)
		}
		return err
	}); err != nil || mark == 0 {
		return
	}
	log.Warn("txindex tail tier OFF although this node ran with it ON before "+
		"(N42_TXINDEX_TAIL unset?): transaction lookups above the watermark may "+
		"be answerable nowhere. Re-enable it, or re-index the affected range.",
		"watermark", mark)
}
func (x *Indexer) Start() bool {
	if x == nil {
		return false
	}
	maxTailTx, maxErr := txtailcap.MaxTxFromEnv()
	if maxErr != nil {
		log.Warn("txindex tail limit off: bad value", "err", maxErr)
	}
	if !txIndexEnabled() {
		if maxTailTx > 0 {
			log.Warn("txindex tail limit set but N42_TXINDEX_TAIL is off: no limit applies", "env", txtailcap.EnvMaxTx)
		}
		x.warnDisabledWithWatermark()
		return false
	}
	if x.txIndexDir == "" {
		log.Warn("txindex tail requested but no segment directory set; staying on the table")
		return false
	}
	if err := os.MkdirAll(x.txIndexDir, 0755); err != nil {
		log.Error("txindex tail disabled: cannot create segment dir", "dir", x.txIndexDir, "err", err)
		return false
	}
	svc, err := txlookup.NewService(x.txIndexDir)
	if err != nil {
		log.Error("txindex tail disabled: cannot open segments", "err", err)
		return false
	}
	svc.SetVerifier(x.txSegmentVerifier)

	head := x.chain.CurrentBlock()
	if head == nil {
		log.Error("txindex tail disabled: no chain head")
		svc.Close()
		return false
	}
	headNum := head.Number64().Uint64()

	start, err := x.txIndexStart(headNum)
	if err != nil {
		log.Error("txindex tail disabled: cannot establish start block", "err", err)
		svc.Close()
		return false
	}
	// Sealed segments already cover up to their end; only what follows needs
	// rebuilding.
	if sealed := txlookup.SealedEnd(x.txIndexDir); sealed > start {
		start = sealed
	}

	x.txSegments = svc
	x.txTail = txlookup.NewTail()
	x.txIndexStop = make(chan struct{})
	x.txIndexDone = make(chan struct{})

	sealedBacklog, err := x.rebuildTxTail(start, headNum)
	if err != nil {
		log.Error("txindex tail disabled: rebuild failed", "from", start, "to", headNum, "err", err)
		x.txTail = nil
		x.txSegments = nil
		close(x.txIndexStop)
		close(x.txIndexDone)
		svc.Close()
		return false
	}
	// The backlog segments were written after svc enumerated the directory, so
	// svc cannot see them. Swap in a reader that can -- before the resolver is
	// published, so no lookup is ever served against the stale list.
	if sealedBacklog {
		if rerr := x.reopenTxSegments(); rerr != nil {
			log.Error("txindex tail disabled: cannot reopen segments after backlog seal",
				"err", rerr)
			x.txTail = nil
			x.txSegments = nil
			close(x.txIndexStop)
			close(x.txIndexDone)
			svc.Close()
			return false
		}
	}

	if x.tailCap = txtailcap.New(maxTailTx); x.tailCap != nil {
		log.Info("txindex tail limit on", "maxTx", x.tailCap.Max(), "resumeTx", x.tailCap.Resume())
		x.observeTail() // the rebuilt tail may already be over the limit
	}
	rawdb.SetTxLookupResolver(x)
	go x.txIndexSealLoop()
	log.Info("txindex tail enabled",
		"dir", x.txIndexDir, "segments", svc.SegmentCount(),
		"tailBlocks", x.txTail.Len(), "tailTxs", x.txTail.TxCount(), "from", start, "head", headNum)
	return true
}

// txIndexStart returns the first block whose entries belong to the tail,
// recording it the first time the tier is switched on.
//
// It must be recorded rather than inferred. Blocks written before the switch
// are in the MDBX table; blocks after it are only in the tail or a segment. A
// restart that guessed would either re-read blocks that are already indexed or,
// worse, skip blocks that are indexed nowhere.
func (x *Indexer) txIndexStart(headNum uint64) (uint64, error) {
	var start uint64
	err := x.db.Update(x.ctx, func(tx kv.RwTx) error {
		v, err := tx.GetOne(modules.ChainConfig, txIndexStartKey)
		if err != nil {
			return err
		}
		if len(v) == 8 {
			start = binary.BigEndian.Uint64(v)
			return nil
		}
		start = headNum + 1
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], start)
		return tx.Put(modules.ChainConfig, txIndexStartKey, buf[:])
	})
	return start, err
}

// rebuildTxTail refills the tail from blocks that are already durable.
//
// This is why the tail does not need to be persisted: it is derivable. When
// the gap is larger than the tail should hold, the older part is sealed into
// segments first rather than held in memory.
// It returns whether it sealed any backlog segment. Those segments are
// written AFTER x.txSegments was opened, so the caller must reopen the
// segment reader before serving lookups -- without that the freshly sealed
// range is findable nowhere until the NEXT restart happens to enumerate it.
// Observed live: a ~330-block window of eth_getTransactionByHash returning
// null on six nodes, healed only by a third restart.
func (x *Indexer) rebuildTxTail(start, head uint64) (sealed bool, err error) {
	if start > head {
		return false, nil
	}
	for head-start+1 > txIndexMaxRebuildBlocks {
		end := start + txIndexMaxRebuildBlocks
		log.Info("txindex: sealing a backlog range before rebuilding the tail",
			"from", start, "to", end-1)
		if err := txlookup.BuildSegmentFromSource(x.ctx, x.txIndexDir, start, end, x.blockTxSource); err != nil {
			return sealed, fmt.Errorf("seal backlog %d-%d: %w", start, end, err)
		}
		sealed = true
		start = end
	}
	for n := start; n <= head; n++ {
		hashes, err := x.blockTxSource(n)
		if err != nil {
			return sealed, err
		}
		x.txTail.Add(n, hashes)
	}
	return sealed, nil
}

// blockTxSource reads one block's transaction hashes in block order.
func (x *Indexer) blockTxSource(n uint64) ([]types.Hash, error) {
	blk, err := x.chain.GetBlockByNumber(uint256.NewInt(n))
	if err != nil {
		return nil, err
	}
	if blk == nil {
		return nil, fmt.Errorf("block %d missing while indexing", n)
	}
	txs := blk.Transactions()
	out := make([]types.Hash, len(txs))
	for i, tx := range txs {
		out[i] = tx.Hash()
	}
	return out, nil
}

// noteTxIndex records a committed block's transactions. Called after the
// commit transaction, so it is never on the critical path.
// Add records a committed block. Called after the commit transaction, so it is
// never on the critical path. The tail takes ownership of hashes: the caller
// builds a fresh slice per block and does not touch it again.
func (x *Indexer) Add(number uint64, hashes []types.Hash) {
	if x != nil && x.txTail != nil {
		x.txTail.AddOwned(number, hashes)
		x.observeTail()
	}
}

// observeTail tells the tail limit the tail's size, once per block or seal.
func (x *Indexer) observeTail() {
	if x.tailCap != nil {
		x.tailCap.Observe(x.txTail.TxCount)
	}
}

func (x *Indexer) txIndexSealLoop() {
	defer close(x.txIndexDone)
	t := time.NewTicker(txIndexSealInterval)
	defer t.Stop()
	for {
		select {
		case <-x.txIndexStop:
			return
		case <-x.ctx.Done():
			return
		case <-t.C:
			for i := 0; i < txIndexSealMaxPerTick && x.sealTxIndexOnce(); i++ {
				select {
				case <-x.txIndexStop:
					return
				case <-x.ctx.Done():
					return
				default:
				}
			}
		}
	}
}

// sealTxIndexOnce builds up to txIndexSealWorkers segments concurrently,
// appends them in block order and reports whether it appended any.
// Sealing then dropping, in that order and never the reverse: a block dropped
// from the tail before it is in a segment is findable nowhere.
func (x *Indexer) sealTxIndexOnce() bool {
	ranges := x.txTail.SealRanges(txIndexSealMinTxVar(), txIndexSealMaxBlocks, txIndexKeepBlocksVar(), txIndexKeepTx, txIndexSealWorkersVar())
	if len(ranges) == 0 {
		return false
	}
	t0 := time.Now()
	built := make([]*txlookup.BuiltSegment, len(ranges))
	errs := make([]error, len(ranges))
	src := x.txTail.Source()
	var wg sync.WaitGroup
	for i, r := range ranges {
		wg.Add(1)
		go func(i int, r txlookup.BlockRange) {
			defer wg.Done()
			built[i], errs[i] = txlookup.BuildSegmentFile(x.ctx, x.txIndexDir, r.Start, r.End, src)
		}(i, r)
	}
	wg.Wait()
	// Append the contiguous prefix that built; anything after a failed build
	// is discarded and stays in the tail, answerable, for the next tick.
	ok := len(ranges)
	for i, err := range errs {
		if err != nil {
			log.Error("txindex seal failed", "from", ranges[i].Start, "to", ranges[i].End, "err", err)
			ok = i
			break
		}
	}
	for _, b := range built[ok:] {
		b.Discard()
	}
	n, err := txlookup.CommitBuiltSegments(x.txIndexDir, built[:ok])
	if err != nil {
		log.Error("txindex seal: append failed", "appended", n, "of", ok, "err", err)
	}
	if n == 0 {
		return false
	}
	end := ranges[n-1].End
	x.txTail.DropBelow(end)
	x.observeTail()
	if err := x.reopenTxSegments(); err != nil {
		log.Error("txindex: sealed but could not reopen segments", "err", err)
		return false
	}
	fields := []interface{}{"from", ranges[0].Start, "to", end - 1, "segments", n,
		"tailBlocks", x.txTail.Len(), "tailTxs", x.txTail.TxCount(), "took", time.Since(t0).Truncate(time.Millisecond)}
	if x.tailCap != nil {
		s := x.tailCap.State()
		fields = append(fields, "limited", s.Limited, "limitedFor", s.Current.Truncate(time.Millisecond),
			"limitedTotal", s.Total.Truncate(time.Millisecond), "limitedEntries", s.Entries)
	}
	log.Info("txindex sealed", fields...)
	return n == len(ranges)
}

// reopenTxSegments swaps in a reader that includes the segment just written.
func (x *Indexer) reopenTxSegments() error {
	svc, err := txlookup.NewService(x.txIndexDir)
	if err != nil {
		return err
	}
	svc.SetVerifier(x.txSegmentVerifier)
	x.txIndexMu.Lock()
	old := x.txSegments
	x.txSegments = svc
	if old != nil {
		// Acquiring the write lock waited for every lookup using old. New
		// lookups will observe svc, so old can now be closed synchronously.
		old.Close()
	}
	x.txIndexMu.Unlock()
	return nil
}

// stopTxIndex ends the sealer. The tail is not flushed: it is derivable from
// blocks that are already durable, and the next start rebuilds it.
func (x *Indexer) Stop() {
	if x == nil || x.txIndexStop == nil {
		return
	}
	select {
	case <-x.txIndexStop:
	default:
		close(x.txIndexStop)
	}
	<-x.txIndexDone
	x.tailCap.Close()
	rawdb.SetTxLookupResolver(nil)
	// Release the segment mmaps. Detaching the resolver prevents new calls;
	// the write lock waits for calls that loaded the resolver just before it
	// was detached.
	x.txIndexMu.Lock()
	svc := x.txSegments
	x.txSegments = nil
	if svc != nil {
		svc.Close()
	}
	x.txIndexMu.Unlock()
}
