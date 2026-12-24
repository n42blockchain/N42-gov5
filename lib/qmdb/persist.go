// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Persistence for the QMDB-twig store. Unlike a content-addressed Merkle tree
// (random hash keys -> random B+tree writes), QMDB persists by POSITION:
//   - the entry log is keyed by the global slot (a strictly increasing uint64),
//     so writes are pure sequential appends (MDBX MDB_APPEND-friendly), and
//   - twig metadata (root + activeBits) is keyed by twig id (also sequential).
// The key->slot index is in-memory (rebuilt from the log), matching QMDB's
// ~2.3 B/entry footprint. This file provides the flush + footprint accounting
// used by the benchmark; the MDBX table wiring lives with the root computer.

package qmdb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/n42blockchain/N42/log"
)

var (
	// errPreSplitMeta: the on-disk twig metadata predates the split twig
	// commitment (root formula change). There is no in-place migration — the
	// chain must be re-replayed under the new format.
	errPreSplitMeta = errors.New("qmdb: pre-split-commitment twig metadata — re-replay this database under the split twig commitment")
	// errTwigMetaInconsistent: stored root ≠ recomputed/combined root.
	errTwigMetaInconsistent = errors.New("qmdb: twig metadata inconsistent (stored root does not match leafRoot+bits)")
)

// Putter is the minimal sink the tree flushes into (an adapter over kv.RwTx or a
// byte counter for benchmarks).
type Putter interface {
	Put(table string, key, value []byte) error
}

// Getter is the minimal source the tree reloads from (an adapter over kv.Tx).
// GetOne returns nil (not an error) for an absent key.
type Getter interface {
	GetOne(table string, key []byte) ([]byte, error)
}

// Deleter is the optional sink capability used to reclaim dead entry rows
// (kv.RwTx satisfies it). When the Putter passed to FlushTo also implements
// Deleter, rows of slots deactivated after they were flushed are deleted, so
// the on-disk entry log tracks the live set instead of the full history.
type Deleter interface {
	Delete(table string, k []byte) error
}

// Table names for the positional layout.
const (
	EntryTable  = "qmdbEntries"    // BE8(slot) -> keyHash(32) || value
	TwigTable   = "qmdbTwigs"      // BE8(twigID) -> twigRoot(32) || activeBits(256)
	MetaTable   = "qmdbMeta"       // "root","version","nextSlot","liveCount"
	LeavesTable = "qmdbTwigLeaves" // BE8(twigID) -> TwigSize*32 leaf blob (fast rehydrate)
)

// Twig leaf blobs are stored SPARSE: most slots in a sealed twig are null
// (deactivated or never written — ~90% on the converted chain), and the raw
// 64 KiB-per-twig format spent 1.8 GB at 12.7M blocks mostly on zero bytes.
//
//	[0] 0xFE  — sparse marker (a raw legacy blob is exactly TwigSize*32 bytes
//	            and is still accepted on read)
//	[1] 0x01  — version
//	[2:2+TwigSize/8] presence bitmap (bit set = non-null leaf)
//	then the non-null 32 B leaf hashes in slot order.
const (
	sparseLeavesMarker  = 0xFE
	sparseLeavesVersion = 0x01
	leavesBitmapLen     = TwigSize / 8
)

// encodeSparseLeaves packs the non-null leaves of a twig's node heap.
func encodeSparseLeaves(nodes *[2 * TwigSize]Hash) []byte {
	nonNull := 0
	for i := 0; i < TwigSize; i++ {
		if nodes[TwigSize+i] != nullHash {
			nonNull++
		}
	}
	out := make([]byte, 2+leavesBitmapLen, 2+leavesBitmapLen+32*nonNull)
	out[0], out[1] = sparseLeavesMarker, sparseLeavesVersion
	for i := 0; i < TwigSize; i++ {
		if h := nodes[TwigSize+i]; h != nullHash {
			out[2+i/8] |= 1 << uint(i%8)
			out = append(out, h[:]...)
		}
	}
	return out
}

// decodeSparseLeavesInto expands a sparse blob straight into the leaf half of
// a node heap. It exists to keep the boot path from allocating: the caller
// used to take a TwigSize*32 byte slice from decodeSparseLeaves and then copy
// 2048 hashes out of it, so every twig loaded cost a 64 KiB temporary that was
// garbage the moment the copy finished. Across a 36k-twig forest that alone
// was 4.5 GB of boot-time allocation.
//
// Reports whether the blob was well-formed; leaves dst untouched otherwise.
func decodeSparseLeavesInto(v []byte, dst *[2 * TwigSize]Hash) bool {
	if len(v) < 2+leavesBitmapLen || v[0] != sparseLeavesMarker || v[1] != sparseLeavesVersion {
		return false
	}
	bitmap := v[2 : 2+leavesBitmapLen]
	p := v[2+leavesBitmapLen:]
	// Validate before writing: a truncated blob must not leave half a twig
	// hydrated, because the caller treats a false return as "fall back to the
	// entry log" and would otherwise mix the two.
	need := 0
	for _, b := range bitmap {
		need += popcount8(b)
	}
	if len(p) != need*32 {
		return false
	}
	for i := 0; i < TwigSize; i++ {
		if bitmap[i/8]&(1<<uint(i%8)) == 0 {
			continue
		}
		copy(dst[TwigSize+i][:], p[:32])
		p = p[32:]
	}
	return true
}

// decodeSparseLeaves expands a sparse blob to the raw TwigSize*32 layout.
// Returns nil if the blob is malformed. Kept for the LeafStore interface,
// whose other implementations hand back raw blobs; the boot path uses
// decodeSparseLeavesInto instead.
func decodeSparseLeaves(v []byte) []byte {
	if len(v) < 2+leavesBitmapLen || v[0] != sparseLeavesMarker || v[1] != sparseLeavesVersion {
		return nil
	}
	bitmap := v[2 : 2+leavesBitmapLen]
	p := v[2+leavesBitmapLen:]
	out := make([]byte, TwigSize*32)
	for i := 0; i < TwigSize; i++ {
		if bitmap[i/8]&(1<<uint(i%8)) == 0 {
			continue
		}
		if len(p) < 32 {
			return nil // truncated
		}
		copy(out[i*32:(i+1)*32], p[:32])
		p = p[32:]
	}
	if len(p) != 0 {
		return nil // trailing garbage
	}
	return out
}

// leafStoreGetter adapts a Getter into a LeafStore (reads the QMDBTwigLeaves
// blob, accepting both the sparse and the raw legacy format).
type leafStoreGetter struct{ g Getter }

func (l leafStoreGetter) Leaves(id int) ([]byte, bool) {
	blob, ok, _ := l.LeavesChecked(id)
	return blob, ok
}

// LeafStoreChecked is an optional LeafStore extension that tells an absent
// blob apart from an unreadable one. A read error (for example a getter over
// a transaction that already ended) is not evidence that the blob is absent.
type LeafStoreChecked interface {
	LeavesChecked(id int) (blob []byte, ok bool, err error)
	HasLeavesChecked(id int) (bool, error)
}

// LeavesChecked implements LeafStoreChecked. A malformed blob reads as absent,
// as it always has; only a read failure is an error.
func (l leafStoreGetter) LeavesChecked(id int) ([]byte, bool, error) {
	v, err := l.g.GetOne(LeavesTable, be8(uint64(id)))
	if err != nil {
		return nil, false, err
	}
	if len(v) == 0 {
		return nil, false, nil
	}
	if len(v) == TwigSize*32 {
		return v, true, nil // raw legacy blob
	}
	if exp := decodeSparseLeaves(v); exp != nil {
		return exp, true, nil
	}
	return nil, false, nil
}

// HasLeavesChecked implements LeafStoreChecked.
func (l leafStoreGetter) HasLeavesChecked(id int) (bool, error) {
	v, err := l.g.GetOne(LeavesTable, be8(uint64(id)))
	if err != nil {
		return false, err
	}
	return len(v) > 0, nil
}

// LeafStoreInto is an optional LeafStore extension: hydrate a twig's node
// heap in place. A LeafStore that cannot avoid materializing a blob simply
// does not implement it and the caller copies as before.
type LeafStoreInto interface {
	LeavesInto(id int, dst *[2 * TwigSize]Hash) bool
}

// LeavesInto implements LeafStoreInto.
func (l leafStoreGetter) LeavesInto(id int, dst *[2 * TwigSize]Hash) bool {
	v, err := l.g.GetOne(LeavesTable, be8(uint64(id)))
	if err != nil || len(v) == 0 {
		return false
	}
	if len(v) == TwigSize*32 { // raw legacy blob
		for i := 0; i < TwigSize; i++ {
			copy(dst[TwigSize+i][:], v[i*32:(i+1)*32])
		}
		return true
	}
	return decodeSparseLeavesInto(v, dst)
}

// HasLeaves implements LeafPresence.
func (l leafStoreGetter) HasLeaves(id int) bool {
	v, err := l.g.GetOne(LeavesTable, be8(uint64(id)))
	return err == nil && len(v) > 0
}

// LeafStoreFromGetter wraps a Getter (kv.Tx / map store) as a LeafStore.
func LeafStoreFromGetter(g Getter) LeafStore { return leafStoreGetter{g} }

func be8(v uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	return b[:]
}

// FlushTo appends entries written since the last flush (sequential), writes dirty
// twig metadata (sequential by id), and the recovery meta. Returns bytes written.
// flushedThrough is the slot cursor already persisted (0 on first flush).
func (t *Tree) FlushTo(p Putter, flushedThrough uint64) (uint64, int, error) {
	bytesW := 0
	// Per-table accounting. The MDBX commit that follows costs in proportion to
	// the PAGES this flush dirties, and the three tables dirty pages very
	// differently: EntryTable rows are strictly ascending appends (contiguous new
	// pages), while TwigTable and especially LeavesTable OVERWRITE existing rows —
	// a 64 KiB leaf blob per dirty twig, copied on write. Attribute them so the
	// commit cost can be pinned on a table instead of guessed at.
	var (
		entryRows, twigRows, leafRows    int
		entryBytes, twigBytes, leafBytes int
		flushStart                       = time.Now()
	)
	st := FlushStats{TwigsForest: len(t.twigs)}
	defer func() {
		st.EntryRows, st.TwigRowsN, st.LeafRowsN = entryRows, twigRows, leafRows
		t.lastFlush = st
		if entryRows+twigRows+leafRows > 0 {
			log.Debug("qmdb flush tables",
				"entryRows", entryRows, "entryKB", entryBytes>>10,
				"twigRows", twigRows, "twigKB", twigBytes>>10,
				"leafRows", leafRows, "leafKB", leafBytes>>10,
				"elapsed", time.Since(flushStart))
		}
	}()
	// Recompute dirty twig roots FIRST so the per-twig meta below persists the
	// CURRENT root (resume's fast path trusts these stored roots). Without this a
	// dirty twig would flush a stale root.
	root := t.Root()
	tPhase := time.Now()
	st.Root = tPhase.Sub(flushStart)
	// Append new entries [flushedThrough, nextSlot). These are always in the
	// resident window (eviction only drops already-flushed slots). Under the
	// split commitment DEAD slots' frozen leaf hashes stay part of the twig
	// commitment forever, so their rows may be elided ONLY when a leaf store
	// persists the blobs (the alternate leaf-recovery source); a blob-less
	// tree writes every row so a reload can rebuild the frozen leaves.
	c := t.captureTo(p) // nil: row by row
	from := flushedThrough
	if c != nil {
		n, size, ok, err := c.entries(from)
		if err != nil {
			return flushedThrough, bytesW, err
		}
		if ok {
			bytesW, entryRows, entryBytes, from = size, n, size, t.nextSlot
		}
	}
	for s := from; s < t.nextSlot; s++ {
		e, ok := t.entryAt(s)
		if !ok {
			continue
		}
		if !e.active && t.leafStore != nil && !t.retainDeadRows() {
			continue // dead at flush; blob carries its frozen leaf (non-archive)
		}
		if e.hashOnly {
			// Imported from a tombstone: no row to write, and without a leaf
			// store nothing else would carry its frozen leaf.
			return flushedThrough, bytesW, &HashOnlySlotError{Slot: s, Op: "a flush without a leaf store"}
		}
		val := make([]byte, 0, 32+len(e.value))
		val = append(val, e.keyHash[:]...)
		val = append(val, e.value...)
		if err := p.Put(EntryTable, be8(s), val); err != nil {
			return flushedThrough, bytesW, err
		}
		bytesW += 8 + len(val)
		entryRows++
		entryBytes += 8 + len(val)
	}
	now := time.Now()
	st.Entries, tPhase = now.Sub(tPhase), now
	t.packsGone.reset()
	// Reclaim rows of slots that were flushed earlier but have since died —
	// ONLY when a leaf store is wired: the persisted leaf blob then carries the
	// dead slots' frozen hashes, so their rows are never needed again. Without
	// a leaf store the rows are the only leaf-recovery source — keep them.
	if d, ok := p.(Deleter); ok && t.leafStore != nil && !t.retainDeadRows() && len(t.deadFlushed) > 0 {
		staged, dead := len(t.stagedDead), t.deadFlushed
		if c != nil {
			done, err := c.dead()
			if err != nil {
				return flushedThrough, bytesW, err
			}
			if done {
				dead = nil
			}
		}
		// A sealed, evicted twig may have NO persisted blob: the genesis seed
		// flushes without a leaf store, so a genesis alloc larger than one twig
		// leaves twig 0 with entry rows only. Deleting its dead rows then
		// destroys the frozen leaves for good and the next reload fails with
		// errTwigMetaInconsistent. Make sure the blob exists first (rebuilding
		// it from the still-present rows), and keep the rows when it cannot.
		var keep map[int]struct{}
		var err error
		if len(dead) > 0 {
			keep, err = t.ensureBlobsForReclaim()
		}
		if err != nil {
			// The leaf source could not be read: nothing is known about the
			// blobs, so neither delete nor hold. deadFlushed stays queued and
			// the caller's transaction rolls back.
			return flushedThrough, bytesW, err
		}
		for _, s := range dead {
			if _, hold := keep[int(s/TwigSize)]; hold {
				// No blob and none could be rebuilt: the row stays on disk
				// as the frozen leaf's only source.
				continue
			}
			if entryPackOn {
				// Cutting one entry out of a pack reads and writes the pack.
				// The entry stays until the pack's last live one dies, which
				// brings its own slot here.
				if dropped, err := t.dropDeadPack(d, s); err != nil {
					return flushedThrough, bytesW, err
				} else if dropped {
					t.stagedDead = append(t.stagedDead, s)
				}
				continue
			}
			if err := d.Delete(EntryTable, be8(s)); err != nil {
				return flushedThrough, bytesW, err
			}
			// Stage instead of dropping: the deletes live in the caller's tx,
			// which may still roll back. CommitFlush finalizes, AbortFlush
			// re-queues.
			t.stagedDead = append(t.stagedDead, s)
		}
		st.DeadRows = len(t.stagedDead) - staged
		t.deadFlushed = t.deadFlushed[:0]
	}
	if d, ok := p.(Deleter); ok && entryPackOn && t.leafStore != nil && !t.retainDeadRows() &&
		flushedThrough%EntryPackSlots != 0 && t.nextSlot > flushedThrough {
		// The pack this flush went on with can hold only dead entries when
		// all it was given now died before the flush: no death of a flushed
		// slot tells of it.
		if _, err := t.dropDeadPack(d, flushedThrough); err != nil {
			return flushedThrough, bytesW, err
		}
	}
	now = time.Now()
	st.Dead, tPhase = now.Sub(tPhase), now
	// Twig metadata v2: root + leafRoot + activeBits. Skip twigs whose leaves
	// were EVICTED (nodes==nil, not pruned) ONLY when their meta is clean —
	// under the split commitment a deactivation flips bits WITHOUT rehydrating,
	// so an evicted twig's meta can go stale (metaDirty tracks this). Pruned
	// twigs still flush their meta.
	//
	// Two phases: choose the twigs (ascending id), then write their rows in
	// that order. Writing a twig's rows changes only its own metaDirty, never
	// another twig's eligibility, so this is the single loop it replaces:
	// the same rows in the same order, and on a Put error the same twigs
	// before it have had metaDirty cleared.
	sel := t.selectFlushTwigs(&st)
	now = time.Now()
	st.TwigWalk, tPhase = now.Sub(tPhase), now
	var leafTime time.Duration
	var blobs [][]byte
	if c != nil && t.leafStore != nil {
		blobs = c.leafBlobs(sel)
		leafTime = time.Since(now)
	}
	for i, id := range sel {
		tw := t.twigs[id]
		meta := make([]byte, 32+32+TwigSize/8)
		copy(meta[:32], tw.root[:])
		copy(meta[32:64], tw.leafRoot[:])
		copy(meta[64:], tw.bits[:])
		if err := p.Put(TwigTable, be8(uint64(id)), meta); err != nil {
			return flushedThrough, bytesW, err
		}
		bytesW += 8 + len(meta)
		twigRows++
		twigBytes += 8 + len(meta)
		tw.metaDirty = false
		// Persist the leaf blob (one-read rehydration) when a leaf store is in
		// use. Under the split commitment the blob holds every APPENDED slot's
		// entry hash — dead slots included, since the frozen leaf tree commits
		// them forever (sparse encoding still elides never-appended tail slots).
		// Skipped for evicted twigs (nodes==nil): their frozen blob is current.
		if t.leafStore != nil && tw.nodes != nil {
			tLeaf := time.Now()
			var blob []byte
			if blobs != nil {
				blob = blobs[i]
			} else {
				blob = encodeSparseLeaves(tw.nodes)
			}
			err := p.Put(LeavesTable, be8(uint64(id)), blob)
			leafTime += time.Since(tLeaf)
			if err != nil {
				return flushedThrough, bytesW, err
			}
			bytesW += 8 + len(blob)
			t.stagedBlobs = append(t.stagedBlobs, id)
			leafRows++
			leafBytes += 8 + len(blob)
		}
	}
	now = time.Now()
	st.TwigRows, st.Leaf, tPhase = now.Sub(tPhase)-leafTime, leafTime, now
	defer func() { st.Meta = time.Since(tPhase) }()
	if err := p.Put(MetaTable, []byte("root"), root[:]); err != nil {
		return flushedThrough, bytesW, err
	}
	bytesW += 32
	if err := p.Put(MetaTable, []byte("nextSlot"), be8(t.nextSlot)); err != nil {
		return flushedThrough, bytesW, err
	}
	bytesW += 8
	// Live key count, for sizing the in-RAM index on the next load. MetaTable's
	// comment has listed this key since the table was defined, but nothing ever
	// wrote it -- so the only figure a loader had was nextSlot, which counts
	// every slot ever appended and is larger than the live set by however much
	// the state has churned. Sizing a map from that asked for a table far
	// beyond memory and hung the node on startup.
	if err := p.Put(MetaTable, []byte("liveCount"), be8(uint64(t.idx.Len()))); err != nil {
		return flushedThrough, bytesW, err
	}
	bytesW += 8
	t.stagedFlushThrough, t.stagedFlushValid = t.nextSlot, true
	return t.nextSlot, bytesW, nil
}

// flushWritesTwig is FlushTo's per-twig rule: a twig gets a meta row when it
// is resident, pruned or has changed meta since its last row.
func flushWritesTwig(tw *twig) bool {
	return tw != nil && (tw.nodes != nil || tw.pruned || tw.metaDirty)
}

// selectFlushTwigs returns, ascending, the ids of the twigs FlushTo writes
// a meta row for. The slice is t.twigSel, reused across flushes.
//
// With N42_QMDB_FLUSH_TWIG_SET the ids come from the changed-twig set
// (twig_set.go) instead of a scan of the whole forest: after compaction
// the set holds, ascending, exactly the twigs the full scan selects.
func (t *Tree) selectFlushTwigs(st *FlushStats) []int {
	mode := FlushTwigSetMode()
	st.SetMode = mode
	use, rebuilt := t.useTwigSet(mode)
	st.SetRebuilt = rebuilt
	if !use {
		t.twigSel = t.scanFlushTwigs(t.twigSel[:0])
		st.TwigsVisited = len(t.twigs)
		return t.twigSel
	}
	st.TwigsVisited = t.compactTwigSet()
	if mode == TwigWalkCheck {
		full := t.scanFlushTwigs(nil)
		st.TwigsVisited += len(t.twigs)
		if !slices.Equal(full, t.tset.ids) {
			twigSetMismatch("FlushTo", full, t.tset.ids)
			t.rebuildTwigSet()
			t.twigSel = full
			return full
		}
	}
	t.twigSel = append(t.twigSel[:0], t.tset.ids...)
	return t.twigSel
}

// scanFlushTwigs appends to sel, ascending, every twig id flushWritesTwig
// selects: the full scan.
func (t *Tree) scanFlushTwigs(sel []int) []int {
	for id, tw := range t.twigs {
		if flushWritesTwig(tw) {
			sel = append(sel, id)
		}
	}
	return sel
}

// CommitFlush finalizes the last FlushTo after its surrounding transaction
// committed: the staged dead-row deletes are durable and can be forgotten.
func (t *Tree) CommitFlush() {
	t.stagedDead = t.stagedDead[:0]
	for _, id := range t.stagedBlobs {
		if id < len(t.twigs) && t.twigs[id] != nil {
			t.twigs[id].blobOnDisk = true
		}
	}
	t.stagedBlobs = t.stagedBlobs[:0]
	if t.stagedFlushValid {
		t.flushedThrough = t.stagedFlushThrough
		t.stagedFlushValid = false
	}
}

// AbortFlush undoes the last FlushTo's in-memory bookkeeping after its
// surrounding transaction rolled back: the dead-row deletes never reached disk,
// so re-queue them for the next flush. Call BEFORE any ApplyUndo peel — the
// peel prunes revived slots out of deadFlushed and must see the full list.
func (t *Tree) AbortFlush() {
	t.stagedFlushValid = false
	t.deadFlushed = append(t.deadFlushed, t.stagedDead...)
	t.stagedDead = t.stagedDead[:0]
	t.stagedBlobs = t.stagedBlobs[:0]
}

// LoadFrom rebuilds the in-memory forest from a previously-flushed positional
// layout: the entry log (slot -> keyHash||value) plus per-twig activeBits (which
// slots are live — the source of truth that distinguishes a deleted key's last
// entry from a live one). nextSlot comes from the meta table. Twig roots are
// recomputed rather than trusted, so the reconstructed root is self-consistent.
// A fresh (never-flushed) store leaves the tree empty.
//
// Memory-bounded reload: only twig leaves + the live-key index + nextSlot are
// materialized; the entry RECORDS are NOT retained (the resident window starts
// empty at entriesBase=nextSlot). Live values are served from the cold reader,
// which LoadFrom attaches to g itself — so Get/GetProof work immediately after a
// load without the caller holding the whole entry log in RAM.
func (t *Tree) LoadFrom(g Getter) error {
	// A persistent index (MDBX-backed) already holds the live key set across
	// restarts, so it must NOT be rescanned; only a fresh in-RAM index (Len()==0)
	// needs rebuilding from the entry log.
	trusted := uint64(0)
	if t.idx.Len() != 0 {
		trusted = ^uint64(0)
	}
	return t.loadFrom(g, trusted)
}

// LoadFromTrustedIndex reloads the forest trusting the CURRENT index for slots
// below trustedThrough — they must reflect THIS store's layout as of that
// cursor (a persistent computer whose candidate appends were peeled with
// ApplyUndo qualifies; a mid-run recovery reload does NOT: its index carries
// mutations of a rolled-back tx). Only [trustedThrough, nextSlot) is rescanned
// into the index, so sealed twigs below the boundary ride the O(meta) fast
// path — the difference between a multi-second full rescan and a sub-second
// reload for a per-build miner computer.
//
// An in-window DELETE appends nothing for the rescan to observe, so the index
// could retain a dead key; the post-load reconciliation (index population vs
// the live-bit population) catches that and returns ErrIndexReconcile — the
// caller falls back to a full rebuild.
//
// expectDelta is the live-bits-minus-index-size baseline measured after the
// last FULL rebuild: stores damaged by the historical deadFlushed-carryover
// bug carry "fossil" live bits whose entry rows are gone (they can never be
// indexed, by any scan), and the whole fleet shares them — the invariant that
// must hold across a trusted reload is that the delta DID NOT CHANGE, not
// that it is zero.
func (t *Tree) LoadFromTrustedIndex(g Getter, trustedThrough uint64, expectDelta int) error {
	if err := t.loadFrom(g, trustedThrough); err != nil {
		return err
	}
	if d := t.LiveBits() - t.idx.Len(); d != expectDelta {
		return fmt.Errorf("%w: live-bits-minus-index=%d, want %d (baseline)", ErrIndexReconcile, d, expectDelta)
	}
	return nil
}

// LiveBits returns the total live-bit population across all twigs — the
// number of slots the commitment considers live. It normally equals the index
// size; a persistent excess marks fossil slots whose entry rows were lost to
// the (fixed) deadFlushed carryover bug.
func (t *Tree) LiveBits() int {
	live := 0
	for _, tw := range t.twigs {
		if tw != nil {
			live += tw.live
		}
	}
	return live
}

// ErrIndexReconcile: after a trusted-index reload the index population did not
// match the live-bit population (an in-window delete or an untracked index
// mutation). The index cannot be trusted — rebuild it.
var ErrIndexReconcile = errors.New("qmdb: trusted-index reload reconciliation failed")

// resetForLoad drops every tree-owned value derived from a previous layout while
// preserving the caller-owned index and storage readers. LoadFrom may run on a
// reused speculative computer, so an empty store must replace the old tree just
// as decisively as a non-empty store does.
func (t *Tree) resetForLoad() {
	t.twigs = nil
	t.invalidateTwigSet() // twigs replaced wholesale: rebuilt by the next walk
	t.entries = nil
	t.winBuf = nil
	t.entriesBase = 0
	t.flushedThrough = 0
	t.stagedFlushThrough = 0
	t.stagedFlushValid = false
	t.evicted = 0
	t.nextSlot = 0
	t.root = nullHash
	t.rootDirty = true
	t.nDirtyTwigs = 0
	t.deadFlushed = nil
	t.stagedDead = nil
	t.stagedBlobs = nil
	t.flushedResident = 0
	// A reload replaces the in-memory tree wholesale, so any death stamps still
	// pending in the recorder describe the ABANDONED tree (e.g. a failed
	// execution's recordDeath that never reached FlushHistory). Flushing them
	// later would stamp still-live slots dead at a rolled-back block's height.
	// Discard them with the tree they belong to. (No-op in the healthy replay
	// path, where FlushHistory already drained stampDelta before the reload.)
	if t.hist != nil {
		t.hist.reset()
	}
	t.upper = nil
	t.upCap = 0
	t.upDirty = nil
	t.upRebuild = true
	t.rec = nil
	t.batchFolding = false
	t.batchTouched = nil
	t.foldScratch = t.foldScratch[:0]
	t.bitsTouched = nil
	t.leafJobs = nil
	t.arena = nil
}

func (t *Tree) loadFrom(g Getter, trustedThrough uint64) error {
	nsRaw, err := g.GetOne(MetaTable, []byte("nextSlot"))
	if err != nil {
		return err
	}
	// Serve live values from the persisted log even if nothing is loaded yet.
	if t.cold == nil {
		t.cold = ColdReaderFromGetter(g)
	}
	t.resetForLoad()
	if len(nsRaw) == 0 {
		t.Root()
		if n := t.idx.Len(); n != 0 {
			return fmt.Errorf("%w: empty store has %d indexed keys", ErrIndexReconcile, n)
		}
		return nil // nothing persisted yet
	}
	if len(nsRaw) != 8 {
		return fmt.Errorf("qmdb: invalid nextSlot metadata length %d", len(nsRaw))
	}
	if err := checkEntryForm(g); err != nil {
		return err
	}
	nextSlot := binary.BigEndian.Uint64(nsRaw)
	if nextSlot == 0 {
		t.Root()
		if n := t.idx.Len(); n != 0 {
			return fmt.Errorf("%w: zero-slot store has %d indexed keys", ErrIndexReconcile, n)
		}
		return nil
	}
	numTwigs := int((nextSlot + TwigSize - 1) / TwigSize)
	activeTwig := int((nextSlot - 1) / TwigSize) // twig holding the last live slot

	// Size the index from the persisted live count -- the number of keys the
	// load will actually put in it.
	//
	// NOT from nextSlot: that counts every slot ever appended, and on a
	// 13.3M-block chain it exceeds the live set by orders of magnitude. Sizing
	// a map from it asked for a table far beyond memory and hung the fleet on
	// startup, flat at 0.37 GB for minutes without producing a block. A store
	// written before liveCount was persisted has no value here, and grows from
	// empty exactly as before.
	wasPresized := false
	if lcRaw, lcErr := g.GetOne(MetaTable, []byte("liveCount")); lcErr == nil && len(lcRaw) == 8 {
		if lc := binary.BigEndian.Uint64(lcRaw); lc > 0 && lc <= nextSlot {
			t.idx, wasPresized = reserve(t.idx, int(lc))
		}
	}
	defer func() {
		// Whether the index earns the largest allocation in a loaded node:
		// live keys against the slots ever appended (how much of the log is
		// still reachable), and the hint's accuracy if it was applied.
		live := t.idx.Len()
		util := 0.0
		if nextSlot > 0 {
			util = 100 * float64(live) / float64(nextSlot)
		}
		h, m, pu, d := IndexStats()
		log.Info("qmdb index loaded",
			"liveKeys", live, "nextSlot", nextSlot, "livePctOfSlots", fmt.Sprintf("%.1f%%", util),
			"presized", wasPresized, "puts", pu, "deletes", d, "getHit", h, "getMiss", m,
			"overflow", IndexOverflow(t.idx))
		if col, unv := IndexOverflowReasons(t.idx); col >= 0 {
			log.Info("qmdb index overflow reasons", "collisions", col, "unverified", unv)
		}
	}()

	t.twigs = make([]*twig, numTwigs)

	// Build twig-by-twig and evict each sealed twig's leaves as soon as its root is
	// computed, so at most one twig's leaves (+ the active twig) are resident at a
	// time — the reload itself is memory-bounded, not O(history).
	// One node heap for every sealed twig in the forest: each frees its own
	// again right after recompute, so per-twig allocation was pure garbage.
	scratch := new([2 * TwigSize]Hash)
	for id := 0; id < numTwigs; id++ {
		if err := t.loadTwigFrom(g, id, nextSlot, trustedThrough, activeTwig, nil, scratch); err != nil {
			// Name the twig: two fleet starts (rounds 35g/35h) logged a short
			// index (2.2M and 6.2M of 8.5M keys) and never reached the next
			// line, and the next start of the same store loaded all 8.5M.
			return fmt.Errorf("qmdb: load twig %d of %d (nextSlot %d, active %d, indexed so far %d): %w",
				id, numTwigs, nextSlot, activeTwig, t.idx.Len(), err)
		}
	}
	// Entry records are not retained — start the resident window empty at the
	// append cursor. Future appends grow it; cold serves everything below.
	t.entries = nil
	t.winBuf = nil
	t.entriesBase = nextSlot
	t.flushedThrough = nextSlot
	t.evicted = nextSlot
	t.nextSlot = nextSlot
	t.flushedResident = 0
	// Drop pre-reload in-memory bookkeeping that refers to the abandoned tree
	// state. deadFlushed is the load-bearing one: a failed execution marks
	// flushed slots dead in RAM, its tx rolls back (rows survive on disk), and
	// a recovery reload lands here — carrying the stale list forward let the
	// NEXT FlushTo delete LIVE slots' rows (observed live: 7 ghost live-bits
	// with no entry row on every store of the fleet, the exact precondition of
	// the "undo record is poisoned" incident).
	t.rootDirty = true
	t.upRebuild = true // twig set replaced wholesale; rebuild the upper heap
	t.Root()           // materialize twig + world roots
	return nil
}

// loadTwigFrom (re)builds twig `id` from the persisted positional layout and
// installs it at t.twigs[id] (which must already be addressable).
//
// trustedThrough is the index-trust boundary (see LoadFromTrustedIndex) and
// activeTwig is the id of the twig holding the last appended slot: a twig lying
// fully below the boundary and below the active twig rides the O(meta) fast path
// (stored roots adopted, no per-slot entry scan, no node heap materialized).
//
// onScanned, when non-nil, is invoked for EVERY slot of this twig at or above
// trustedThrough, in ascending slot order, with the keyHash stored at that slot
// (ok=false when the row is gone — a slot that died after it was flushed has its
// row reclaimed). It is called BEFORE the slot's index mapping is installed, so a
// caller can observe which key each new slot overwrites. The incremental reload
// uses it to discover the pre-boundary slots the new appends killed; every other
// caller passes nil and pays nothing.
// scratch is a node heap the caller owns and reuses across twigs. Every twig
// below activeTwig frees its array again a few lines after recompute (sealed
// twigs keep only their roots), so allocating one per twig meant handing the
// collector 128 KiB per twig -- 4.7 GB over a 36k-twig forest, all of it dead
// on arrival. Only the active twig, which keeps its array, gets a fresh one.
// Pass nil to allocate per twig (tests, single-twig callers).
func (t *Tree) loadTwigFrom(g Getter, id int, nextSlot, trustedThrough uint64, activeTwig int,
	onScanned func(slot uint64, kh Hash, ok bool), scratch *[2 * TwigSize]Hash) error {
	// Start BARE: the fast path below never needs a node heap, and the slow path
	// recomputes every internal node from the leaves anyway.
	tw := newBareTwig()
	t.twigs[id] = tw
	meta, e := g.GetOne(TwigTable, be8(uint64(id)))
	if e != nil {
		return e
	}
	var storedRoot, storedLeafRoot Hash
	haveMeta := false
	switch {
	case len(meta) >= 32+32+TwigSize/8: // v2: root || leafRoot || bits
		copy(storedRoot[:], meta[:32])
		copy(storedLeafRoot[:], meta[32:64])
		copy(tw.bits[:], meta[64:64+TwigSize/8])
		haveMeta = true
	case len(meta) >= 32+TwigSize/8:
		return errPreSplitMeta // v1 (pre-split-commitment) DB: re-replay required
	}
	live := 0
	for _, b := range tw.bits {
		live += popcount8(b)
	}
	tw.live = live
	// Fast path: a sealed twig fully below the index-trust boundary keeps
	// its stored roots and skips the per-slot entry scan — O(numTwigs)
	// resume, O(1) RAM.
	twigEnd := uint64(id+1) * TwigSize
	if twigEnd <= trustedThrough && id < activeTwig && haveMeta {
		tw.leafRoot = storedLeafRoot
		tw.bitsRoot = hashBits(&tw.bits)
		tw.root = storedRoot
		tw.dirty = false
		tw.nodes = nil // sealed: no node storage resident
		if hashNode(tw.leafRoot, tw.bitsRoot) != tw.root {
			return errTwigMetaInconsistent
		}
		return nil
	}
	// Slow path: materialize the leaf tree. Prefer the persisted blob (it
	// carries dead slots' frozen leaves, whose entry rows may be deleted);
	// fall back to the entry log.
	// zero-fill = null leaves; recompute rebuilds the rest
	if scratch != nil && id < activeTwig {
		clear(scratch[:]) // reused buffer: the zero-fill is load-bearing
		tw.nodes = scratch
	} else {
		tw.nodes = new([2 * TwigSize]Hash)
	}
	hydrated := false
	if t.leafStore == nil {
		t.leafStore = LeafStoreFromGetter(g)
	}
	// The leaf store stays the authority on where leaves come from -- a caller
	// may have pointed it somewhere other than g. LeafStoreInto only changes
	// HOW the same bytes land: straight into the node heap instead of through
	// a TwigSize*32 temporary that is garbage as soon as it is copied out.
	if li, ok := t.leafStore.(LeafStoreInto); ok {
		hydrated = li.LeavesInto(id, tw.nodes)
	} else if blob, ok := t.leafStore.Leaves(id); ok && len(blob) == TwigSize*32 {
		for i := 0; i < TwigSize; i++ {
			copy(tw.nodes[TwigSize+i][:], blob[i*32:(i+1)*32])
		}
		hydrated = true
	}
	lo := uint64(id) * TwigSize
	rows := 0
	for local := 0; local < TwigSize; local++ {
		slot := lo + uint64(local)
		if slot >= nextSlot {
			break
		}
		needKey := slot >= trustedThrough && tw.bit(uint64(local))
		// A reporting caller needs the key of every post-boundary slot, DEAD
		// ones included: a slot that was appended and then overwritten in the
		// same window still killed its predecessor.
		report := onScanned != nil && slot >= trustedThrough
		if hydrated && !needKey && !report {
			continue
		}
		v, e := EntryRow(g, slot)
		if e != nil {
			return e
		}
		if len(v) < 32 {
			if report {
				onScanned(slot, Hash{}, false)
			}
			continue
		}
		rows++
		var kh Hash
		copy(kh[:], v[:32])
		if !hydrated {
			tw.nodes[TwigSize+local] = hashLeaf(kh, v[32:]) // bulk raw write
		}
		if report {
			onScanned(slot, kh, true) // BEFORE the index is repointed at this slot
		}
		if needKey {
			t.idx.Put(kh, slot)
		}
	}
	if !hydrated && rows == 0 && live == 0 && haveMeta && id < activeTwig {
		// A hollow twig: sealed, wholly dead, and with neither a leaf blob nor
		// a single entry row -- a twig imported from a portable whole-dead-twig
		// record (kind 3), which never had leaves on this node. Its meta is
		// the only record of it, so it is adopted as pruned, checked the same
		// way the fast path checks a sealed twig's meta.
		tw.nodes = nil
		tw.leafRoot = storedLeafRoot
		tw.bitsRoot = hashBits(&tw.bits)
		tw.root = storedRoot
		tw.dirty = false
		tw.pruned = true
		if hashNode(tw.leafRoot, tw.bitsRoot) != tw.root {
			return errTwigMetaInconsistent
		}
		return nil
	}
	tw.recompute() // one full rebuild from the bulk-written leaves
	tw.blobOnDisk = hydrated
	if haveMeta && tw.root != storedRoot {
		// Detach before returning: on the shared-scratch path this twig would
		// otherwise alias a buffer the next twig is about to overwrite.
		tw.nodes = nil
		return errTwigMetaInconsistent
	}
	if id < activeTwig {
		tw.nodes = nil // sealed: keep only the roots, free the array
	}
	return nil
}

// OnDiskBytes reports the persistent footprint without flushing: the entry log
// (immutable appends) plus twig metadata. This is the apples-to-apples analogue
// of a Merkle tree's node-store bytes.
func (t *Tree) OnDiskBytes() (entryBytes, twigBytes int) {
	// Resident window only; evicted slots live in the cold store (counted there).
	for i := range t.entries {
		e := t.entries[i]
		// pruned slots are freed; count only resident records.
		if e.keyHash == (Hash{}) && e.value == nil {
			continue
		}
		entryBytes += 8 + 32 + len(e.value)
	}
	resident := 0
	for _, tw := range t.twigs {
		if tw != nil && !tw.pruned {
			resident++
		}
	}
	twigBytes = resident * (8 + 32 + TwigSize/8)
	return entryBytes, twigBytes
}
