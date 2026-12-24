// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Safety halt on a conflicting commit (sync review S0e / C8, owner decision
// Q1).
//
// The chain refuses a CommitQC whose target does not extend the committed
// chain (internal/commit_conflict.go returns a
// *consensus.ConflictingCommitError and writes nothing). Such a QC can only
// exist after a safety failure: either more than f validators equivocated or
// this node's committed chain is wrong. Following either chain is unsafe, so
// the service logs both sides, raises hotstuff_conflicting_commit_total and
// hotstuff_safety_halted, and stops participating on this chain: no block
// production, no outbound consensus message (votes, proposals, timeouts), and
// no answer to a view report request, since another member would take its
// vote floor from it (serveViewReport). It still answers requests for
// certificates: each proves itself and counts toward no floor. Inbound
// processing continues so the evidence stays observable.
// The halt is durable (safety_halt_file.go): a restart starts halted while the
// file is there, and on profile 1 while the evidence is in a store
// (fork_evidence.go). The owner decides which chain is correct.
//
// This complements the committed-floor vote rule on the performance line
// (committed_floor.go there), which refuses to VOTE for a block that does
// not extend the committed head: that rule prevents this node from helping
// form a conflicting QC, this halt handles one that formed anyway.

package hotstuff

import (
	"errors"
	"fmt"

	prometheus "github.com/n42blockchain/N42/common/metrics"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/log"
)

var (
	metricConflictingCommit = prometheus.GetOrCreateCounter("hotstuff_conflicting_commit_total", false)
	metricSafetyHalted      = prometheus.GetOrCreateCounter("hotstuff_safety_halted", true)
)

// handleCommitConflict reports whether err is a conflicting commit and, if
// so, halts this node's participation. qcView and qcHash describe the
// incoming CommitQC; source names the commit path.
func (s *Service) handleCommitConflict(err error, qcView ViewNumber, qcHash types.Hash, source string) bool {
	var ce *consensus.ConflictingCommitError
	if err == nil || !errors.As(err, &ce) {
		return false
	}
	s.haltRecording.Add(1)
	defer s.haltRecording.Add(-1)
	var lastView ViewNumber
	var lastHash types.Hash
	if s.engine != nil {
		if e := s.engine.Engine(); e != nil {
			last := e.LastCommittedQC()
			lastView, lastHash = last.View, last.BlockHash
		}
	}
	if e := s.consensusEngine(); e != nil && source != commitAgainstLockSource {
		e.refuseCommit(qcHash)
	}
	metricConflictingCommit.Inc()
	first := s.haltInMemory()
	if first {
		evidence := fmt.Sprintf("source: %s\nincoming QC: view %d block %s\nincoming target number: %d\n"+
			"conflict height: %d\ncommitted hash at height: %s\nincoming hash at height: %s\n"+
			"local committed QC: view %d block %s\ncommitted head: %d %s",
			source, uint64(qcView), qcHash.Hex(), ce.TargetNumber, ce.Height, ce.Committed.Hex(), ce.Incoming.Hex(),
			uint64(lastView), lastHash.Hex(), ce.CommittedHeadNumber, ce.CommittedHead.Hex())
		in := namedCert{qcHash, qcView}
		if e := s.consensusEngine(); e != nil && source == commitAgainstLockSource {
			in.view = e.LockedQC().View // qcView is the present one there
		}
		s.haltOnConflict(ce, evidence, in)
	}
	log.Error("hotstuff: CONFLICTING COMMIT -- halting block production and voting on this chain. "+
		"A verified CommitQC names a block that does not extend this node's committed chain; "+
		"canonical rows were NOT rewritten. "+SafetyHaltAction,
		"source", source,
		"incomingQCView", uint64(qcView), "incomingQCBlock", qcHash, "incomingTargetNumber", ce.TargetNumber,
		"conflictHeight", ce.Height, "committedHashAtHeight", ce.Committed, "incomingHashAtHeight", ce.Incoming,
		"localCommittedQCView", uint64(lastView), "localCommittedQCBlock", lastHash,
		"committedHead", ce.CommittedHead, "committedHeadNumber", ce.CommittedHeadNumber,
		"firstHalt", first)
	return true
}

// haltOnConflict writes the halt for an incoming certificate that the chain refused. The other
// one is that of the committed head, or of the block at the height of the conflict. A caller may
// be inside a write transaction, so a halt with evidence for the stores is written later.
func (s *Service) haltOnConflict(ce *consensus.ConflictingCommitError, evidence string, incoming namedCert) {
	links := ""
	var certs []QuorumCertificate
	if e := s.consensusEngine(); e != nil {
		e.mu.Lock()
		named := []namedCert{incoming, {hash: ce.CommittedHead}}
		for _, own := range []types.Hash{ce.CommittedHead, ce.Committed} {
			n := []namedCert{incoming, {hash: own}}
			if c := e.forkCertificates(n, nil); len(c) > len(certs) {
				certs, named = c, n
			}
		}
		e.ch.fork.evidence, e.ch.fork.named, e.ch.fork.certs = evidence, named, certs
		links = e.certificateLines(named, certs) + e.haltLinks()
		e.mu.Unlock()
	}
	r := s.newHalt(true, s.engine.DataDir(), evidence, links, certs, s.forkStores())
	s.writeHalt(r, r.raw == nil)
}

// isCommitConflict reports whether err is the chain's refusal of a conflicting commit.
func isCommitConflict(err error) bool {
	var ce *consensus.ConflictingCommitError
	return errors.As(err, &ce)
}

// SafetyHalted reports whether a conflicting commit halted this node.
func (s *Service) SafetyHalted() bool { return s.safetyHalted.Load() }

// haltDropsOutput reports whether output must be dropped because the node is
// halted: every outbound consensus message, and speculative builds.
func (s *Service) haltDropsOutput(output EngineOutput) bool {
	// What was signed before the disk ran low and still waits is not sent.
	if s.engine != nil && s.engine.DiskSpaceLatched() {
		switch output.Type {
		case OutputBroadcast, OutputSendToValidator, OutputSpeculativeBuild, OutputRebuild:
			return true
		}
	}
	if !s.safetyHalted.Load() && !s.restoreHalted.Load() {
		return false
	}
	switch output.Type {
	case OutputBroadcast, OutputSendToValidator, OutputSpeculativeBuild, OutputRebuild, OutputLockMoved:
		return true
	}
	return false
}
