// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"cmp"
	"errors"
	"slices"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// A commit whose CommitToCanonical failed stays in pendingCommits until it succeeds, a
// higher commit has made its block canonical, or the chain refuses it as conflicting. It
// is tried again at an import notice of its block or of the block's parent, and by the
// ticker of watchUndecidedCommit, which also finds a block whose write sends no notice
// here (the leader's own). Between two tries lies a pause that doubles. While the block
// is above the applied head such a later try only looks up its place, without a write
// transaction. After a halt neither a notice nor the ticker tries a commit.

const (
	// maxPendingCommits bounds the deferred-commit set; a node that far behind
	// catches up through the range import, not through retries. Past it the
	// commit of the lowest view is forgotten here. On profile 1 the vote rule still
	// knows it (waiting_commits.go): once its header is here, a conflict is found and
	// holds all votes, without the durable halt.
	maxPendingCommits = 256
	// pendingCommitPause is the pause after the second failure in a row; the first
	// has none, as it is the ordinary commit that comes before its block.
	pendingCommitPause    = 100 * time.Millisecond
	maxPendingCommitPause = 10 * time.Second
	// maxNoticePause bounds the pause for a try at an import notice.
	maxNoticePause = time.Second
	// pendingCommitsPerTick bounds the write transactions of one tick.
	pendingCommitsPerTick = 4
	// pendingLooksPerTick bounds the commits above the applied head that one tick
	// looks up. All 256 take 16 ticks (32 s), so a conflict that shows only later may
	// be found that late. The first tick after a commit succeeded looks up all.
	pendingLooksPerTick = 16
	// pendingCommitWarnAt is the failure that is logged as a warning, once.
	pendingCommitWarnAt = 10
)

// pendingCommit is a committed block that is not canonical yet.
type pendingCommit struct {
	view     ViewNumber
	parent   types.Hash // zero while the header is not known here
	number   uint64     // valid with parent
	trying   int
	failures int
	tried    time.Time // the end of the last try
	looked   time.Time // the last look at its place, above the applied head
	pause    time.Duration
}

// due reports whether the pause, at most limit, is over.
func (p *pendingCommit) due(now time.Time, limit time.Duration) bool {
	return p.trying == 0 && !now.Before(p.tried.Add(min(p.pause, limit)))
}

// keepPendingCommit enters hash before its first try.
func (s *Service) keepPendingCommit(hash types.Hash, view ViewNumber) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if s.pendingCommits == nil {
		s.pendingCommits = make(map[types.Hash]*pendingCommit)
	}
	p := s.pendingCommits[hash]
	if p == nil {
		if len(s.pendingCommits) >= maxPendingCommits {
			var lowest types.Hash
			for h, q := range s.pendingCommits {
				if lowest == (types.Hash{}) || q.view < s.pendingCommits[lowest].view {
					lowest = h
				}
			}
			if view < s.pendingCommits[lowest].view {
				return
			}
			delete(s.pendingCommits, lowest)
		}
		p = &pendingCommit{}
		s.pendingCommits[hash] = p
	}
	p.view = max(p.view, view)
	p.trying++
}

// pendingCommitTried ends a try. Only a commit that failed, and does not conflict, stays.
func (s *Service) pendingCommitTried(hash types.Hash, err error) {
	s.linkWaits.note(hash, err, time.Now())
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	s.pendingLookAll = s.pendingLookAll || err == nil
	p := s.pendingCommits[hash]
	if p == nil {
		return
	}
	p.trying = max(p.trying-1, 0) // the entry may be younger than this try
	if err == nil || isCommitConflict(err) || errors.Is(err, errCommitOtherChain) {
		delete(s.pendingCommits, hash)
		return
	}
	p.failures++
	p.tried = time.Now()
	if p.failures > 1 {
		p.pause = min(pendingCommitPause<<min(p.failures-2, 10), maxPendingCommitPause)
	}
	if p.failures == pendingCommitWarnAt {
		log.Warn("hotstuff: a committed block is still not canonical here; it is tried again, further failures are logged at debug level",
			"view", uint64(p.view), "hash", hash, "failures", p.failures, "err", err)
	} else {
		log.Debug("hotstuff: commit-to-canonical deferred", "view", uint64(p.view), "hash", hash, "failures", p.failures, "err", err)
	}
}

// retryPendingCommitsAt tries the commits of the imported block and of its children. One
// in its pause is left to the ticker.
func (s *Service) retryPendingCommitsAt(imported types.Hash, now time.Time) {
	s.learnPendingParents()
	s.pendingMu.Lock()
	var due []types.Hash
	for h, p := range s.pendingCommits {
		if (h == imported || p.parent == imported) && p.due(now, maxNoticePause) {
			due = append(due, h)
		}
	}
	s.pendingMu.Unlock()
	if len(due) == 0 {
		return
	}
	applied, bounded := s.appliedNumber()
	for _, h := range due {
		s.tryPendingCommit(h, applied, bounded)
	}
}

// retryDuePendingCommits is the ticker's part: the commits whose header is here and whose
// pause is over, the highest first, since one that succeeds covers those below it. The
// last place of a tick is for the one tried longest ago, so that each gets its turn.
// Those above the applied head are looked up, the one looked up longest ago first.
func (s *Service) retryDuePendingCommits(now time.Time) {
	if s.safetyHalted.Load() {
		return
	}
	s.dropCoveredCommits()
	type kept struct {
		hash   types.Hash
		number uint64
		last   time.Time
	}
	var due, ahead []kept
	applied, bounded := s.appliedNumber()
	s.pendingMu.Lock()
	for h, p := range s.pendingCommits {
		switch {
		case p.parent == (types.Hash{}) || p.trying > 0:
		case bounded && p.number > applied:
			ahead = append(ahead, kept{h, p.number, p.looked})
		case p.due(now, maxPendingCommitPause):
			due = append(due, kept{h, p.number, p.tried})
		}
	}
	looks := pendingLooksPerTick
	if s.pendingLookAll {
		looks, s.pendingLookAll = len(ahead), false
	}
	s.pendingMu.Unlock()
	oldestFirst := func(a, b kept) int { return a.last.Compare(b.last) }
	slices.SortFunc(due, func(a, b kept) int { return cmp.Compare(b.number, a.number) })
	if len(due) > pendingCommitsPerTick {
		slices.SortFunc(due[pendingCommitsPerTick-1:], oldestFirst)
		due = due[:pendingCommitsPerTick]
	}
	slices.SortFunc(ahead, oldestFirst)
	for _, k := range append(due, ahead[:min(len(ahead), looks)]...) {
		s.tryPendingCommit(k.hash, applied, bounded)
	}
}

// appliedNumber is the height of the applied head; false when the chain keeps none.
func (s *Service) appliedNumber() (n uint64, ok bool) {
	c, asks := s.blockProducer.(interface{ QMDBEnabled() bool })
	if s.db == nil || asks && !c.QMDBEnabled() {
		return 0, false
	}
	err := s.db.View(s.ctx, func(tx kv.Tx) (err error) {
		n, _, ok, err = rawdb.ReadQMDBApplied(tx)
		return err
	})
	return n, ok && err == nil
}

// tryPendingCommit tries the commit of hash. One above the applied head (applied, when
// bounded) cannot succeed; it is only compared with the committed chain.
func (s *Service) tryPendingCommit(hash types.Hash, applied uint64, bounded bool) {
	if s.blockProducer == nil || s.safetyHalted.Load() {
		return
	}
	s.pendingMu.Lock()
	p := s.pendingCommits[hash]
	if p == nil || p.trying > 0 {
		s.pendingMu.Unlock()
		return
	}
	view := p.view
	if bounded && p.parent != (types.Hash{}) && p.number > applied {
		p.looked = time.Now()
		s.pendingMu.Unlock()
		if lc, ok := s.blockProducer.(CommitLineageChecker); ok {
			if _, err := lc.CommitLineage(hash); s.handleCommitConflict(err, view, hash, "deferred-commit") {
				s.pendingCommitTried(hash, err)
			}
		}
		return
	}
	p.trying++
	s.pendingMu.Unlock()

	if place := s.commitPlace(hash, view); place != nil {
		s.pendingCommitTried(hash, place)
		return
	}
	err := s.blockProducer.CommitToCanonical(hash)
	s.pendingCommitTried(hash, err)
	if s.handleCommitConflict(err, view, hash, "deferred-commit") || err != nil {
		return // refused and halted, or it stays
	}
	log.Info("hotstuff: deferred commit-to-canonical completed", "hash", hash)
	s.dropCoveredCommits()
	s.recheckCommittedHeadWaits()
}

func (s *Service) commitPlace(hash types.Hash, view ViewNumber) error {
	if ce := s.consensusEngine(); ce != nil {
		return ce.commitPlace(hash, view)
	}
	return nil
}

// commitWaits reports whether the commit of hash is not carried out now. One that waits
// for the place of an earlier one is kept and tried again.
func (s *Service) commitWaits(hash types.Hash, view ViewNumber) bool {
	err := s.commitPlace(hash, view)
	if err == nil {
		return false
	}
	if errors.Is(err, errCommitWaits) {
		s.keepPendingCommit(hash, view)
		s.pendingCommitTried(hash, err)
		log.Info("hotstuff: a commit waits, an earlier one whose header is missing is not met on its chain", "view", view, "block", hash)
	}
	return true
}

// learnPendingParents reads the headers that came since the commits were kept.
func (s *Service) learnPendingParents() {
	if s.db == nil {
		return
	}
	s.pendingMu.Lock()
	var unknown []types.Hash
	for h, p := range s.pendingCommits {
		if p.parent == (types.Hash{}) {
			unknown = append(unknown, h)
		}
	}
	s.pendingMu.Unlock()
	if len(unknown) == 0 {
		return
	}
	type link struct {
		parent types.Hash
		number uint64
	}
	links := make(map[types.Hash]link)
	_ = s.db.View(s.ctx, func(tx kv.Tx) error {
		for _, h := range unknown {
			if hdr, err := rawdb.ReadHeaderByHash(tx, h); err == nil && hdr != nil && hdr.Number != nil {
				links[h] = link{hdr.ParentHash, hdr.Number.Uint64()}
			}
		}
		return nil
	})
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	for h, l := range links {
		if p := s.pendingCommits[h]; p != nil {
			p.parent, p.number = l.parent, l.number
		}
	}
}

// dropCoveredCommits forgets the commits whose block a higher commit made canonical. One
// with another canonical block at its height stays: its next try shows the conflict.
func (s *Service) dropCoveredCommits() {
	s.pendingMu.Lock()
	n := len(s.pendingCommits)
	s.pendingMu.Unlock()
	if n == 0 || s.db == nil {
		return
	}
	s.learnPendingParents()
	numbers := make(map[types.Hash]uint64)
	s.pendingMu.Lock()
	for h, p := range s.pendingCommits {
		if p.parent != (types.Hash{}) && p.trying == 0 {
			numbers[h] = p.number
		}
	}
	s.pendingMu.Unlock()
	if len(numbers) == 0 {
		return
	}
	var covered []types.Hash
	_ = s.db.View(s.ctx, func(tx kv.Tx) error {
		head := rawdb.ReadHeaderNumber(tx, rawdb.ReadHotStuffCommittedHead(tx))
		for h, n := range numbers {
			if head == nil || n > *head {
				continue
			}
			if row, err := rawdb.ReadCanonicalHash(tx, n); err == nil && row == h {
				covered = append(covered, h)
			}
		}
		return nil
	})
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	for _, h := range covered {
		delete(s.pendingCommits, h)
	}
}
