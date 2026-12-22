// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// Leader gate of deferred execution depth k > 1 (P2a, perf-only). The node
// attaches it only for frame blocks under N42_DEFERRED_DEPTH > 1; without it
// every path below is main's. It decides when a leader may build, never what
// a node may vote for.

// SetLagGate attaches the leader gate of deferred depth k > 1 (P2a):
// ready once this node executed the block a child of parent must report;
// waitFor names that block. It replaces the committed-parent and
// applied-parent gates, which a leader building without execution does not
// need. Ignored on profile 1. Call before Start.
func (s *Service) SetLagGate(fn func(parent types.Hash) (ready bool, waitFor types.Hash, err error)) {
	if s.perfHookRefused("lag gate") {
		return
	}
	s.lagGate = fn
}

// SetAvailabilityProbe attaches the chain's available-block lookup (P2a): a
// block this node holds but has not executed yet is neither fetched again
// on a proposal nor reported as committed-but-unexecuted. Ignored on
// profile 1. Call before Start.
func (s *Service) SetAvailabilityProbe(fn func(types.Hash) bool) {
	if s.perfHookRefused("availability probe") {
		return
	}
	s.availableProbe = fn
}

// perfHookRefused reports, and logs, a perf-only hook attached on profile 1.
// The node refuses the switches behind the hooks at start already
// (params.CheckPerfOnlyEnv); this holds for a caller that bypasses it.
func (s *Service) perfHookRefused(hook string) bool {
	if s.engine == nil || !s.engine.chainConfig.IsProfile1() {
		return false
	}
	log.Error("hotstuff: perf-only hook ignored on a profile-1 chain", "hook", hook)
	return true
}

func (s *Service) availableHere(hash types.Hash) bool {
	return s.availableProbe != nil && hash != (types.Hash{}) && s.availableProbe(hash)
}

// lagGateTrigger is triggerBlockProduction's tail under the lag gate: the
// leader builds without executing, so the parent need not be applied; it
// needs this node's result of the block k-1 above the parent (N-k for
// height N), which its header carries. A view whose result is not there yet
// is parked on that block.
func (s *Service) lagGateTrigger(view ViewNumber, parentHash types.Hash, logGates func(string)) {
	// The lag gate resumes a parked view through deferProductionUntil, never
	// through the import-driven retry: the retry request stays "current"
	// (same view, same lock) from the seal until the QC, so the leader's own
	// applied block would rebuild the same parent -- a same-height sibling
	// per proposal (r60a, bench run 21).
	s.pendingProduction = nil
	ready, waitFor, err := s.lagGate(parentHash)
	if err == nil && !ready {
		logGates("lag-wait")
		log.Info("hotstuff: leader waits for its lagged execution", "view", uint64(view),
			"parent", parentHash.Hex()[:12], "waitFor", waitFor.Hex()[:12])
		if waitFor == parentHash && parentHash != (types.Hash{}) && s.blockFetcher != nil && !s.availableHere(parentHash) {
			s.blockFetcher.FetchBlockByHash(parentHash)
		}
		s.deferProductionUntil(view, parentHash, waitFor)
		return
	}
	logGates("trigger")
	s.handToProducer(view, parentHash)
}

// deferProductionUntil parks a leader view until waitFor is imported (or,
// for a parent this node does not hold yet, checked); the view then re-runs
// the gate. As deferProduction, a second probe after registering closes the
// window where the import landed in between.
func (s *Service) deferProductionUntil(view ViewNumber, parentHash, waitFor types.Hash) {
	s.pendingMu.Lock()
	s.deferredProduce.view, s.deferredProduce.parent, s.deferredProduce.waitFor = view, parentHash, waitFor
	s.deferredProduce.lagParked = true
	s.pendingMu.Unlock()
	if s.lagGate == nil {
		return
	}
	if ready, _, err := s.lagGate(parentHash); err == nil && ready {
		s.pendingMu.Lock()
		raced := s.deferredProduce.lagParked && s.deferredProduce.parent == parentHash && s.deferredProduce.view == view
		if raced {
			s.deferredProduce.parent, s.deferredProduce.waitFor, s.deferredProduce.lagParked = types.Hash{}, types.Hash{}, false
		}
		s.pendingMu.Unlock()
		if raced {
			go s.triggerBlockProduction(view, parentHash)
		}
	}
}

// resumeDeferredProduction re-runs a parked leader view when hash is what
// it waits for (its parent, or under the lag gate the block it must have
// executed), if this node still leads that view.
func (s *Service) resumeDeferredProduction(hash types.Hash, why string) {
	if hash == (types.Hash{}) {
		return
	}
	s.pendingMu.Lock()
	// A lag-parked view may extend the zero parent (no LockedQC block yet:
	// the canonical head), so it is matched on its own flag.
	match := s.deferredProduce.parent == hash || (s.deferredProduce.lagParked && s.deferredProduce.waitFor == hash)
	view, parent := s.deferredProduce.view, s.deferredProduce.parent
	if match {
		s.deferredProduce.parent, s.deferredProduce.waitFor, s.deferredProduce.lagParked = types.Hash{}, types.Hash{}, false
	}
	s.pendingMu.Unlock()
	if !match || s.engine == nil {
		return
	}
	if eng := s.engine.Engine(); eng != nil && eng.IsCurrentLeader() && eng.CurrentView() == view {
		log.Info("hotstuff: deferred production resumed", "view", uint64(view), "parent", parent.Hex()[:12], "after", why, "hash", hash.Hex()[:12])
		go s.triggerBlockProduction(view, parent)
	}
}

// NotifyLagResultReady: hash's executed result is known on this node (its
// write may still be in flight, P12 N42_LAG_GATE_APPLIED). A leader view the
// lag gate parked on it re-runs the gate now instead of at durability.
func (s *Service) NotifyLagResultReady(hash types.Hash) {
	s.resumeDeferredProduction(hash, "applied")
}

// observeCommitted checks that a committed block executes here, notes it as
// a sync anchor, and asks for a catch-up when it does not execute.
func (s *Service) observeCommitted(hash types.Hash) {
	if catchUpSkipAppliedOn && !s.availableHere(hash) && s.blockArriving(hash) {
		// Still in its availability check here (commit_arriving.go).
		s.deferCommittedObservation(hash)
		return
	}
	s.observeCommittedNow(hash)
}

// observeCommittedNow is observeCommitted's check, reporting whether the
// block is held or applied here.
func (s *Service) observeCommittedNow(hash types.Hash) bool {
	available := s.availableHere(hash)
	applied, number := true, uint64(0)
	if available {
		// P2a: committed on availability; its execution runs behind in the
		// lag executor, which retries the canonical commit on import.
		_, _, number = s.blockExecutionStatus(hash)
	} else {
		applied, _, number = s.observeCommittedExecution(hash, true)
	}
	updateMetricsCommittedNumber(number)
	// The committed hash is an anchor for the sync importer (S1): a
	// held, unexecuted catch-up tail below it may now be executed.
	if a, ok := s.blockFetcher.(interface{ NoteCommitAnchor(types.Hash, uint64) }); ok {
		a.NoteCommitAnchor(hash, number)
	}
	if !applied {
		s.requestCommittedCatchUp(hash, number)
	}
	return applied
}
