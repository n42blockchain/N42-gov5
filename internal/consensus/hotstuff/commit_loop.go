// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import "github.com/n42blockchain/N42/log"

// Commit loop.
//
// The output loop is serial: a committed block's canonicalization and state
// persist (handleBlockCommitted) ran inline, and the view change the engine
// emits right after the CommitQC waited behind it -- so a leader's build
// trigger for the next view waited for CommitToCanonical, which takes the
// chain database's single writer and queues behind the lag writer's block
// write. On the S99 leader at 163k-tx blocks that gap (CommitQC to "view
// changed") averaged 18 ms (p90 53 ms, up to 82 ms) of the propose span.
//
// Under the lag gate (deferred depth k > 1) the leader builds without the
// canonical head -- the gate asks only that this node executed block N-k --
// so the commit is handed to a loop of its own and the output loop goes on
// to the view change. Commits keep their order (one loop, FIFO). A commit
// that carries a pending reconfiguration is still waited for, so the
// reconfiguration is marked committed before the next output, as before.
// Without the lag gate everything runs inline as before.
//
// The committed-head vote rule reads the marker CommitToCanonical writes, so
// a vote cast before the queued commit lands is checked against an older
// committed head (an ancestor of it); the safety halt on a conflicting commit
// likewise starts when the queue reaches it. The lock and the engine's own
// committed QC are not affected: they moved before the output was emitted.

// commitQueueLen bounds the commit loop's queue; a full queue makes the
// output loop wait (the inline behaviour), never drops a commit.
const commitQueueLen = 256

type commitJob struct {
	output EngineOutput
	done   chan struct{} // closed when handled; nil when nobody waits
}

// commitAsync reports whether committed blocks go to the commit loop.
func (s *Service) commitAsync() bool {
	return s.lagGate != nil && s.commitCh != nil
}

// enqueueCommit hands output to the commit loop, waiting for it when a
// reconfiguration is pending.
func (s *Service) enqueueCommit(output EngineOutput) {
	job := commitJob{output: output}
	if ce := s.engine.Engine(); ce != nil {
		if rm := ce.ReconfigManager(); rm != nil && rm.HasPendingChanges() {
			job.done = make(chan struct{})
		}
	}
	select {
	case s.commitCh <- job:
	case <-s.ctx.Done():
		return
	}
	if job.done != nil {
		select {
		case <-job.done:
		case <-s.ctx.Done():
		}
	}
}

// commitLoop handles committed blocks in order.
func (s *Service) commitLoop() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			s.deferQueuedCommits()
			return
		case job := <-s.commitCh:
			s.handleBlockCommitted(job.output)
			if job.done != nil {
				close(job.done)
			}
		}
	}
}

// deferQueuedCommits hands the commits still queued at shutdown to the
// pending set, which the chain's drained hook finishes (FlushPendingCommits).
func (s *Service) deferQueuedCommits() {
	n := 0
	for {
		select {
		case job := <-s.commitCh:
			s.addPendingCommit(job.output.Hash)
			n++
		default:
			if n > 0 {
				log.Info("hotstuff: commit loop stopping, queued commits left to the shutdown flush", "queued", n)
			}
			return
		}
	}
}

func (s *Service) setLastPersistedView(v ViewNumber) {
	s.persistViewMu.Lock()
	s.lastPersistedView = v
	s.persistViewMu.Unlock()
}

func (s *Service) getLastPersistedView() ViewNumber {
	s.persistViewMu.Lock()
	defer s.persistViewMu.Unlock()
	return s.lastPersistedView
}
