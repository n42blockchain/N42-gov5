// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Two verified commits on different chains, or a commit and the lock (commitBesideLock),
// profile 1 only. The vote rule that finds
// them (waiting_commits.go) holds all votes from then on, in memory. Here the finding
// is made to last: the service writes the safety halt (safety_halt_file.go), and the
// next start is halted before anything is signed, whatever headers or certificates it
// still has. An operator lifts it.
//
// The halt is written on proof only. The two certificates were verified before the rule
// took their blocks. The marker counts as one: it is written for a verified commit and
// for the pivot of a join. The headers of the higher block are followed down to the
// height of the lower one, each bound to its hash and at its own height, and end at
// another block. Canonical rows and the engine's other parent links have no part in it.
// Without proof the alarm stays in memory; a header missing on the way is fetched.
//
// The engine mutex is held from the finding until the write has returned, so nothing is
// signed in between.

package hotstuff

import (
	"fmt"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// foundFork is guarded by the engine mutex.
type foundFork struct {
	a, b   types.Hash // two verified commits, a the one of ch.forked
	view   ViewNumber // of a, 0 if not known any more
	proven bool
	beside bool // proven, on two chains
	// missing: the block whose header the proof stopped at.
	missing types.Hash
	halt    func(evidence string)
	// said is the evidence of a fork found without comparing the two by their headers.
	said string
}

// boundHeaderReader is a CommittedChainReader that checks a stored header against its
// hash and height.
type boundHeaderReader interface {
	BoundHeader(hash types.Hash) (number uint64, parent types.Hash, ok bool)
}

// BoundHeader is HeaderInfo of a header whose hash, computed here, is hash, and whose
// own height is the one it is stored at.
func (c *DBCommittedChain) BoundHeader(hash types.Hash) (number uint64, parent types.Hash, ok bool) {
	_ = c.db.View(c.ctx, func(tx kv.Tx) error {
		n := rawdb.ReadHeaderNumber(tx, hash)
		if n == nil {
			return nil
		}
		hdr := rawdb.ReadHeader(tx, hash, *n)
		if hdr == nil || hdr.Number == nil || !hdr.Number.IsUint64() || hdr.Number.Uint64() != *n || block.CopyHeader(hdr).Hash() != hash {
			return nil
		}
		number, parent, ok = *n, hdr.ParentHash, true
		return nil
	})
	return number, parent, ok
}

// setForkHalt installs the durable halt. A fork proven before is halted on now.
func (e *ConsensusEngine) setForkHalt(halt func(evidence string)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ch.fork.halt = halt
	e.proveFork()
}

// noteForkedCommit records a verified commit h shown beside the chain of another one,
// top: num is its height and other the block on that chain. All votes are held. Which of
// the two is right is not decided here. Caller must hold e.mu.
func (e *ConsensusEngine) noteForkedCommit(h types.Hash, num uint64, other, top types.Hash) {
	if e.ch.forked != (types.Hash{}) {
		return
	}
	e.ch.forked = h
	e.ch.fork.a, e.ch.fork.b = h, top
	e.ch.fork.view = e.commitView(h)
	metricCommittedHeadForked.Inc()
	log.Error("ALARM hotstuff: two verified commits are on different chains; no block gets a vote",
		"committedBlock", h, "committedNumber", num, "other", other)
	e.proveFork()
}

// commitView is the view of a commit the vote rule still holds. Caller must hold e.mu.
func (e *ConsensusEngine) commitView(h types.Hash) ViewNumber {
	if h == e.ch.aboveMarker {
		return e.ch.aboveView
	}
	for _, c := range e.ch.waiting.list {
		if c.hash == h {
			return c.view
		}
	}
	return 0
}

// boundHeader is the height and parent of h by its own header, stored or fetched.
// Caller must hold e.mu.
func (e *ConsensusEngine) boundHeader(h types.Hash) (num uint64, parent types.Hash, ok bool) {
	if c, isBound := e.ch.chain.(boundHeaderReader); isBound {
		if num, parent, ok = c.BoundHeader(h); ok {
			return num, parent, true
		}
	}
	l, ok := e.ch.links.known[h] // its hash was computed when it was taken
	return l.num, l.parent, ok
}

// twoBlocks is what the headers show of two blocks: at is the block of the chain of high
// at the height of low. Without it, missing is the block whose header is not here or not
// usable, with its height if that is known.
type twoBlocks struct {
	low, high, at   types.Hash
	lowNum, highNum uint64
	missing         types.Hash
	missingNum      uint64
}

func (t twoBlocks) beside() bool { return t.missing == (types.Hash{}) && t.at != t.low }

func (t twoBlocks) String() string {
	return fmt.Sprintf("higher of the two: %s number %d\nits block at number %d: %s\nlower of the two: %s number %d",
		t.high.Hex(), t.highNum, t.lowNum, t.at.Hex(), t.low.Hex(), t.lowNum)
}

// compareByHeaders follows the headers of the higher one of a and b down to the height
// of the other. Caller must hold e.mu.
func (e *ConsensusEngine) compareByHeaders(a, b types.Hash) twoBlocks {
	aNum, _, ok := e.boundHeader(a)
	if !ok {
		return twoBlocks{missing: a}
	}
	bNum, _, ok := e.boundHeader(b)
	if !ok {
		return twoBlocks{missing: b}
	}
	t := twoBlocks{low: a, lowNum: aNum, high: b, highNum: bNum}
	if aNum > bNum {
		t = twoBlocks{low: b, lowNum: bNum, high: a, highNum: aNum}
	}
	t.at = t.high
	for n := t.highNum; n > t.lowNum; n-- {
		num, parent, ok := e.boundHeader(t.at)
		if !ok || num != n {
			t.missing, t.missingNum = t.at, n
			return t
		}
		t.at = parent
	}
	return t
}

// proveFork calls the halt once the fork found is proven. Caller must hold e.mu.
func (e *ConsensusEngine) proveFork() {
	f := &e.ch.fork
	if e.ch.forked == (types.Hash{}) || f.proven || f.halt == nil {
		return
	}
	if f.missing != (types.Hash{}) {
		if _, _, ok := e.boundHeader(f.missing); !ok {
			return
		}
	}
	if f.said != "" {
		// Which of the two is the own chain is not shown: the record keeps both, and a start
		// without the halt file finds the same.
		f.proven, f.beside = true, true
		f.halt(f.said)
		return
	}
	t := e.compareByHeaders(f.a, f.b)
	if f.missing = t.missing; f.missing != (types.Hash{}) {
		num := t.missingNum
		if n, marker, present, err := e.readMarker(); num == 0 && err == nil && present && f.missing == marker {
			num = n
		}
		if num != 0 {
			e.ch.gap, e.ch.gapNum = f.missing, num
		}
		log.Warn("hotstuff: the two commits are not compared by their headers yet, one is missing or not usable; the votes are held in memory",
			"block", f.missing, "number", num)
		return
	}
	f.proven = true // decided: the headers do not change
	if !t.beside() {
		log.Error("hotstuff: the headers show the two commits on one chain, the votes are held in memory only", "lower", t.low, "higher", t.high)
		return
	}
	f.beside = true
	f.halt(fmt.Sprintf("source: two verified commits on different chains\ncommit: block %s view %d\nother commit: block %s\n%s",
		f.a.Hex(), uint64(f.view), f.b.Hex(), t))
	e.leaveOtherChain()
}

// commitBesideLock reports whether the verified commit of view for c and the lock, of
// that view or a later one, halt the member: 2f+1 members were locked on c, and
// any later certificate needs one of them. That holds for a lock whose signatures were
// checked here, a restored one is checked now, and for headers that show the two chains.
// Two certificates of one view for two blocks need no header, whatever their kinds. A lock
// of a later view halts only if it is a CommitQC; one of the first round is named in
// leftOut and the votes are held. If it is proof, the halt is written. Caller must hold e.mu.
func (e *ConsensusEngine) commitBesideLock(c types.Hash, view ViewNumber, lock *QuorumCertificate) bool {
	vs, exact := e.exactSetForViewLocked(lock.View)
	if !exact || lock.View < view || e.verifyQCAnyDomainWithSet(lock, vs) != nil {
		return false
	}
	what := "two certificates of one view"
	if lock.View != view {
		t := e.compareByHeaders(c, lock.BlockHash)
		if !t.beside() {
			return false
		}
		what = t.String()
		if !e.verifiedCommitQC(lock) {
			e.ch.src.leftOut = fmt.Sprintf("commit: block %s view %d\nlater certificate: block %s view %d\n%s",
				c.Hex(), uint64(view), lock.BlockHash.Hex(), uint64(lock.View), what)
			return false
		}
	}
	if e.ch.fork.halt != nil {
		e.ch.fork.halt(fmt.Sprintf("source: commit against the lock\ncommit: block %s view %d\nlock: block %s view %d\n%s",
			c.Hex(), uint64(view), lock.BlockHash.Hex(), uint64(lock.View), what))
	}
	return true
}

// haltOnFoundFork returns the halt for the engine: at once in memory, so that nothing
// signed before and not sent yet leaves, then on disk in dataDir. It is called with the
// engine mutex held and takes no lock.
func (s *Service) haltOnFoundFork(dataDir string) func(evidence string) {
	return func(evidence string) {
		if !s.safetyHalted.CompareAndSwap(false, true) {
			s.cleanRecordSoon()
			return // halted before: the first evidence stays
		}
		metricSafetyHalted.Set(1)
		links := ""
		if ce := s.consensusEngine(); ce != nil {
			evidence += "\n" + ce.moved() + ce.ch.pulled.String()
			if applied := s.appliedHeadBlock(); applied.hash != (types.Hash{}) {
				evidence += fmt.Sprintf("\napplied head: %s", applied.hash.Hex())
			}
			links = ce.haltLinks()
		}
		s.recordSafetyHaltIn(dataDir, evidence, links)
		s.cleanRecordSoon() // the engine has let go of the other chain by then
		log.Error("hotstuff: HALTED -- two certificates name blocks on different chains. This node neither votes nor produces, "+
			"also after a restart. Operator action required: decide which chain is correct, then move the file out of the datadir and restart.",
			"file", SafetyHaltFilePath(dataDir), "evidence", evidence)
	}
}
