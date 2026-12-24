// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Conflicting commits fail closed (sync review S0e / C8, owner decision Q1).
//
// CommitToCanonicalWith returned early only when the canonical hash at the
// committed height already equalled the incoming one. Any other commit at or
// below the committed height -- or one descending from a different block at
// that height -- walked down rewriting canonical rows, truncated every row
// above, and moved HotStuffCommittedHead backwards: committed history was
// silently rewritten. Two commits at one height can only come from a safety
// failure upstream (round S131 saw honest nodes commit two blocks at one
// height), so the node must refuse, alert and stop, not follow.
//
// commitConflictsWithFloor checks the incoming target against the QC-backed
// committed head (the same HotStuffCommittedHead marker the committed-block
// unwind floor and the consensus vote floor read) BEFORE anything is
// written, and before the applied-lineage guard, which would otherwise turn
// a conflict into an endless retry. N42_SYNC_LEGACY_COMMIT_REWRITE=1
// restores the rewrite.

package internal

import (
	"context"
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/block"
	prometheus "github.com/n42blockchain/N42/common/metrics"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/synclegacy"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

var metricCommitConflict = prometheus.GetOrCreateCounter("chain_commit_conflict_total", false)

// commitConflictsWithFloor decides a commit of hash at number against the
// committed head. skip is true when the commit must not rewrite anything but
// is not a conflict (a late commit of a committed block whose canonical row does not
// name it). err is a *consensus.ConflictingCommitError on a conflict and wraps
// consensus.ErrCommitLinkUnknown while a header between the two is not here. The
// headers are read however many there are, about 3 us each.
func (bc *BlockChain) commitConflictsWithFloor(tx kv.Getter, hash, parent types.Hash, number uint64) (skip bool, err error) {
	if synclegacy.CommitRewrite.On() {
		return false, nil
	}
	raw, merr := rawdb.ReadHotStuffCommittedHeadRaw(tx)
	if merr != nil {
		// Not the same as no marker: the commit is not compared, so it waits and is tried again.
		return false, fmt.Errorf("%w: commit-to-canonical: read the committed head: %w", consensus.ErrInternal, merr)
	}
	floorHash := types.BytesToHash(raw)
	if floorHash == (types.Hash{}) {
		return false, nil // nothing committed by consensus yet, or a marker of zero bytes
	}
	if hash == floorHash {
		return false, nil
	}
	fn := rawdb.ReadHeaderNumber(tx, floorHash)
	if fn == nil {
		return false, fmt.Errorf("commit-to-canonical: no height of the committed head: %w", &consensus.MissingLinkError{Hash: floorHash})
	}
	floorNum := *fn
	conflict := func(height uint64, committed, incoming types.Hash) error {
		e := &consensus.ConflictingCommitError{
			Target: hash, TargetNumber: number,
			Height: height, Committed: committed, Incoming: incoming,
			CommittedHead: floorHash, CommittedHeadNumber: floorNum,
		}
		metricCommitConflict.Inc()
		line := log.Error
		if !bc.conflictLog.Due(hash) {
			line = log.Debug // the same commit is tried again and again
		}
		line("CONFLICTING COMMIT REFUSED: a commit does not extend the committed chain; "+
			"canonical rows are left untouched. This is evidence of a consensus safety failure.",
			"target", hash, "targetNumber", number, "height", height,
			"committed", committed, "incoming", incoming,
			"committedHead", floorHash, "committedHeadNumber", floorNum)
		return e
	}

	bound := func(h types.Hash, from, to uint64) error { return boundHeaders(tx, bc.strayHeaderOf, h, from, to) }

	switch {
	case number == floorNum:
		if herr := errors.Join(bound(hash, number, number), bound(floorHash, floorNum, number)); herr != nil {
			return false, herr
		}
		return false, conflict(number, floorHash, hash)

	case number < floorNum:
		// The headers from the committed head down decide. A canonical row can be left
		// from another chain: it may show that the block is committed, never that it
		// is not.
		row, rerr := rawdb.ReadCanonicalHash(tx, number)
		if rerr != nil {
			return false, rerr
		}
		var rowsTo types.Hash
		if row == hash {
			rowsTo = hash
		}
		anc, aerr := headerAncestorAt(bc.ctx, tx, nil, rowsTo, floorHash, floorNum, number)
		if aerr != nil {
			if row == hash && errors.Is(aerr, consensus.ErrCommitLinkUnknown) {
				return false, nil // late duplicate: the monotonicity guard handles it
			}
			return true, fmt.Errorf("commit-to-canonical: %d/%x is below the committed head %d and not compared with it; refusing to rewrite: %w",
				number, hash[:8], floorNum, aerr)
		}
		if anc != hash {
			if herr := errors.Join(bound(hash, number, number), bound(floorHash, floorNum, number)); herr != nil {
				return true, herr
			}
			return false, conflict(number, anc, hash)
		}
		if row == hash {
			return false, nil // late duplicate
		}
		log.Warn("commit-to-canonical: late commit of a committed block whose canonical row does not name it; not rewriting",
			"number", number, "hash", hash, "row", row, "committedHead", floorNum)
		return true, nil

	default: // number > floorNum: the target must descend from the committed head
		anc, aerr := headerAncestorAt(bc.ctx, tx, bc.strayHeaderOf, types.Hash{}, parent, number-1, floorNum)
		if aerr != nil {
			return false, fmt.Errorf("commit-to-canonical: block %d/%x is not compared with the committed head %d: %w",
				number, hash[:8], floorNum, aerr)
		}
		if anc != floorHash {
			if herr := errors.Join(bound(hash, number, floorNum), bound(floorHash, floorNum, floorNum)); herr != nil {
				return false, herr
			}
			return false, conflict(floorNum, floorHash, anc)
		}
		return false, nil
	}
}

// rowsLeadTo reports whether the canonical rows name block at at height n and low at
// height num, and the row after low is its child.
func rowsLeadTo(tx kv.Getter, at types.Hash, n uint64, low types.Hash, num uint64) bool {
	if row, err := rawdb.ReadCanonicalHash(tx, n); err != nil || row != at {
		return false
	}
	next, err := rawdb.ReadCanonicalHash(tx, num+1)
	if err != nil || next == (types.Hash{}) {
		return false
	}
	hdr := rawdb.ReadHeader(tx, next, num+1)
	return hdr != nil && hdr.ParentHash == low
}

// boundHeaders checks the headers of a walk that ended at another block, before that is
// called a conflict: each has the hash and the height it is stored under. The first
// one is checked also when the walk has no step. A header kept in memory had its hash
// computed when it was kept.
func boundHeaders(tx kv.Getter, stray func(types.Hash) (strayHeader, bool), hash types.Hash, number, target uint64) error {
	for n := number; ; n-- {
		hdr := rawdb.ReadHeader(tx, hash, n)
		switch {
		case hdr != nil && hdr.Number != nil && hdr.Number.IsUint64() && hdr.Number.Uint64() == n && block.CopyHeader(hdr).Hash() == hash:
			hash = hdr.ParentHash
		case hdr == nil:
			h, ok := stray(hash)
			if !ok || h.number != n {
				return &consensus.MissingLinkError{Number: n, Hash: hash}
			}
			hash = h.parent
		default:
			return &consensus.MissingLinkError{Number: n, Hash: hash}
		}
		if n <= target+1 {
			return nil
		}
	}
}

// maxStrayHeaders bounds the headers kept of blocks this node did not import.
const maxStrayHeaders = 4096

// noteStrayHeaders keeps the headers of blocks that were refused or wait for
// their parent. They are never stored, so without them the ancestry of a
// CommitQC on another branch could never be decided. A walk starts at a
// certified hash and follows parent hashes, so their origin does not matter.
func (bc *BlockChain) noteStrayHeaders(blocks ...block.IBlock) {
	if bc.strayHeaders == nil {
		return
	}
	for _, b := range blocks {
		if n := b.Number64(); n != nil {
			bc.strayHeaders.Add(b.Hash(), strayHeader{number: n.Uint64(), parent: b.ParentHash()})
		}
	}
}

// strayHeader is the part of such a header the walk needs. A flood of
// parentless blocks costs little memory; it can push out older entries, and
// then a conflict stays undecided (alarmed) until the blocks come again.
type strayHeader struct {
	number uint64
	parent types.Hash
}

func (bc *BlockChain) strayHeaderOf(hash types.Hash) (strayHeader, bool) {
	if bc.strayHeaders == nil {
		return strayHeader{}, false
	}
	return bc.strayHeaders.Get(hash)
}

// CommitLineage places a block named by a verified CommitQC without changing
// anything: onChain when it is on the committed chain, a
// *consensus.ConflictingCommitError when it does not extend it, neither while
// its ancestry is not known here or it is not committed here yet.
func (bc *BlockChain) CommitLineage(hash types.Hash) (onChain bool, err error) {
	err = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		hdr, known := bc.strayHeaderOf(hash)
		if n := rawdb.ReadHeaderNumber(tx, hash); n != nil {
			if h := rawdb.ReadHeader(tx, hash, *n); h != nil {
				hdr, known = strayHeader{number: *n, parent: h.ParentHash}, true
			}
		}
		if !known {
			return nil
		}
		num := hdr.number
		shown, cerr := bc.commitConflictsWithFloor(tx, hash, hdr.parent, num)
		if cerr != nil {
			var ce *consensus.ConflictingCommitError
			if errors.As(cerr, &ce) {
				return cerr
			}
			return nil // a header or the canonical row is missing: not known
		}
		floor := rawdb.ReadHotStuffCommittedHead(tx)
		if hash == floor || shown {
			onChain = true // the committed head itself or, by the headers, below it, whatever the canonical row says
			return nil
		}
		if fn := rawdb.ReadHeaderNumber(tx, floor); fn == nil || num > *fn {
			return nil
		}
		c, rerr := rawdb.ReadCanonicalHash(tx, num)
		onChain = rerr == nil && c == hash
		return rerr
	})
	return onChain, err
}

// headerAncestorAt walks stored headers, and those stray returns when it is
// set, from (hash, number) down to height target and returns the hash there. The
// error is a *consensus.MissingLinkError, or the context's. With rowsTo the canonical rows may
// end a long walk early at that block (rowsLeadTo).
func headerAncestorAt(ctx context.Context, tx kv.Getter, stray func(types.Hash) (strayHeader, bool), rowsTo, hash types.Hash, number, target uint64) (types.Hash, error) {
	if target > number {
		return types.Hash{}, fmt.Errorf("height %d is above %d", target, number)
	}
	cur := hash
	for n := number; n > target; n-- {
		if rowsTo != (types.Hash{}) && (number-n)%256 == 16 && rowsLeadTo(tx, cur, n, rowsTo, target) {
			return rowsTo, nil
		}
		if n%1024 == 0 && ctx.Err() != nil {
			return types.Hash{}, ctx.Err()
		}
		if hdr := rawdb.ReadHeader(tx, cur, n); hdr != nil {
			cur = hdr.ParentHash
			continue
		}
		if stray == nil {
			return types.Hash{}, &consensus.MissingLinkError{Number: n, Hash: cur}
		}
		h, ok := stray(cur)
		if !ok || h.number != n {
			return types.Hash{}, &consensus.MissingLinkError{Number: n, Hash: cur}
		}
		cur = h.parent
	}
	return cur, nil
}
