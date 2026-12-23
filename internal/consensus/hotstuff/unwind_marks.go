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
// a new durable import before this node votes on it. That goes for the last
// committed block too: a branch switch never reverts it, but a realign to an
// older tree can, and then its state is as gone as any other's. Returns how
// many marks were dropped. A no-op outside profile 1.
func (e *ConsensusEngine) DropUnwoundImports(hashes []types.Hash) int {
	return e.TakeUnwind(hashes, appliedMark{})
}

// TakeUnwind is DropUnwoundImports for an unwind that ended on block base:
// base is the applied head now, whatever the head was before. It is durable, as
// every ancestor of a durable block is, and gets its mark back, which may have
// been evicted while it was not the head. Both in one step: a notice in between
// would take a reverted block for the head. A zero base is not known.
func (e *ConsensusEngine) TakeUnwind(hashes []types.Hash, base appliedMark) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() || len(hashes) == 0 && base.hash == (types.Hash{}) {
		return 0
	}
	if base.hash != (types.Hash{}) {
		defer func() { // after the reverted marks are gone
			e.rememberImported(base.hash, base.parent)
			e.appliedHead = base
		}()
	}
	// Also when hashes does not name it: a list cut short by a missing header
	// must not leave a head above the real one, which no later reading passes.
	e.appliedHead = appliedMark{}
	e.unwinds++ // durable notices probed before this are refused (import_notice.go)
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
			log.Warn("hotstuff: the committed block was unwound, it counts again once re-imported", "hash", h)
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

// unwoundTo returns the block the reverted ones stood on, from the headers in
// the store; zero when they do not tell.
func (s *Service) unwoundTo(hashes []types.Hash) (base appliedMark) {
	if s.db == nil {
		return base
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
				base = appliedMark{number: below.Number.Uint64(), hash: hdr.ParentHash, parent: below.ParentHash}
			}
			break
		}
		return nil
	})
	return base
}

// NotifyBlocksUnwound is the blockchain's unwind hook: hashes are the applied
// blocks a branch switch or a realign to the tree reverted, reported after the
// unwind transaction committed. Profile 1 only (see the file comment). All of
// them are taken, committed ones included: the caller names what it reverted,
// and a mark that outlives its state would release a vote. The engine marks go
// first, then the notify dedup, so a stale import notice racing this call is
// still deduplicated and the re-import's notice reaches the engine.
func (s *Service) NotifyBlocksUnwound(hashes []types.Hash) {
	if !s.durableCommitVote() || len(hashes) == 0 {
		return
	}
	base := s.unwoundTo(hashes)
	if ce := s.engine.Engine(); ce != nil {
		ce.TakeUnwind(hashes, base)
	}
	s.forgetNotifiedImports(hashes)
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
