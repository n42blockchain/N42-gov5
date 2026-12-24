// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// QMDBRootComputer adapts the append-only twig-forest prototype (lib/qmdb) to
// the state.RootComputer interface, so replay-v2 can drive it like JMT/BMT/MPT.
// P1: in-memory only — validates that the QMDB layout produces a correct,
// deterministic world root from the per-block dirty set. P2 will back the twig
// log with the freezer and the index with MPHF.
//
// NOTE: the QMDB world root commits to live entries at their append slots, so it
// is a function of update history, not a canonical function of the key set. A
// from-live-key-set rebuild yields a different root by design; snapshot-sync must
// ship slot positions (qmdb.SnapshotLog / FromSnapshotLog).

package commitment

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"

	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/state"
)

// QMDBRootComputer maintains a qmdb.Tree across blocks.
type QMDBRootComputer struct {
	t               *qmdb.Tree
	retainedEntries uint64         // optional bounded hot window; does not change persistence
	flushedThrough  uint64         // entry-log slots already persisted (for incremental flush)
	stagedFlushed   uint64         // FlushTo's advanced cursor, adopted only by CommitFlushed
	stagedValid     bool           // stagedFlushed holds a not-yet-committed FlushTo
	mdbxIdx         *qmdbMDBXIndex // non-nil when the live-key index is MDBX-backed
	indexTrusted    uint64         // slot cursor below which the in-RAM index matches the store (ReloadForBuild fast path); 0 = never fully loaded
	indexDelta      int            // live-bits minus index-size baseline after the last full rebuild (fossil slots; see LoadFromTrustedIndex)

	undoRecording bool            // capture per-block undo data in ComputeRoot
	lastUndo      *qmdb.BlockUndo // undo record of the most recent ComputeRoot

	// pending holds the proposer's earlier builds that the live tree has not
	// written yet, oldest first, beneath the build lastUndo describes: the
	// tree's state is base + pending[0] + ... + pending[n-1] + lastUndo. A
	// build chained on an unwritten own block (two-deep speculation) pushes
	// the previous lastUndo here; the write of the oldest pops it
	// (AdoptOwnAppends); a lost view peels everything (PeelAll).
	pending []pendingBuild

	histStore *MDBXQMDBHistoryStore // non-nil when full-history journaling is on

	// liveHistory: the block write journals history from undo records
	// (EnableLiveHistory, qmdb_live_history.go).
	liveHistory bool

	// readers serialises out-of-band point reads (Lookup: the txpool, RPC
	// and the miner's build under N42_STATE_WRITE_QMDB_ONLY) against the
	// owner's mutations. Every method that changes the tree takes it
	// exclusively for its own duration; the owner is one goroutine and calls
	// them in sequence, so the tree a reader sees between two of them is a
	// whole applied state -- the head as executed, possibly not yet
	// persisted, the same thing the layered cache already exposes.
	// Uncontended when no source is installed.
	readers sync.RWMutex
	// holder and holderSince: which writer-side method holds readers and
	// since when (unix ns); 0 when none (qmdb_lock_holder.go, r94a stamp).
	holder      atomic.Uint32
	holderSince atomic.Int64

	// evictLag (N42_QMDB_EVICT_LAG_BLOCKS) keeps flushed entries and twig
	// leaves resident for K blocks after their flush (qmdb.EvictLag).
	// K = 0 evicts everything flushed, as before.
	evictLag qmdb.EvictLag

	// lastFlushHist: the last flushToLocked's FlushHistory time (stamps;
	// under readers held exclusively).
	lastFlushHist   time.Duration
	lastFlushFinish time.Duration // the same for its sink's finish

	// applied is what the tree's values are (P15, AppliedState): the count
	// of value mutations so far and, when the last one was a ComputeRoot
	// labelled for its block (LabelNextRoot), that block. Stored under the
	// exclusive lock, read without it.
	applied atomic.Pointer[QMDBAppliedState]
	// nextLabel is the label the next ComputeRoot of that dirty set takes.
	nextLabel atomic.Pointer[rootLabel]
	// appliedLog holds the last appliedLogLen applied states by Gen
	// (AppliedSince), under appliedMu.
	appliedMu  sync.Mutex
	appliedLog [appliedLogLen]QMDBAppliedState

	// lastSetCold is the most recent SetCold's split (stamps,
	// qmdb_setcold_stamp.go); coldNext a SetColdLean parked while the lock
	// was held, installed by the next exclusive section (qmdb_cold_lean.go).
	lastSetCold atomic.Pointer[SetColdStamp]
	coldNext    atomic.Pointer[coldBinding]
}

// evictLagFromEnv parses N42_QMDB_EVICT_LAG_BLOCKS (unset, invalid or <= 0
// means 0: today's evict-everything-flushed behaviour).
func evictLagFromEnv() int {
	n, err := strconv.Atoi(os.Getenv("N42_QMDB_EVICT_LAG_BLOCKS"))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// SetEvictLag overrides the residency lag (tests/benchmarks) and resets the
// ring of recorded cursors.
func (r *QMDBRootComputer) SetEvictLag(k int) {
	defer r.lockWriter(holderEvictLag)()
	if k < 0 {
		k = 0
	}
	r.evictLag = qmdb.EvictLag{K: k}
}

// evictLaggedLocked evicts through `through` per the residency lag
// (qmdb.EvictLag). Caller holds readers exclusively.
func (r *QMDBRootComputer) evictLaggedLocked(through uint64) {
	if through > r.retainedEntries {
		through -= r.retainedEntries
	} else {
		through = 0
	}
	r.evictLag.Evict(r.t, through, r.flushedThrough)
}

// Lookup reads the live value for keyHash from another goroutine. cold is
// the reader's own transaction (nil to use the owner's attached one, which
// is only safe from the owner). It returns evicted=true when the live entry
// sits below the resident window and cold cannot see it -- the caller's
// transaction predates the flush that wrote it -- so the caller can retry
// with a fresh transaction.
func (r *QMDBRootComputer) Lookup(keyHash qmdb.Hash, cold qmdb.Getter) (value []byte, found bool, evicted bool) {
	t0 := time.Now()
	r.readers.RLock()
	if w := time.Since(t0); w > 50*time.Microsecond {
		qmdbLookupWaitNanos.Add(w.Nanoseconds())
	}
	defer r.readers.RUnlock()
	var cr qmdb.ColdReader = noColdReader{}
	if cold != nil {
		cr = qmdb.ColdReaderFromGetter(cold)
	}
	return r.t.GetVia(keyHash, cr)
}

// LockReaders takes the tree's reader lock for a span of lookups -- a
// Block-STM execution, whose workers would otherwise take and release it per
// read (an atomic add on one shared cache line, 32 workers wide). The tree
// is static for the span: its owner is the caller, and it is waiting. The
// returned func releases the lock.
func (r *QMDBRootComputer) LockReaders() func() {
	r.readers.RLock()
	return r.readers.RUnlock
}

// RootLocked is Root for a caller already inside a LockReaders span. Root
// takes the readers lock for writing, so calling it under LockReaders
// self-deadlocks the goroutine and every reader and writer behind it (round
// 35zzq: the deferred check did exactly that and the fleet produced one block
// in eighteen minutes).
func (r *QMDBRootComputer) RootLocked() types.Hash {
	return types.Hash(r.t.Root())
}

// LookupLocked is Lookup for a caller inside a LockReaders span.
func (r *QMDBRootComputer) LookupLocked(keyHash qmdb.Hash, cold qmdb.Getter) (value []byte, found bool, evicted bool) {
	var cr qmdb.ColdReader = noColdReader{}
	if cold != nil {
		cr = qmdb.ColdReaderFromGetter(cold)
	}
	return r.t.GetVia(keyHash, cr)
}

// ComputeRootPhases is the breakdown of the most recent ComputeRoot: the wait
// for the tree's exclusive lock, building and sorting the op list, ApplyOps
// (index probes, appends, leaf hashing and the twig fold) and the final
// upper-tree fold in Root.
type ComputeRootPhases struct {
	Ops                            int
	LockWait, Collect, Apply, Fold time.Duration
	// Hold is how long the computation held the tree lock exclusively
	// (from acquiring it to the phases' record; r100a stamp, appended).
	Hold time.Duration
	// The run's hint (qmdb_ops_hint.go): whether the block carried one, the
	// op build before the lock (N42_ROOT_OPS_UNLOCKED), and the hinted
	// build's hits, misses, unused entries, why it was not used and the
	// check verdict.
	Hinted                           bool
	PreOps                           time.Duration
	HintUsed                         bool
	HintHits, HintMisses, HintUnused int
	HintWhy, HintCheck               string
	HintBuild                        time.Duration // the hint's build (0 if not ready)
}

// rootOpsUnlockedChecks counts N42_ROOT_OPS_UNLOCKED=check comparisons.
var rootOpsUnlockedChecks atomic.Uint64

// RootOpsUnlockedChecks returns the unlocked switch's check comparisons.
func RootOpsUnlockedChecks() uint64 { return rootOpsUnlockedChecks.Load() }

var lastComputeRoot atomic.Pointer[ComputeRootPhases]

// LastComputeRootPhases returns the breakdown of the most recent ComputeRoot
// in this process (nil before the first).
func LastComputeRootPhases() *ComputeRootPhases { return lastComputeRoot.Load() }

// qmdbLookupWaitNanos accumulates time Lookup spent waiting for the tree's
// owner (round 28 diagnostic: the leader's build against the import's
// ComputeRoot/FlushTo at 163k-transaction blocks).
var qmdbLookupWaitNanos atomic.Int64

// lastLoggedColdReads/lastLoggedResidentHits hold the qmdb read counters at
// the previous "qmdb root phases" line, so each line reports the reads since
// the one before (about one block: the build and the write of it).
var lastLoggedColdReads, lastLoggedResidentHits atomic.Uint64

// QMDBLookupWaitNanos reports the process-wide accumulated Lookup wait.
func QMDBLookupWaitNanos() int64 { return qmdbLookupWaitNanos.Load() }

// noColdReader sees nothing, so a Lookup without a transaction reports an
// evicted entry as evicted instead of faulting through the owner's attached
// reader from a foreign goroutine.
type noColdReader struct{}

func (noColdReader) ColdEntry(uint64) (qmdb.Hash, []byte, bool) { return qmdb.Hash{}, nil, false }

// EnableHistory attaches the full-history recorder (death stamps, key
// versions, top band — lib/qmdb/history.go) writing through tx. Re-point the
// tx each batch with SetHistoryTx. Forces archival entry-row retention.
func (r *QMDBRootComputer) EnableHistory(tx kv.Tx) {
	r.histStore = NewMDBXQMDBHistoryStore(tx)
	r.t.SetHistoryRecorder(qmdb.NewHistoryRecorder(r.histStore))
}

// SetHistoryTx re-points the history store at the current batch's tx.
func (r *QMDBRootComputer) SetHistoryTx(tx kv.Tx) {
	if r.histStore != nil {
		r.histStore.SetTx(tx)
	}
}

// BeginBlockHistory / EndBlockHistory bracket one block's history journaling.
func (r *QMDBRootComputer) BeginBlockHistory(block uint64) error { return r.t.BeginBlock(block) }
func (r *QMDBRootComputer) EndBlockHistory() error               { return r.t.EndBlock() }

// ProofAtHeight reconstructs a membership proof + root at height h from the
// journaled history. The caller verifies the root against the block header.
func (r *QMDBRootComputer) ProofAtHeight(keyHash qmdb.Hash, h uint64) (*qmdb.Proof, qmdb.Hash, bool, error) {
	return r.t.ProofAtHeight(keyHash, h)
}

// EnableUndoRecording makes every subsequent ComputeRoot capture the block's
// undo record (for the recent-window historical proofs); fetch it with
// LastUndo right after the ComputeRoot call.
func (r *QMDBRootComputer) EnableUndoRecording() { r.undoRecording = true }

// pendingBuild is one unwritten own build beneath the current one.
type pendingBuild struct {
	undo        *qmdb.BlockUndo
	root        types.Hash
	cursorAfter uint64 // the tree's cursor when that build finished
}

// ChainPendingBuild keeps the current build's appends on the tree and moves
// its undo record onto the pending stack, so the next build appends on top
// of it. The proposer's build v+1 on its own unwritten block v (track 3c):
// the tree already IS v's post-state. Returns false if there is nothing to
// chain on.
func (r *QMDBRootComputer) ChainPendingBuild() bool {
	defer r.lockWriter(holderChainPending)()
	if r.lastUndo == nil {
		return false
	}
	r.pending = append(r.pending, pendingBuild{undo: r.lastUndo, root: types.Hash(r.t.Root()), cursorAfter: r.t.NextSlot()})
	r.lastUndo = nil
	return true
}

// PendingBuilds reports how many unwritten own builds sit beneath the
// current one.
func (r *QMDBRootComputer) PendingBuilds() int {
	r.readers.RLock()
	defer r.readers.RUnlock()
	return len(r.pending)
}

// PeelAll reverts every unwritten own build: the current one (lastUndo)
// and the pending stack from the newest down. The caller reloads afterwards
// on any error.
func (r *QMDBRootComputer) PeelAll() error {
	defer r.lockWriter(holderPeel)()
	r.noteMutationLocked(nil)
	if u := r.lastUndo; u != nil {
		r.lastUndo = nil
		if err := r.t.ApplyUndo(u); err != nil {
			r.pending = nil
			return err
		}
	}
	for i := len(r.pending) - 1; i >= 0; i-- {
		u := r.pending[i].undo
		r.pending = r.pending[:i]
		if err := r.t.ApplyUndo(u); err != nil {
			r.pending = nil
			return err
		}
	}
	return nil
}

// RevertBlock rolls the live QMDB tree back across one block using its undo
// record, repairing the persisted positional layout in the same tx and
// adopting the rewound flush cursor. This is the state half of a HotStuff
// same-height sibling switch: the QMDB root is append-history-dependent, so a
// competing block MUST be re-executed on the reverted tree — executing it on
// top of the un-reverted one appends at shifted slots and forks the root
// permanently vs nodes that only ever applied the winner.
//
// Call with the most recently applied block's undo first (newest→oldest for
// deeper unwinds). tx must be the same RwTx the subsequent re-execution
// flushes through.
func (r *QMDBRootComputer) RevertBlock(tx kv.RwTx, undo *qmdb.BlockUndo) error {
	defer r.lockWriter(holderRevert)()
	r.noteMutationLocked(nil)
	// Re-point the cold entry reader + leaf store at THIS tx first: the tree's
	// attached readers still reference whatever tx the last execution ran with
	// (evmRecord re-points them per block, then closes that tx) — reading
	// through a closed tx segfaults inside MDBX cursor open.
	r.setColdLocked(tx)
	if r.mdbxIdx != nil {
		r.mdbxIdx.setTx(tx)
	}
	// Any not-yet-consumed lastUndo describes appends relative to the tree
	// position this revert is about to abandon; replaying it later (the
	// dangling-candidate peel) would double-revert against the rewound tree.
	// The caller peels dangling appends BEFORE reverting, so at this point a
	// leftover record is stale by construction — drop it. A staged flush from
	// that abandoned position is equally stale.
	r.lastUndo = nil
	r.abortFlushedLocked()
	var pd qmdb.PutDeleter = tx
	if qmdb.EntryPackOn() {
		pd = qmdb.NewEntryPacker(tx, true) // eager: nothing to finish
	}
	ft, err := r.t.ApplyUndoWithStorage(pd, undo, r.flushedThrough)
	if err != nil {
		return err
	}
	r.flushedThrough = ft
	return nil
}

// RewindForUndo brings a PERSISTENT speculative-build computer (the miner's)
// in line with a branch switch the live tree took: the block this undo
// record describes was applied to the store at [u.PrevNextSlot, ...) and has
// since been reverted there. If this tree loaded those appends, peel them the
// same way -- after any dangling candidate above them -- so its index stays
// exact, and lower the trust cursor to the block's first slot so the next
// ReloadForBuild rescans only what the winning sibling rewrote. A peel
// failure voids the trust (the next build rebuilds from the entry log)
// rather than leave a tree the followers cannot reproduce: round 35z, the
// leader's speculative block after a switch at 13964697 carried a root six
// followers rejected. cold is the read transaction the peel may fault
// boundary-twig leaves through. Called on the build goroutine only.
func (r *QMDBRootComputer) RewindForUndo(cold kv.Getter, u *qmdb.BlockUndo) error {
	defer r.lockWriter(holderRewind)()
	r.noteMutationLocked(nil)
	if u == nil || r.indexTrusted == 0 || r.indexTrusted <= u.PrevNextSlot {
		return nil // never loaded that block: nothing of it is in this tree
	}
	r.setColdLocked(cold)
	if cu := r.lastUndo; cu != nil {
		r.lastUndo = nil
		if err := r.t.ApplyUndo(cu); err != nil {
			r.indexTrusted = 0
			return fmt.Errorf("peel dangling candidate: %w", err)
		}
	}
	if err := r.t.ApplyUndo(u); err != nil {
		r.indexTrusted = 0
		return err
	}
	r.indexTrusted = u.PrevNextSlot
	if r.flushedThrough > u.PrevNextSlot {
		r.flushedThrough = u.PrevNextSlot
	}
	r.stagedValid = false
	return nil
}

// LastUndo returns the undo record captured by the most recent ComputeRoot
// (nil if recording is disabled or no block was computed yet).
func (r *QMDBRootComputer) LastUndo() *qmdb.BlockUndo { return r.lastUndo }

// TakeUndo returns the most recent ComputeRoot's undo record and clears it, so
// a caller persisting one record per block can detect a block whose root was
// never recomputed (nil = state unchanged → synthesize an empty record) instead
// of re-writing a stale one.
func (r *QMDBRootComputer) TakeUndo() *qmdb.BlockUndo {
	defer r.lockWriter(holderTakeUndo)()
	u := r.lastUndo
	r.lastUndo = nil
	return u
}

// Keep the memory tradeoff opt-in and bounded even for an accidental large
// environment setting. Four million slots cost several hundred MB, depending
// on values, plus their twig heaps; this is a slot limit, not a byte limit.
const maxQMDBRetainedEntries = uint64(4 * 1024 * 1024)

var qmdbRetainedEntries = parseQMDBRetainedEntries(os.Getenv("N42_QMDB_RETAIN_ENTRIES"))

func parseQMDBRetainedEntries(value string) uint64 {
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0
	}
	if n > maxQMDBRetainedEntries {
		return maxQMDBRetainedEntries
	}
	return n
}

// NewQMDBRootComputer creates an empty in-memory QMDB root computer.
func NewQMDBRootComputer() *QMDBRootComputer {
	return &QMDBRootComputer{t: qmdb.New(), retainedEntries: qmdbRetainedEntries, evictLag: qmdb.EvictLag{K: evictLagFromEnv()}}
}

// VoidIndexTrust marks the in-RAM index untrusted, forcing the next
// ReloadForBuild to rebuild it from the entry log (used when a candidate
// peel failed and the index may carry unpeeled mutations).
func (r *QMDBRootComputer) VoidIndexTrust() { r.indexTrusted = 0 }

// ApplyUndo peels a block's appends off the tree under the reader lock.
func (r *QMDBRootComputer) ApplyUndo(undo *qmdb.BlockUndo) error {
	defer r.lockWriter(holderApplyUndo)()
	r.noteMutationLocked(nil)
	return r.t.ApplyUndo(undo)
}

// Tree exposes the underlying tree (for snapshot/proof tests).
func (r *QMDBRootComputer) Tree() *qmdb.Tree { return r.t }

// Root returns the current world root without applying a dirty set.
func (r *QMDBRootComputer) Root() types.Hash {
	defer r.lockWriter(holderRootFold)()
	return types.Hash(r.t.Root())
}

// LoadFrom rebuilds the forest from a previously-flushed positional layout (the
// cross-process resume path — the QMDB root is history-dependent, so resume must
// replay positions, not rebuild from the key set). flushedThrough advances to the
// reloaded cursor so the next flush is incremental.
func (r *QMDBRootComputer) LoadFrom(g qmdb.Getter) error {
	defer r.lockWriter(holderLoad)()
	return r.loadFromLocked(g)
}

func (r *QMDBRootComputer) loadFromLocked(g qmdb.Getter) error {
	r.noteMutationLocked(nil)
	if r.mdbxIdx == nil {
		// In-RAM index: force the rebuild scan. On a mid-run recovery reload
		// the index still reflects the PRE-reload in-memory tree (e.g. reverts
		// a rolled-back tx discarded); Tree.LoadFrom's non-empty-index fast
		// path would keep those stale mappings and later overwrites would
		// deactivate the wrong slots — observed live as cross-node activeBits
		// divergence. The persistent MDBX index is transactional with the
		// store, so it stays consistent and must NOT be rescanned.
		r.t.SetIndex(qmdb.NewIndexFor(r.t, 0))
	}
	if err := r.t.LoadFrom(g); err != nil {
		return err
	}
	r.flushedThrough = r.t.NextSlot()
	r.stagedValid = false // any staged flush described the abandoned layout
	r.indexTrusted = r.t.NextSlot()
	// Baseline for trusted-reload reconciliation: fossil live bits (rows lost
	// to the fixed deadFlushed carryover bug) make this nonzero fleet-wide;
	// the reload invariant is that it stays CONSTANT.
	r.indexDelta = r.t.LiveBits() - r.t.LiveCount()
	return nil
}

// reloadVerify enables the paranoid cross-check: after every fast reload, run an
// INDEPENDENT full rebuild and assert the two agree. Costs a multi-second full
// load per build — diagnostic only, never on by default.
var reloadVerify = os.Getenv("N42_QMDB_RELOAD_VERIFY") == "1"

// ReloadForBuild reloads a PERSISTENT speculative-build computer against the
// store's current layout. A fresh computer pays a full index rescan on every
// build (observed live: ~5s in LoadFrom -> IO-bound, invisible on CPU profiles
// -> chronic view timeouts), and even the sealed-twig O(meta) reload rebuilds
// the WHOLE forest every block — a cost that grows with total history, measured
// at ~0.5s idle / ~2.75s under load while executing the block itself took
// ~0.17s. So the reload runs in three tiers, cheapest first:
//
//  1. incremental — advance the loaded forest across the delta only, and prove
//     it by reproducing the world root persisted with the twig metadata;
//  2. meta-scan   — rebuild the forest from twig metadata, trusting the index
//     below the previous cursor;
//  3. full rebuild — fresh index, rescan the entry log.
//
// Contract: between calls, the ONLY tree mutations must be candidate-build
// ComputeRoot ops, and they must have been peeled back with ApplyUndo before
// this call — then the in-RAM index is exact for every slot below the
// previous load's cursor and only the delta needs scanning. Any doubt
// (peel failure, reconciliation mismatch, root mismatch, first use) drops to the
// next tier automatically, so a tier-1 miss costs latency, never correctness.
func (r *QMDBRootComputer) ReloadForBuild(g qmdb.Getter) error {
	defer r.lockWriter(holderReload)()
	r.noteMutationLocked(nil)
	if r.mdbxIdx != nil || r.indexTrusted == 0 {
		return r.loadFromLocked(g) // persistent index / first load: already right
	}
	prev := r.indexTrusted
	// Tier 1: advance the forest incrementally — cost proportional to what
	// changed since the last build, not to the length of the chain's history.
	// It self-verifies against the world root persisted next to the twig
	// metadata, so a decline/mismatch can only cost a fallback, never a wrong
	// root.
	t0 := time.Now()
	err := r.t.LoadIncremental(g, prev, r.indexDelta)
	if err == nil {
		r.afterReload(g, "incremental", t0)
		return nil
	}
	if errors.Is(err, qmdb.ErrIncrementalUnavailable) {
		log.Debug("qmdb incremental speculative reload declined", "reason", err)
	} else {
		// The delta scan could not account for everything that moved (in-window
		// delete, revert, compaction). Keep it LOUD: it is the signal that the
		// incremental path stopped carrying the fleet.
		log.Warn("qmdb incremental speculative reload rejected; falling back to the full-forest reload",
			"reason", err, "attempt", time.Since(t0))
	}
	// Tier 2: rebuild the whole forest from twig metadata, trusting the index
	// below the previous cursor (O(twigs) point reads, seconds at chain scale).
	t1 := time.Now()
	if err := r.t.LoadFromTrustedIndex(g, prev, r.indexDelta); err != nil {
		// Tier 3 — stale or inconsistent index (in-window delete, revert window,
		// unpeeled mutation): rebuild from scratch. This is the multi-second
		// path - make it VISIBLE (a silent fallback here was an observation
		// blind spot during the dropped-seal hunt).
		log.Warn("qmdb speculative reload fell back to a full index rebuild",
			"reason", err, "fastAttempt", time.Since(t1))
		t2 := time.Now()
		r.t.SetIndex(qmdb.NewIndexFor(r.t, 0))
		if err2 := r.t.LoadFrom(g); err2 != nil {
			return err2
		}
		log.Warn("qmdb speculative full rebuild done", "elapsed", time.Since(t2))
		r.afterReload(g, "full-rebuild", t1)
		return nil
	}
	r.afterReload(g, "meta-scan", t1)
	return nil
}

// afterReload adopts the cursors a completed reload established and, when the
// verify mode is armed, cross-checks the result against an independent rebuild.
func (r *QMDBRootComputer) afterReload(g qmdb.Getter, path string, since time.Time) {
	r.flushedThrough = r.t.NextSlot()
	r.stagedValid = false
	r.indexTrusted = r.t.NextSlot()
	r.indexDelta = r.t.LiveBits() - r.t.LiveCount()
	if reloadVerify {
		r.verifyReload(g, path, time.Since(since))
	}
}

// verifyReload rebuilds the forest from the same store into a THROWAWAY tree via
// the from-scratch path (fresh index, no trust boundary, no reuse) and asserts
// that the reload we just accepted agrees with it on the world root, the live-bit
// population, the forest geometry AND the full keyHash -> slot index mapping.
// Armed with N42_QMDB_RELOAD_VERIFY=1.
//
// This is the only way the incremental path earns trust on a live chain: it
// compares against the exact computation the incremental path is allowed to skip.
//
// The index comparison is not redundant with the root. The QMDB root commits to
// entries at their append slots, so an overwrite of A combined with a delete of
// B inside the same twig can reproduce the root byte for byte while the index
// still maps B to its dead slot — and Tree.Get resolves through the index
// without checking the live bit, so that stale mapping is a SILENT wrong read,
// not a detectable one. Cardinality alone cannot see it either: the stale entry
// keeps the count right. Only the mapping itself does.
func (r *QMDBRootComputer) verifyReload(g qmdb.Getter, path string, elapsed time.Duration) {
	t0 := time.Now()
	ref := qmdb.New() // fresh in-RAM index => LoadFrom does the full rescan
	ref.SetCold(qmdb.ColdReaderFromGetter(g))
	ref.SetLeafStore(qmdb.LeafStoreFromGetter(g))
	if err := ref.LoadFrom(g); err != nil {
		log.Error("QMDB RELOAD VERIFY: reference full rebuild failed", "path", path, "err", err)
		return
	}
	got, want := r.t.Root(), ref.Root()
	gotBits, wantBits := r.t.LiveBits(), ref.LiveBits()
	gotKeys, wantKeys := r.t.LiveCount(), ref.LiveCount()
	gotTwigs, wantTwigs := r.t.NumTwigs(), ref.NumTwigs()
	gotNext, wantNext := r.t.NextSlot(), ref.NextSlot()
	if got != want || gotBits != wantBits || gotKeys != wantKeys || gotTwigs != wantTwigs || gotNext != wantNext {
		log.Error("QMDB RELOAD VERIFY FAILED — reload diverged from an independent full rebuild",
			"path", path,
			"root", types.Hash(got), "wantRoot", types.Hash(want),
			"liveBits", gotBits, "wantLiveBits", wantBits,
			"indexKeys", gotKeys, "wantIndexKeys", wantKeys,
			"twigs", gotTwigs, "wantTwigs", wantTwigs,
			"nextSlot", gotNext, "wantNextSlot", wantNext)
		return
	}
	if !r.verifyReloadIndex(ref, path) {
		return
	}
	log.Info("QMDB RELOAD VERIFY ok", "path", path, "reload", elapsed, "referenceRebuild", time.Since(t0),
		"root", types.Hash(got), "twigs", gotTwigs, "nextSlot", gotNext, "indexKeys", gotKeys)
}

// verifyReloadIndex compares the reloaded tree's index against the reference
// rebuild's, mapping by mapping. The caller has already established that the two
// indexes hold the same NUMBER of keys, so checking that every reference mapping
// is present and identical in the reload proves the two sets are equal — an
// extra key in the reload would have to displace a reference one, which this
// walk reports. Returns false (and logs) on divergence.
func (r *QMDBRootComputer) verifyReloadIndex(ref *qmdb.Tree, path string) bool {
	const maxReported = 8
	var (
		missing  int
		mismatch int
		samples  []any
	)
	iterable := ref.IndexRange(func(keyHash qmdb.Hash, wantSlot uint64) bool {
		gotSlot, ok := r.t.IndexLookup(keyHash)
		switch {
		case !ok:
			missing++
		case gotSlot != wantSlot:
			mismatch++
		default:
			return true
		}
		if len(samples) < maxReported*6 { // 6 log fields per reported mapping
			samples = append(samples, "key", types.Hash(keyHash), "gotSlot", gotSlot, "wantSlot", wantSlot)
		}
		return true // keep counting: the totals say how deep the damage goes
	})
	if !iterable {
		// The MDBX-backed index is transactional with the store and is never
		// rebuilt by the reload tiers, so it is out of scope here — but say so
		// rather than let the "ok" line imply a check that did not run.
		log.Info("QMDB RELOAD VERIFY: index comparison skipped (non-iterable index)", "path", path)
		return true
	}
	if missing == 0 && mismatch == 0 {
		return true
	}
	log.Error("QMDB RELOAD VERIFY FAILED — index diverged from an independent full rebuild "+
		"(the world root matched, so this is exactly the class of stale mapping a root check cannot see)",
		append([]any{"path", path, "missing", missing, "mismatched", mismatch}, samples...)...)
	return false
}

// FlushTo persists entries appended since the last flush plus twig metadata and
// recovery meta (positional, sequential). Returns bytes written.
//
// The advanced flush cursor is only STAGED here: the writes live in p's
// transaction, which may still roll back. The caller must follow up with
// CommitFlushed once that tx commits (or AbortFlushed if it rolls back) —
// adopting the cursor before the tx is durable is how a rollback used to
// leave flushedThrough pointing past rows that never reached disk, silently
// skipping them on every later flush.
func (r *QMDBRootComputer) FlushTo(p qmdb.Putter) (int, error) {
	defer r.lockWriter(holderFlush)()
	return r.flushToLocked(p)
}

// flushToLocked is FlushTo with readers held exclusively.
func (r *QMDBRootComputer) flushToLocked(p qmdb.Putter) (int, error) {
	// Settle the batch's accumulated death-stamp deltas first (one
	// read-modify-write per touched twig per batch), same tx as the flush.
	tHist := time.Now()
	err := r.t.FlushHistory()
	r.lastFlushHist, r.lastFlushFinish = time.Since(tHist), 0
	if err != nil {
		return 0, err
	}
	sink, finish := qmdb.FlushSink(p, false)
	next, n, err := r.t.FlushTo(sink, r.flushedThrough)
	if err != nil {
		return n, err
	}
	tFinish := time.Now()
	err = finish()
	r.lastFlushFinish = time.Since(tFinish)
	if err != nil {
		return n, err
	}
	r.stagedFlushed = next
	r.stagedValid = true
	if r.mdbxIdx != nil {
		r.mdbxIdx.persistCount() // index rows are already written through the tx
	}
	return n, nil
}

// FlushPersistsAll reports whether FlushTo's rows are everything this
// computer persists for a block -- no MDBX-backed index written through the
// block's transaction, no history journal -- so the rows can be captured
// into a buffer and replayed into the block's transaction later (the lag
// executor's ordered writer and the range catch-up pipelining).
func (r *QMDBRootComputer) FlushPersistsAll() bool {
	r.readers.RLock()
	defer r.readers.RUnlock()
	return r.mdbxIdx == nil && r.histStore == nil && !r.liveHistory
}

// FlushPersistsAllButLiveHistory is FlushPersistsAll for a writer that
// journals the live history itself, from inputs it took when the tree held
// the block's post-state (the lag executor's ordered writer).
func (r *QMDBRootComputer) FlushPersistsAllButLiveHistory() bool {
	r.readers.RLock()
	defer r.readers.RUnlock()
	return r.mdbxIdx == nil && r.histStore == nil
}

// CommitFlushed adopts the cursor staged by the last FlushTo after its
// surrounding transaction committed. Call before EvictFlushed — eviction only
// covers slots below the ADOPTED cursor, so an uncommitted flush never has its
// rows dropped from RAM.
func (r *QMDBRootComputer) CommitFlushed() {
	defer r.lockWriter(holderCommitFlushed)()
	if r.stagedValid {
		r.flushedThrough = r.stagedFlushed
		r.stagedValid = false
	}
	r.t.CommitFlush()
}

// AbortFlushed discards the staged cursor after the surrounding transaction
// rolled back and re-queues the tree's staged dead-row reclaims. Call BEFORE
// peeling the failed block's appends (TakeUndo + ApplyUndo) so the peel sees
// the restored bookkeeping.
func (r *QMDBRootComputer) AbortFlushed() {
	defer r.lockWriter(holderAbortFlushed)()
	// Bookkeeping only (the dead-row reclaim list): the tree's values stay
	// (no noteMutationLocked; the peel that follows a real abort counts).
	r.abortFlushedLocked()
}

func (r *QMDBRootComputer) abortFlushedLocked() {
	r.stagedValid = false
	r.t.AbortFlush()
}

// SetCold attaches the cold entry source (the persisted positional log) so the
// tree can evict flushed entries from RAM and fault them back on demand. It also
// attaches the leaf-blob store (same backing tx) so an evicted twig rehydrates in
// one read. The engine re-points both at the current batch's tx each batch.
//
// It waits for the tree's lock (the previous block's capture holds it from
// the hand-off); the split is stamped (LastSetCold). SetColdLean does not
// wait.
func (r *QMDBRootComputer) SetCold(g qmdb.Getter) {
	t0 := time.Now()
	holder := r.holder.Load()
	unlock := r.lockWriter(holderSetCold)
	tw := time.Now()
	r.installColdLocked(g)
	st := &SetColdStamp{Wait: tw.Sub(t0), Work: time.Since(tw)}
	if st.Wait > lookupWaitNote {
		st.Holder = holder
	}
	r.lastSetCold.Store(st)
	unlock()
}

func (r *QMDBRootComputer) setColdLocked(g qmdb.Getter) {
	if g == nil {
		// Detach: a getter wrapping an expired transaction is a delayed nil
		// panic on the next cold fault (observed live). Callers re-point at a
		// live tx before the next block executes.
		r.t.SetCold(nil)
		r.t.SetLeafStore(nil)
		return
	}
	r.t.SetCold(qmdb.ColdReaderFromGetter(g))
	r.t.SetLeafStore(qmdb.LeafStoreFromGetter(g))
}

// UseMDBXIndex backs the live-key index with an MDBX table (instead of the default
// in-RAM Go map), so the index does not grow the heap with the live key set and
// survives restarts. Call once on the fresh computer BEFORE LoadFrom, with the
// first batch's tx. Re-point per batch with SetIndexTx.
func (r *QMDBRootComputer) UseMDBXIndex(tx kv.RwTx) {
	defer r.lockWriter(holderMdbxIndex)()
	r.noteMutationLocked(nil)
	r.mdbxIdx = newQMDBMDBXIndex(tx)
	r.t.SetIndex(r.mdbxIdx)
}

// ValueSource exposes the live tree for point reads of account and storage
// values. The tree already holds every value the address-keyed `Account` table
// does -- EncodeAccountValue is account.MarshalV2(), the same bytes
// PlainStateWriter puts there -- so a reader over this returns identical data
// without the 16,096 random-keyed rows a block writes to that table.
//
// Reads are only valid while the computer's cold reader is pointed at a live
// transaction (SetCold), which evmRecord does per block, and only from the
// block pipeline's own goroutine: the tree is mutated by ComputeRoot at the end
// of the same block.
func (r *QMDBRootComputer) ValueSource() *qmdb.Tree { return r.t }

// SetIndexTx re-points the MDBX index at the current batch's tx (no-op for the
// in-RAM index). Call each batch alongside SetCold.
func (r *QMDBRootComputer) SetIndexTx(tx kv.RwTx) {
	defer r.lockWriter(holderIndexTx)()
	if r.mdbxIdx != nil {
		r.mdbxIdx.setTx(tx)
	}
}

// EvictFlushed drops, up to the flushed cursor and recoverable from cold, both
// the entry records AND the sealed twig leaf arrays from RAM — bounding the
// resident footprint to the unflushed window plus the active/touched twigs. Must
// be called after FlushTo and after SetCold.
// NextSlot is the tree's append cursor (the slot the next entry takes).
func (r *QMDBRootComputer) NextSlot() uint64 {
	r.readers.RLock()
	defer r.readers.RUnlock()
	return r.t.NextSlot()
}

// FlushedThrough is the slot below which this computer's entries are on disk
// (advanced by CommitFlushed).
func (r *QMDBRootComputer) FlushedThrough() uint64 {
	r.readers.RLock()
	defer r.readers.RUnlock()
	return r.flushedThrough
}

// AdoptOwnAppends keeps the appends of this computer's last ComputeRoot as
// the store's state instead of peeling and re-reading them. The proposer's
// isolated tree builds a block, the live tree replays the same dirty set
// (writeBlockWithState asserts the roots agree, and a QMDB root is
// history-dependent, so the entries sit at the same slots) and flushes it;
// until now the next build then peeled the isolated tree's appends and read
// the identical entries back from MDBX (round 35zd: persistWait 270 +
// reload 180 ms of the leader's 1,270 ms build at 163k). The caller proves
// the trees agree by passing the live tree's cursor: adoption happens only
// if this tree's cursor equals it and there is an undo to drop; otherwise
// nothing changes and the caller takes the peel-and-reload path. The dead-row
// list and the resident entries are released as after a flush of our own.
func (r *QMDBRootComputer) AdoptOwnAppends(liveNext, liveFlushed uint64) bool {
	defer r.lockWriter(holderAdoptAppends)()
	if liveFlushed > liveNext {
		return false
	}
	adopted := false
	// Oldest pending builds first: each one the live tree has written (its
	// cursor reached) is dropped from the stack.
	for len(r.pending) > 0 && r.pending[0].cursorAfter <= liveNext {
		r.pending = r.pending[1:]
		adopted = true
	}
	// The current build, when nothing pends beneath it and the live tree is
	// exactly where it ends.
	if len(r.pending) == 0 && r.lastUndo != nil && r.t.NextSlot() == liveNext {
		r.lastUndo = nil
		adopted = true
	}
	if !adopted {
		return false
	}
	if liveNext > r.indexTrusted {
		r.indexTrusted = liveNext
	}
	if liveFlushed > r.flushedThrough {
		r.flushedThrough = liveFlushed
	}
	r.stagedValid = false
	r.indexDelta = r.t.LiveBits() - r.t.LiveCount()
	if r.evictLag.K > 0 {
		r.t.AdoptFlushedKeep()
		r.evictLaggedLocked(liveFlushed)
	} else {
		r.t.AdoptFlushed(liveFlushed)
	}
	return true
}

// HasUnwrittenBuild reports whether the tree holds appends of an own build
// the live tree has not written: the current one or any pending beneath it.
func (r *QMDBRootComputer) HasUnwrittenBuild() bool {
	r.readers.RLock()
	defer r.readers.RUnlock()
	return r.lastUndo != nil || len(r.pending) > 0
}

func (r *QMDBRootComputer) EvictFlushed() {
	defer r.lockWriter(holderEvict)()
	r.evictLaggedLocked(r.flushedThrough)
}

// ResidentTwigLeaves exposes how many twigs still hold their leaf array (for the
// engine's per-batch memory log).
func (r *QMDBRootComputer) ResidentTwigLeaves() int { return r.t.ResidentTwigLeaves() }

// RootScheme reports the QMDB twig-forest scheme.
func (*QMDBRootComputer) RootScheme() state.RootScheme { return state.RootSchemeQMDB }

// ComputeRoot applies the dirty accounts and storage to the twig forest and
// returns the new world root. Empty accounts and zero storage slots delete.
//
// QMDB is append-only and its root is a function of the APPLICATION ORDER (each
// Set consumes a new slot). Go map iteration is randomized, so applying the dirty
// maps directly would make the root non-reproducible across nodes/runs. We
// therefore collect every operation, sort by keyHash, and apply in that
// deterministic order — so any node replaying the same blocks produces the same
// append sequence and the same root (the cross-node-agreement requirement for a
// physical-layout-dependent commitment).
func (r *QMDBRootComputer) ComputeRoot(
	accounts map[types.Address]*account.StateAccount,
	storage map[types.Address]map[types.Hash]*uint256.Int,
) (types.Hash, error) {
	return r.computeRoot(accounts, nil, storage, nil)
}

// ComputeRootHinted is ComputeRoot for a block whose run handed a hint
// (*AccountOpsHint; qmdb_ops_hint.go). Any other hint is ComputeRoot.
func (r *QMDBRootComputer) ComputeRootHinted(
	accounts map[types.Address]*account.StateAccount,
	storage map[types.Address]map[types.Hash]*uint256.Int,
	hint any,
) (types.Hash, error) {
	h, _ := hint.(*AccountOpsHint)
	return r.computeRoot(accounts, nil, storage, h)
}

// ComputeRootAccounts is ComputeRootHinted for accounts kept in two parts
// (N42_PREHOOK_CREDIT_INDEX): the same ops, so the same root.
func (r *QMDBRootComputer) ComputeRootAccounts(
	accounts *state.RootAccounts,
	storage map[types.Address]map[types.Hash]*uint256.Int,
	hint any,
) (types.Hash, error) {
	h, _ := hint.(*AccountOpsHint)
	live, credits := accounts.Parts()
	return r.computeRoot(live, credits, storage, h)
}

// computeRoot is ComputeRoot with an optional hint (nil: today's path) and
// the accounts of credits (nil: none) beside those of the map.
func (r *QMDBRootComputer) computeRoot(
	accounts map[types.Address]*account.StateAccount,
	credits *state.CreditIndex,
	storage map[types.Address]map[types.Hash]*uint256.Int,
	hint *AccountOpsHint,
) (types.Hash, error) {
	// N42_ROOT_OPS_UNLOCKED: a hinted (lane) block builds its ops before
	// the tree lock; they read only the dirty set.
	var pre []qmdb.Op
	var preSt opsHintStats
	var dPre time.Duration
	unlocked := hint != nil && rootOpsUnlockedMode != rootOpsOff
	if unlocked {
		t := time.Now()
		pre, preSt = buildRootOps(accounts, credits, storage, hint)
		dPre = time.Since(t)
	}
	tLock := time.Now()
	defer r.lockWriter(holderRoot)()
	tHeld := time.Now()
	dLock := tHeld.Sub(tLock)
	var label *rootLabel
	if l := r.nextLabel.Swap(nil); l != nil && l.post.HoldsAccounts(accounts, credits) {
		label = l
	}
	r.noteMutationLocked(label)
	tOps := time.Now()
	var ops []qmdb.Op
	var hst opsHintStats
	if unlocked && rootOpsUnlockedMode == rootOpsOn {
		ops, hst = pre, preSt
	} else {
		// hint == nil: buildRootOpsToday, today's build.
		ops, hst = buildRootOps(accounts, credits, storage, hint)
		if unlocked {
			// Check mode: the ops built before the lock must be these.
			if d := diffOps(ops, pre); d != "" {
				noteRootOpsDiff("unlocked", d)
			}
			rootOpsUnlockedChecks.Add(1)
		}
	}
	dOps := time.Since(tOps)
	if r.undoRecording {
		r.t.StartUndoRecording()
	}
	// ApplyOps runs the sets under the tree's leaf batch: leaf hashes in
	// 16-wide SIMD groups, each touched twig's paths folded once per level
	// and its liveness bitmap hashed once, instead of Set hashing an 11-level
	// path and the bitmap (twice, with the deactivation) for every op. A
	// 163k-transaction block is ~31k ops; eager, they were 183 ms of a
	// follower's 220 ms finalize (round 35zzf's profile). It ends with the
	// tree folded, so Root below is a cached read.
	// N42_QMDB_APPLY_HEADROOM: a lane block's apply grows the entry window
	// with spare capacity when it must reallocate it anyway.
	headroom := hint != nil && rootApplyHeadroomMode != rootOpsOff
	var resident0 int
	var next0 uint64
	if headroom {
		r.t.SetApplyHeadroom(rootApplyHeadroomBlocks * len(ops))
		resident0, next0 = r.t.ResidentEntries(), r.t.NextSlot()
	}
	tApply := time.Now()
	r.t.ApplyOps(ops)
	if headroom {
		r.t.SetApplyHeadroom(0)
		if rootApplyHeadroomMode == rootOpsCheck {
			rootApplyHeadroomChecks.Add(1)
			if grew, appended := r.t.ResidentEntries()-resident0, r.t.NextSlot()-next0; uint64(grew) != appended {
				rootApplyHeadroomMismatches.Add(1)
				noteRootOpsDiff("apply headroom", fmt.Sprintf("window grew %d, appended %d", grew, appended))
			}
		}
	}
	if r.undoRecording {
		r.lastUndo = r.t.StopUndoRecording()
	}
	dApply := time.Since(tApply)
	tFold := time.Now()
	root := types.Hash(r.t.Root())
	dFold := time.Since(tFold)
	lastComputeRoot.Store(&ComputeRootPhases{Ops: len(ops), LockWait: dLock, Collect: dOps, Apply: dApply, Fold: dFold,
		Hold: time.Since(tHeld), Hinted: hint != nil, PreOps: dPre, HintUsed: hst.used, HintHits: hst.hits,
		HintMisses: hst.misses, HintUnused: hst.unused, HintWhy: hst.why, HintCheck: hst.check,
		HintBuild: hint.Took()})
	// Split the two halves of a root computation.
	//
	// QMDB is a BINARY tree, not a Patricia trie: an entry is appended to the
	// next free slot, its leaf is Blake3(0x01||keyHash||value), 2048 leaves make
	// an 11-level binary twig, and the twig roots make the in-memory upper tree
	// (see the package doc in lib/qmdb/qmdb.go). "Apply" is Set/Delete writing
	// leaves and marking twigs dirty; "fold" is recomputeDirtyTwigs plus either
	// updateUpperPath per dirty twig or a full rebuildUpper.
	//
	// The leader pays BOTH halves twice per block -- once on the isolated
	// speculative tree during the build (58.3 ms measured) and again replaying
	// the same ops onto the live tree during the write (59.3 ms) -- and both are
	// on its critical path. Which half dominates decides whether that
	// duplication is attackable: appending the entries to the live tree is work
	// that has to happen, but folding them to a root THERE is arguably
	// redundant, since the root is already known from the isolated computation
	// and the write path only compares the two.
	//
	// Observability only; logged at the same threshold as the other block
	// phases, and only for blocks big enough to matter.
	if len(ops) > 1000 {
		cold, hits := qmdb.ReadCounters()
		dCold := cold - lastLoggedColdReads.Swap(cold)
		dHits := hits - lastLoggedResidentHits.Swap(hits)
		ap := r.t.LastApplyPhases() // zero unless the batch took the sharded apply
		log.Info("qmdb root phases", "ops", len(ops), "applyWorkers", qmdb.ParallelApplyWorkers,
			"shardWorkers", ap.Workers, "shardProbeNs", ap.Probe.Nanoseconds(), "shardSerialNs", ap.Serial.Nanoseconds(),
			"shardCommitNs", ap.Commit.Nanoseconds(), "shardFoldNs", ap.Fold.Nanoseconds(),
			"applyNs", dApply.Nanoseconds(), "foldNs", time.Since(tFold).Nanoseconds(),
			"coldReads", dCold, "residentHits", dHits, "evictLag", r.evictLag.K,
			// shardSerialNs's split (r97a): prep + deact (beside the
			// commit) + live + index; commitWaitNs is the owner's wait for
			// the commit workers after its deactivations.
			"serPrepNs", ap.SerialPrep.Nanoseconds(), "serDeactNs", ap.SerialDeact.Nanoseconds(),
			"commitWaitNs", ap.CommitWait.Nanoseconds(), "serLiveNs", ap.SerialLive.Nanoseconds(),
			"serIndexNs", ap.SerialIndex.Nanoseconds(), "deacts", ap.Deacts, "coldDeacts", ap.ColdDeacts,
			// r100a: serPrepNs's split (twig + entry window growth; undo
			// growth + value block + leaf batch).
			"serGrowNs", ap.SerialGrow.Nanoseconds(), "serValsNs", ap.SerialVals.Nanoseconds(),
			"opsNs", dOps.Nanoseconds(), "lockWaitNs", dLock.Nanoseconds(),
			// r100a: the exclusive hold up to this line.
			"lockHoldNs", time.Since(tHeld).Nanoseconds(),
			// r100a: the run's hint (lane blocks): the ops built before the
			// lock, its hits, misses, unused entries, why it was not used
			// and the check verdict.
			"opsHinted", hint != nil, "opsPreNs", dPre.Nanoseconds(), "opsHintUsed", hst.used,
			"opsHits", hst.hits, "opsMisses", hst.misses, "opsUnused", hst.unused, "opsHintWhy", hst.why,
			"opsHintCheck", hst.check, "applyHeadroom", headroom)
	}
	return root, nil
}

// qmdbSingleFoldMatches/qmdbSingleFoldMismatches (S58, docs/QS_BLOCK_TIME_BUDGET.md
// 6f9) count ComputeRootShared's own outcomes: how many leader blocks the
// live tree's independently-folded root agreed with the isolated build's
// already-known root, and how many did not. Package-level, process-wide --
// there is one leader write path per node.
var (
	qmdbSingleFoldMatches    atomic.Int64
	qmdbSingleFoldMismatches atomic.Int64
)

// QMDBSingleFoldCounts reports the running match/mismatch counts (tests and
// the write-path's own periodic log line).
func QMDBSingleFoldCounts() (matches, mismatches int64) {
	return qmdbSingleFoldMatches.Load(), qmdbSingleFoldMismatches.Load()
}

// ComputeRootShared is ComputeRoot's N42_QMDB_SINGLE_FOLD variant: the
// leader's write path calls this, instead of plain ComputeRoot, to replay a
// SEALED block's own ops onto the live tree when the ISOLATED speculative
// tree (bc.minerRC, 6du) already computed and knows this block's own root,
// sealedRoot -- the "twice per block" duplication 6f9 names (once on the
// isolated tree during the build, again here during the write, both apply
// AND fold, ~58-59ms each on a 163k-transfer block).
//
// v1 (this switch's first version) does NOT yet skip the live tree's own
// fold: it always applies (the live tree's own leaves must land there
// regardless of any sharing -- that half is not what this saves) and always
// folds too, so this round PROVES over live blocks that the shared value
// equals what the live tree's own independent computation produces, before
// a later round trusts sealedRoot alone and skips the second fold for the
// real ~59ms/block. matched=false is a correctness event, never absorbed
// silently: the caller's own existing "live root does not reproduce sealed
// root" abort (internal/blockchain_write.go) still fires exactly as today.
func (r *QMDBRootComputer) ComputeRootShared(
	accounts map[types.Address]*account.StateAccount,
	storage map[types.Address]map[types.Hash]*uint256.Int,
	sealedRoot types.Hash,
) (root types.Hash, matched bool, err error) {
	root, err = r.ComputeRoot(accounts, storage)
	if err != nil {
		return root, false, err
	}
	matched = root == sealedRoot
	if matched {
		qmdbSingleFoldMatches.Add(1)
	} else {
		qmdbSingleFoldMismatches.Add(1)
	}
	if m, mm := QMDBSingleFoldCounts(); (m+mm)%1000 == 0 || !matched {
		log.Info("qmdb single-fold guard", "matched", matched, "matches", m, "mismatches", mm)
	}
	return root, matched, nil
}
