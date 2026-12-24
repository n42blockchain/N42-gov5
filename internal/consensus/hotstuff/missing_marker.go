// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A chain without a committed-head marker, profile 1 only. The known commits are compared
// with the marker, so a member that did commit, or joined from a snapshot, gets one at the
// start, before anything is signed: the highest verified block of two, the last commit of
// the record and the block it joined at. Each must be executed here and in the canonical
// row of its height. A chain at genesis needs none.

package hotstuff

import (
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// writeMissingMarker writes the marker of a chain that has none. A marker that is there and
// cannot be read is left alone. When the headers show the last commit and the block joined
// at on two chains, neither is taken (commitSources.noBase).
func (s *Service) writeMissingMarker() error {
	ce := s.consensusEngine()
	if ce == nil || s.db == nil || !ce.isProfile1() || !s.appliedMarkerPresent() {
		return nil
	}
	missing, joined := false, types.Hash{}
	if err := s.db.View(s.ctx, func(tx kv.Tx) error {
		raw, err := rawdb.ReadHotStuffCommittedHeadRaw(tx)
		if err != nil {
			return nil // reported where it is read
		}
		if missing = len(raw) == 0; missing {
			joined, err = joinedAt(tx)
		}
		return err
	}); err != nil {
		return err
	}
	if !missing {
		return nil
	}
	block, source := ce.baseOf(joined)
	if block == (types.Hash{}) {
		return nil
	}
	if _, applied := s.appliedOnRecovery(block, true); !applied {
		return nil
	}
	written := false
	if err := s.db.Update(s.ctx, func(tx kv.RwTx) error {
		n := rawdb.ReadHeaderNumber(tx, block)
		if n == nil {
			return nil
		}
		if row, err := rawdb.ReadCanonicalHash(tx, *n); err != nil || row != block {
			return err
		}
		written = true
		return rawdb.WriteHotStuffCommittedHead(tx, block)
	}); err != nil {
		return err
	}
	if written {
		log.Warn("hotstuff: the committed-head marker was missing, it is written", "block", block, "source", source)
	}
	return nil
}

// joinedAt is the block that a member from a snapshot joined at, zero for another member:
// the import checked its certificate. Its hash is the parent of the first block after it.
func joinedAt(tx kv.Tx) (types.Hash, error) {
	b, ok, err := rawdb.ReadSnapshotBounds(tx)
	if err != nil || !ok {
		return types.Hash{}, err
	}
	hdr := rawdb.ReadHeader(tx, b.NumberHash, b.Number)
	if hdr == nil {
		return types.Hash{}, nil
	}
	return hdr.ParentHash, nil
}

// baseOf is the higher one of the last commit of the record, once its certificate verifies
// here, and of joined, and which it is. The last commit is taken above joined only if the
// headers lead from it down to joined.
func (e *ConsensusEngine) baseOf(joined types.Hash) (block types.Hash, source string) {
	const byRecord, byJoin = "the last commit of the record", "the block joined at"
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ch.chain == nil {
		return types.Hash{}, ""
	}
	last := e.persistedCommitted.BlockHash
	if e.persistedCommitted.View == 0 || !e.verifiedCommitQC(&e.persistedCommitted) {
		return joined, byJoin
	}
	if joined == (types.Hash{}) {
		return last, byRecord
	}
	t := e.compareByHeaders(last, joined)
	switch {
	case t.beside():
		e.ch.src.noBase = "the last commit of the record is not on the chain of the block joined at\n" + t.String()
		log.Error("hotstuff: the committed-head marker is missing, and the last commit of the record and the block joined at are on two chains; no vote is given",
			"commit", last, "joinedAt", joined)
		return types.Hash{}, ""
	case t.missing == (types.Hash{}) && t.high == last:
		return last, byRecord
	}
	return joined, byJoin
}
