// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A profile 1 member without a source of the committed head asks its peers for a
// CommitQC (commit_qc/1): at once at the start, and again while it waits. Every
// reply is verified like a Decide's CommitQC and taken like one; it ends the wait
// under the conditions of endsWait (commit_sources.go).
//
// The same goes for a member that misses the block of its lock or of its entry
// certificate at the start. A verified commit below that block may be on no record
// of its own, and votes go by the lock meanwhile. The headers up to that block carry
// the commit, so the block is fetched, and the peers are asked too. A header missing
// below the marker is fetched as well (waiting_commits.go), and so is the block of the
// highest verified commit. At or below the marker only the header is taken
// (header_links.go). A member that no certificate tells the view of its marker asks for one
// too while a commit waits for that (marker_view.go).

package hotstuff

import (
	"context"
	"slices"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

var (
	// commitAskInterval is the time between two rounds, commitAskTimeout bounds one.
	commitAskInterval = 2 * time.Second
	commitAskTimeout  = 10 * time.Second
)

// commitAsk is what the waiting member needs from the sync layer.
type commitAsk struct {
	source    TipCommitQCSource
	catchUpTo func(hash types.Hash, number uint64)
	fetch     func(hash types.Hash)
	// missing: the lock's blocks that were not here at the start and are not yet.
	missing []types.Hash
}

// SetCommitQCSource installs the request for the peers' commit certificates, the
// catch-up to a committed block and the fetch of one block. Call before Start.
func (s *Service) SetCommitQCSource(source TipCommitQCSource, catchUpTo func(hash types.Hash, number uint64), fetch func(hash types.Hash)) {
	s.commitAsk = commitAsk{source: source, catchUpTo: catchUpTo, fetch: fetch}
}

// startCommitAsk starts the loop on profile 1.
func (s *Service) startCommitAsk() {
	if ce := s.consensusEngine(); ce == nil || !ce.isProfile1() || s.commitAsk.source == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		t := time.NewTicker(commitAskInterval)
		defer t.Stop()
		for {
			s.askForCommit()
			select {
			case <-s.ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

// askForCommit makes one round if the member waits or misses its lock's block.
func (s *Service) askForCommit() {
	if s.SafetyHalted() {
		return
	}
	ce := s.consensusEngine()
	waits, need, conflict := ce.WaitsForCommit()
	if s.commitConflictFound(conflict) {
		return
	}
	held := ce.holdsWithoutView()
	ce.compareLateCommits()
	s.commitAsk.missing = slices.DeleteFunc(s.commitAsk.missing, func(h types.Hash) bool { return !ce.lockMissing(h) })
	for _, h := range s.commitAsk.missing {
		if !slices.Contains(need, h) {
			need = append(need, h)
		}
	}
	if h, ok := ce.nextUnplacedCommit(); ok && !slices.Contains(need, h) {
		need = append(need, h) // one in each round
	}
	for _, h := range need {
		if s.commitAsk.fetch != nil {
			s.commitAsk.fetch(h)
		}
	}
	if !waits && len(s.commitAsk.missing) == 0 && !ce.asksForMarkerView() {
		if held && !ce.holdsWithoutView() {
			s.recheckCommittedHeadWaits()
		}
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, commitAskTimeout)
	defer cancel()
	for _, r := range s.commitAsk.source(ctx) {
		// The height first, so that the catch-up asks for a range.
		if err := ce.CheckCommitQC(r.QC); err != nil {
			log.Warn("hotstuff: a peer's CommitQC is not taken", "peer", r.Peer, "err", err)
			continue
		}
		if s.commitAsk.catchUpTo != nil && r.Number > 0 {
			s.commitAsk.catchUpTo(r.QC.BlockHash, r.Number)
		}
		if err := ce.TakeCommitQC(r.QC, "peer-commit-qc"); err != nil {
			log.Warn("hotstuff: a peer's CommitQC is not taken", "peer", r.Peer, "err", err)
		}
	}
	waits, _, conflict = ce.WaitsForCommit()
	if !s.commitConflictFound(conflict) && !waits {
		s.recheckCommittedHeadWaits()
	}
}

const commitAgainstLockSource = "commit against the lock"

func (s *Service) commitConflictFound(err error) bool {
	if err == nil {
		return false
	}
	ce := s.consensusEngine()
	return s.handleCommitConflict(err, ce.CurrentView(), ce.LockedQC().BlockHash, commitAgainstLockSource)
}
