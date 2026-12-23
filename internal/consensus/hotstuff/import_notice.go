// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Durable import notices against an unwind (AM35, profile 1).
//
// A durable notice is sent after an applied probe (or after the write
// itself, for the leader's own block), without the lock the unwind runs
// under. An unwind that comes between the probe and the engine drops the
// block's marks first and the notice then sets them again: the reverted
// block would count as durable, and a CommitVote could be cast on it.
//
// The engine therefore counts unwind notices. The sender reads the count
// before its probe and sends it along; the engine refuses the event when the
// count has moved, and the sender probes again.
//
// An unwind that has committed but not yet reported is not seen: a notice (or
// a PrepareQC) in that moment is taken as if it had come just before the
// unwind, a held CommitVote included, and the report then drops the mark. Such
// a vote is worth what any vote before an unwind is: the block has a PrepareQC,
// the lock on it is raised and written with the vote before the vote is signed
// (journalCommitVote in processPrepareQC and, for the leader, in
// tryFormPrepareQC and castLeaderSelfCommitVote), and header, body and
// transactions stay in the store by hash.

package hotstuff

import (
	"errors"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// errUnwoundSinceProbe refuses an EventBlockImported whose applied probe is
// older than the last unwind notice.
var errUnwoundSinceProbe = errors.New("hotstuff: applied blocks were unwound since the probe")

// appliedMark is the block the applied marker names; zero when not known.
type appliedMark struct {
	number       uint64
	hash, parent types.Hash
}

// appliedProbe reports whether the block's state is applied, and the applied
// marker; checked is false when no probe is available.
type appliedProbe func(hash types.Hash) (applied bool, head appliedMark, checked bool)

// UnwindCount is the number of unwind notices this engine has taken
// (profile 1; 0 elsewhere). Read it before the applied probe whose result
// goes into EventBlockImported.
func (e *ConsensusEngine) UnwindCount() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.unwinds
}

// deliverDurableImport hands ev, a durable EventBlockImported, to ce. On
// profile 1 it goes in only with an applied probe no unwind has overtaken;
// delivered is false when the block turns out not to be applied. Outside
// profile 1, or without a probe, ev is delivered as it is.
func (h *HotStuff) deliverDurableImport(ce *ConsensusEngine, probe appliedProbe, ev ConsensusEvent) (delivered bool, err error) {
	if probe == nil || !h.chainConfig.IsProfile1() {
		return true, ce.ProcessEvent(ev)
	}
	for {
		ev.Unwinds = ce.UnwindCount()
		applied, head, checked := probe(ev.Hash)
		if checked && !applied {
			log.Info("hotstuff: durable import notice withheld, the block is not applied any more", "hash", ev.Hash)
			return false, nil
		}
		ev.CheckUnwinds = checked
		if ev.applied = head; !checked {
			ev.applied = appliedMark{}
		}
		if err := ce.ProcessEvent(ev); !errors.Is(err, errUnwoundSinceProbe) {
			return true, err
		}
	}
}

// setAppliedProbe gives NotifyBlockPersisted the applied probe.
func (h *HotStuff) setAppliedProbe(p appliedProbe) {
	h.lock.Lock()
	defer h.lock.Unlock()
	h.probeApplied = p
}

// blockApplied is the Service's appliedProbe.
func (s *Service) blockApplied(hash types.Hash) (applied bool, head appliedMark, checked bool) {
	applied, checked, _ = s.blockExecutionStatus(hash)
	if applied {
		head = s.appliedHeadBlock()
	}
	return applied, head, checked
}

// ownBlockApplied is the appliedProbe for the leader's own block, which
// nothing announces a second time. The probe answers a failed read with "not
// applied", so that answer is asked for again before the notice is given up.
func (s *Service) ownBlockApplied(hash types.Hash) (applied bool, head appliedMark, checked bool) {
	for try := 0; ; try++ {
		if applied, head, checked = s.blockApplied(hash); applied || !checked || try == ownBlockProbes-1 {
			return applied, head, checked
		}
		time.Sleep(ownBlockProbePause)
	}
}

const (
	ownBlockProbes     = 3
	ownBlockProbePause = 5 * time.Millisecond
)

// deliverDurableImport delivers ev and, when the block was reverted
// meanwhile, forgets that it was notified, so the notice of its re-import
// reaches the engine. It reports whether the caller has to notify again: a
// re-import that was notified before the entry was forgotten was taken for a
// repeat.
func (s *Service) deliverDurableImport(ce *ConsensusEngine, ev ConsensusEvent) (again bool) {
	delivered, err := s.engine.deliverDurableImport(ce, s.blockApplied, ev)
	if err != nil {
		log.Debug("hotstuff: EventBlockImported (durable) processing failed", "hash", ev.Hash, "err", err)
	}
	if delivered {
		return false
	}
	s.forgetNotifiedImports([]types.Hash{ev.Hash})
	applied, _, checked := s.blockApplied(ev.Hash)
	return checked && applied
}
