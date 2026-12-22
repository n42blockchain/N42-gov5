// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Recovered pending commit (lag gate only, perf-only). handleOutput persists
// the new committed QC even when CommitToCanonical has to defer (the block is
// executed but its lagged write is not durable yet: "ahead of applied head").
// In-run, the import notification of that block retries the commit. A
// shutdown or crash in that window loses the retry: the service stops before
// the chain drains its last write, and pendingCommits lives only in memory.
// The node then restarts with a committed QC above its canonical head
// (persistedStateAhead). The restart treats its block as a pending commit
// again, once the QC verifies.

package hotstuff

import (
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// noteRecoveredCommit remembers the restart's committed QC block as a
// pending commit when the canonical chain has not reached it. The QC must
// verify in the commit domain: a persisted record alone never moves the
// canonical head. No-op without the lag gate.
func (s *Service) noteRecoveredCommit(state *ConsensusState, status persistedStateStatus) {
	if s.lagGate == nil || (status != persistedStateAhead && status != persistedStateBlockUnknown) {
		return
	}
	ce := s.engine.Engine()
	if ce == nil {
		return
	}
	qc := state.LastCommittedQC
	if err := ce.VerifyCommitQCWithResolvedSet(&qc); err != nil {
		log.Warn("hotstuff: persisted committed QC does not verify; its block is not kept as a pending commit",
			"hash", qc.BlockHash, "qcView", qc.View, "err", err)
		return
	}
	s.pendingMu.Lock()
	s.recoveredCommit, s.recoveredCommitView = qc.BlockHash, qc.View
	s.pendingMu.Unlock()
}

// retryRecoveredCommit canonicalizes the restart's pending commit when it
// is set and hash is zero (any) or names it. It stays set until
// CommitToCanonical succeeds or refuses it as conflicting: unlike an in-run
// pending commit, nothing else would ever retry it, and a body-only
// notification can arrive before the block is applied. A conflict is
// evidence of two commits at one height and halts the node like any other
// (safety_halt.go); canonical rows are not rewritten.
func (s *Service) retryRecoveredCommit(hash types.Hash) {
	s.pendingMu.Lock()
	rc, view := s.recoveredCommit, s.recoveredCommitView
	s.pendingMu.Unlock()
	if rc == (types.Hash{}) || (hash != (types.Hash{}) && hash != rc) || s.blockProducer == nil {
		return
	}
	err := s.blockProducer.CommitToCanonical(rc)
	switch {
	case s.handleCommitConflict(err, view, rc, "recovered-commit"):
	case err != nil:
		log.Debug("hotstuff: recovered committed QC block not canonical yet", "hash", rc, "err", err)
		return
	default:
		log.Info("hotstuff: recovered committed QC block is canonical", "hash", rc)
		s.recheckCommittedHeadWaits()
	}
	s.clearRecoveredCommit()
}

func (s *Service) clearRecoveredCommit() {
	s.pendingMu.Lock()
	s.recoveredCommit, s.recoveredCommitView = types.Hash{}, 0
	s.pendingMu.Unlock()
}

// FlushPendingCommits retries every deferred canonical commit once. The
// chain calls it at shutdown after its last lagged write is durable
// (SetLagDrainedHook): this service has stopped by then, and the write's
// import notification may never be delivered.
func (s *Service) FlushPendingCommits() {
	if s.blockProducer == nil {
		return
	}
	s.pendingMu.Lock()
	hashes := make([]types.Hash, 0, len(s.pendingCommits))
	for h := range s.pendingCommits {
		hashes = append(hashes, h)
	}
	s.pendingMu.Unlock()
	for _, h := range hashes {
		err := s.blockProducer.CommitToCanonical(h)
		if err != nil && !s.handleCommitConflict(err, 0, h, "shutdown-flush") {
			log.Debug("hotstuff: shutdown commit-to-canonical retry failed", "hash", h, "err", err)
			continue
		}
		s.pendingMu.Lock()
		delete(s.pendingCommits, h)
		s.pendingMu.Unlock()
		if err == nil {
			log.Info("hotstuff: deferred commit-to-canonical completed at shutdown", "hash", h)
		}
	}
	s.retryRecoveredCommit(types.Hash{})
}
