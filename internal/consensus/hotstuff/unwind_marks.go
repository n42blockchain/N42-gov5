// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Unwind notice (v1.4 item 1, AM35): when the execution side reverts applied
// blocks on a branch switch, their per-block import marks must go with them.
// A reverted block keeps its header and body in the store, but its state,
// receipts and applied marker are rolled back; a stale importedBlocks entry
// would let a later re-proposal of the same hash get its Round-1 vote and
// its CommitVote before the block is re-executed and durably rewritten.
//
// Profile 1 only. AM35 makes "durable local write before CommitVote" a MUST
// there, and the commit vote reads importedBlocks/notDurable as exactly that
// evidence. Outside profile 1 the commit vote certifies execution, not the
// voter's durability (the early executed notice already releases it before
// the write), so a stale mark costs nothing the profile accepts; leaving the
// marks alone there keeps the tuned non-profile-1 vote paths (the import
// fast path, deferred attestation, the build hint) unchanged.

package hotstuff

import (
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// DropUnwoundImports forgets the import marks (importedBlocks, notDurable)
// of blocks the execution side reverted, so a re-proposal of one waits for
// a new durable import before this node votes on it. The engine's committed
// block is never dropped: the unwind cannot revert it, so a notice naming it
// is a bug upstream and is logged and skipped. Returns how many marks were
// dropped. A no-op outside profile 1.
func (e *ConsensusEngine) DropUnwoundImports(hashes []types.Hash) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() || len(hashes) == 0 {
		return 0
	}
	committed := types.Hash{}
	if qc := e.roundState.LastCommittedQC(); qc != nil {
		committed = qc.BlockHash
	}
	drop := make(map[types.Hash]struct{}, len(hashes))
	for _, h := range hashes {
		if h == (types.Hash{}) {
			continue
		}
		if h == committed {
			log.Error("hotstuff: unwind notice names the committed block, import mark kept", "hash", h)
			continue
		}
		if h == e.appliedHead {
			e.appliedHead = types.Hash{} // MarkUnwoundTo names the new one
		}
		if e.importedBlocks[h] {
			drop[h] = struct{}{}
		}
		// Round-1 execution gate: the reverted execution no longer counts.
		e.forgetExecuted(h)
	}
	if len(drop) == 0 {
		return 0
	}
	kept := e.importedFIFO[:0]
	for _, h := range e.importedFIFO {
		if _, ok := drop[h]; !ok {
			kept = append(kept, h)
		}
	}
	e.importedFIFO = kept
	for h := range drop {
		delete(e.importedBlocks, h)
		delete(e.notDurable, h)
		// importedParents is kept: the block's parent does not change with
		// its execution, and the extends check still needs it.
	}
	log.Info("hotstuff: import marks dropped for unwound blocks", "dropped", len(drop), "notified", len(hashes))
	return len(drop)
}

// MarkUnwoundTo takes block h, on which the reverted blocks stood, as the
// applied head. It is durable, as every ancestor of a durable block is; its mark
// may have been evicted while it was not the head.
func (e *ConsensusEngine) MarkUnwoundTo(h, parent types.Hash) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.profile1() && h != (types.Hash{}) {
		e.rememberImported(h, parent)
		e.noteAppliedHead(h)
	}
}

// unwoundTo returns the block the reverted ones stood on, and its parent, from
// the headers in the store; zero when they do not tell.
func (s *Service) unwoundTo(hashes []types.Hash) (base, parent types.Hash) {
	if s.db == nil {
		return
	}
	reverted := make(map[types.Hash]bool, len(hashes))
	for _, h := range hashes {
		reverted[h] = true
	}
	_ = s.db.View(s.ctx, func(tx kv.Tx) error {
		for _, h := range hashes {
			hdr, err := rawdb.ReadHeaderByHash(tx, h)
			if err != nil || hdr == nil || reverted[hdr.ParentHash] {
				continue
			}
			if below, err := rawdb.ReadHeaderByHash(tx, hdr.ParentHash); err == nil && below != nil {
				base, parent = hdr.ParentHash, below.ParentHash
			}
			break
		}
		return nil
	})
	return base, parent
}

// NotifyBlocksUnwound is the blockchain's unwind hook: hashes are the applied
// blocks a branch switch reverted, reported after the unwind transaction
// committed. Profile 1 only (see the file comment). Blocks at or below the
// committed head on the canonical chain are skipped: the unwind refuses to
// revert them, so they cannot legitimately appear here. The engine marks go
// first, then the notify dedup, so a stale import notice racing this call is
// still deduplicated and the re-import's notice reaches the engine.
func (s *Service) NotifyBlocksUnwound(hashes []types.Hash) {
	if !s.durableCommitVote() || len(hashes) == 0 {
		return
	}
	hashes = s.dropCommittedFromUnwind(hashes)
	if len(hashes) == 0 {
		return
	}
	if ce := s.engine.Engine(); ce != nil {
		ce.DropUnwoundImports(hashes)
		ce.MarkUnwoundTo(s.unwoundTo(hashes))
	}
	s.forgetNotifiedImports(hashes)
}

// dropCommittedFromUnwind filters out hashes that sit on the committed
// chain: at or below the HotStuff committed head and canonical at their
// height (the blockchain's committed-block floor, re-checked here).
func (s *Service) dropCommittedFromUnwind(hashes []types.Hash) []types.Hash {
	if s.db == nil {
		return hashes
	}
	out := make([]types.Hash, 0, len(hashes))
	_ = s.db.View(s.ctx, func(tx kv.Tx) error {
		var committedNum uint64
		haveCommitted := false
		if ch := rawdb.ReadHotStuffCommittedHead(tx); ch != (types.Hash{}) {
			if hn := rawdb.ReadHeaderNumber(tx, ch); hn != nil {
				committedNum, haveCommitted = *hn, true
			}
		}
		for _, h := range hashes {
			if haveCommitted {
				if n := rawdb.ReadHeaderNumber(tx, h); n != nil && *n <= committedNum {
					if c, err := rawdb.ReadCanonicalHash(tx, *n); err == nil && c == h {
						log.Error("hotstuff: unwind notice names a committed block, ignored", "hash", h, "number", *n)
						continue
					}
				}
			}
			out = append(out, h)
		}
		return nil
	})
	return out
}

// forgetNotifiedImports removes hashes from the import-notice dedup set
// (notifiedImports, notifiedEarly and their FIFO), so the notice of a
// re-import reaches the engine again.
func (s *Service) forgetNotifiedImports(hashes []types.Hash) {
	drop := make(map[types.Hash]struct{}, len(hashes))
	for _, h := range hashes {
		drop[h] = struct{}{}
	}
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	kept := s.notifiedFIFO[:0]
	for _, h := range s.notifiedFIFO {
		if _, ok := drop[h]; !ok {
			kept = append(kept, h)
		}
	}
	s.notifiedFIFO = kept
	for h := range drop {
		delete(s.notifiedImports, h)
		delete(s.notifiedEarly, h)
	}
}
