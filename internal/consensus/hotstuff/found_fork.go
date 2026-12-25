// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Two verified commits on different chains, or a commit and the lock (commitBesideLock),
// profile 1 only. The vote rule that finds
// them (waiting_commits.go) holds all votes from then on, in memory. Here the finding
// is made to last: the service writes the evidence (fork_evidence.go) and the safety halt
// (safety_halt_file.go), and the next start is halted before anything is signed, whatever
// headers or certificates it still has.
//
// The halt is written on proof only. The two certificates were verified before the rule
// took their blocks. The marker counts as one: it is written for a verified commit and
// for the pivot of a join. The headers of the higher block are followed down to the
// height of the lower one, each bound to its hash and at its own height, and end at
// another block. Canonical rows and the engine's other parent links have no part in it.
// Without proof the alarm stays in memory; a header missing on the way is fetched.
//
// The engine mutex is held from the finding until the member is halted in memory, so nothing
// leaves in between. The writes come after that, in a goroutine: one to a store may have to
// wait for a block's, whose owner may want the engine mutex.

package hotstuff

import (
	"bytes"
	"fmt"
	"slices"
	"time"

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
	// one: proven, but the headers show one chain. disprovedSaid is when that was logged last.
	one           twoBlocks
	disprovedSaid time.Time
	// missing: the block whose header the proof stopped at.
	missing types.Hash
	halt    func(evidence string)
	// turn is the pair of other commits compared next, places where its way stopped. The
	// places are not those of ch: there a and b would take them from it (compareOtherPair).
	turn   int
	places map[types.Hash]downPlace
	// said is the evidence of a fork found without comparing the two by their headers.
	said string
	// also names the two certificates where the headers show two chains.
	also string
	// pair names the two certificates if they are not just any of a and b.
	pair [2]namedCert
	// evidence, named and certs are those of the last halt that was written: its text, the two
	// certificates it rests on and those found of them (completeEvidence).
	evidence string
	named    []namedCert
	certs    []QuorumCertificate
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
		return e.ch.aboveOwn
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
	paused          bool // the way is not at its end yet, nothing is shown
}

func (t twoBlocks) beside() bool { return t.missing == (types.Hash{}) && !t.paused && t.at != t.low }

func (t twoBlocks) String() string {
	return fmt.Sprintf("higher of the two: %s number %d\nits block at number %d: %s\nlower of the two: %s number %d",
		t.high.Hex(), t.highNum, t.lowNum, t.at.Hex(), t.low.Hex(), t.lowNum)
}

// downPlace is how far the way down from top was followed: to at, at height num. There is one
// for each lower block, so it serves callers that ask with the same higher block or with one
// that moves up. Two higher blocks asked in turn on two chains would take it from each other;
// no caller does that.
type downPlace struct {
	top, at types.Hash
	num     uint64
}

// maxDownPlaces bounds the places kept, by the lower one of the two blocks.
const maxDownPlaces = 64

// compareByHeaders follows the headers of the higher one of a and b down to the height
// of the other, chMaxWalk of them at most. A longer way is paused, and the next call goes on
// where it stopped, also from a block above the former one. Caller must hold e.mu.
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
	n, steps := t.highNum, 0
	old, kept := e.ch.places[t.low]
	keep := func() {
		if steps <= walkNear {
			return // the way is short, or the place is near enough
		}
		if _, ok := e.ch.places[t.low]; !ok && len(e.ch.places) >= maxDownPlaces {
			clear(e.ch.places)
		}
		if e.ch.places == nil {
			e.ch.places = make(map[types.Hash]downPlace)
		}
		e.ch.places[t.low] = downPlace{top: t.high, at: t.at, num: n}
	}
	for n > t.lowNum {
		if kept && t.at == old.top && old.num < n {
			t.at, n, kept = old.at, old.num, false
			continue
		}
		if steps == chMaxWalk {
			keep()
			t.paused = true
			return t
		}
		num, parent, ok := e.boundHeader(t.at)
		if !ok || num != n {
			keep()
			t.missing, t.missingNum = t.at, n
			return t
		}
		t.at, n = parent, n-1
		steps++
	}
	keep()
	return t
}

// compareWhole is compareByHeaders to the end of the way, for what is asked once: at the start
// and when a halt is written. Caller must hold e.mu.
func (e *ConsensusEngine) compareWhole(a, b types.Hash) twoBlocks {
	for {
		if t := e.compareByHeaders(a, b); !t.paused {
			return t
		}
	}
}

// proveFork calls the halt once the fork found is proven. Caller must hold e.mu.
func (e *ConsensusEngine) proveFork() {
	f := &e.ch.fork
	if e.ch.forked == (types.Hash{}) || f.halt == nil {
		return
	}
	if f.proven {
		if !f.beside {
			e.sayDisproved()
		}
		return
	}
	if f.said == "" {
		// The headers between them are not whole, or the way is long. The rule can show it without.
		if t := e.compareByHeaders(f.a, f.b); t.missing != (types.Hash{}) || t.paused {
			f.said = e.laterOfTwo(f.a, f.b)
		}
	}
	if f.missing != (types.Hash{}) && f.said == "" {
		if _, _, ok := e.boundHeader(f.missing); !ok {
			e.compareOtherPair()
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
	if t.paused {
		return // the next round goes on; the votes are held
	}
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
		f.one = t
		e.sayDisproved()
		return
	}
	f.beside = true
	evidence := fmt.Sprintf("source: two verified commits on different chains\ncommit: block %s view %d\nother commit: block %s\n%s",
		f.a.Hex(), uint64(f.view), f.b.Hex(), t)
	if f.also != "" {
		evidence += "\n" + f.also
	}
	f.halt(evidence)
	e.leaveOtherChain()
}

// compareOtherPair compares two of the commits held, another pair with each call, while a
// header is missing for the two that raised the alarm: nobody may have it, and another two
// can be the proof. A pair whose way is long is gone on with in the next call. A commit whose
// header is not here is left out. Caller must hold e.mu.
func (e *ConsensusEngine) compareOtherPair() {
	f := &e.ch.fork
	held := []types.Hash{f.a, f.b, e.ch.src.known.hash, e.ch.aboveMarker}
	if _, marker, present, err := e.readMarker(); err == nil && present {
		held = append(held, marker)
	}
	for _, c := range e.ch.waiting.list {
		held = append(held, c.hash)
	}
	slices.SortFunc(held, func(a, b types.Hash) int { return bytes.Compare(a[:], b[:]) })
	held = slices.DeleteFunc(slices.Compact(held), func(h types.Hash) bool {
		_, _, ok := e.boundHeader(h)
		return !ok
	})
	n := len(held)
	if n < 2 {
		return
	}
	// Pairs of a round are one step apart, then two, up to half way round.
	i := f.turn % (n * (n / 2))
	a, b := held[i%n], held[(i%n+i/n+1)%n]
	e.ch.places, f.places = f.places, e.ch.places
	t := e.compareByHeaders(a, b)
	e.ch.places, f.places = f.places, e.ch.places
	if t.paused {
		f.turn = i
		return
	}
	f.turn = i + 1
	if !t.beside() {
		return
	}
	f.proven, f.beside = true, true
	f.pair = [2]namedCert{{a, e.ownViews(a).high}, {b, e.ownViews(b).high}}
	f.halt(fmt.Sprintf("source: two verified commits on different chains\ncommit: block %s view %d\nother commit: block %s view %d\n%s",
		a.Hex(), uint64(f.pair[0].view), b.Hex(), uint64(f.pair[1].view), t))
}

// sayDisproved says that the headers show one chain for the two commits that were noted as being
// on two, at most once in holdLogEvery. The note stays: what is held for it is not let go of
// in this process. It is in memory only. Caller must hold e.mu.
func (e *ConsensusEngine) sayDisproved() {
	f := &e.ch.fork
	if time.Since(f.disprovedSaid) < holdLogEvery {
		return
	}
	f.disprovedSaid = time.Now()
	log.Error("hotstuff: two verified commits were noted as being on two chains, but the headers show them on one. Until this member is started again it gives no vote, "+
		"commit vote or proposal, and neither of the two is carried out. No halt was written. Keep the log and report it, then restart this member; leave its data directory as it is.",
		"lower", f.one.low, "lowerNumber", f.one.lowNum, "higher", f.one.high, "higherNumber", f.one.highNum)
}

// commitBesideLock reports whether the verified commit of view for c and the lock, or any other
// certificate, of the same view for another block, halt the member: more than f members signed twice, whatever the
// kinds of the two. That holds for a lock whose signatures were checked here, a restored one is
// checked now, and needs no header. If so, the halt is written. Caller must hold e.mu.
func (e *ConsensusEngine) commitBesideLock(c types.Hash, view ViewNumber, lock *QuorumCertificate) bool {
	vs, exact := e.exactSetForViewLocked(lock.View)
	if !exact || lock.View != view || e.verifyQCAnyDomainWithSet(lock, vs) != nil {
		return false
	}
	if e.ch.fork.halt != nil {
		e.ch.fork.pair = [2]namedCert{{c, view}, {lock.BlockHash, lock.View}}
		e.ch.fork.halt(fmt.Sprintf("source: commit against the lock\ncommit: block %s view %d\nother certificate: block %s view %d\ntwo certificates of one view",
			c.Hex(), uint64(view), lock.BlockHash.Hex(), uint64(lock.View)))
	}
	return true
}

// haltOnFoundFork returns the halt for the engine: at once in memory, so that nothing
// signed before and not sent yet leaves, then on disk: the evidence in the stores and the
// file in dataDir. It is called with the engine mutex held and waits for nothing.
func (s *Service) haltOnFoundFork(dataDir string) func(evidence string) {
	return func(evidence string) {
		s.haltRecording.Add(1)
		defer s.haltRecording.Add(-1)
		first := s.haltOnTwoChains()
		if on := s.forkNoted.Load(); !first && on != nil && wholeEvidence(*on) {
			s.cleanRecordSoon()
			return // the first evidence stays
		}
		links := ""
		var named []namedCert
		var certs []QuorumCertificate
		ce, text := s.consensusEngine(), evidence
		if ce != nil {
			f := &ce.ch.fork
			if named = f.named; first || named == nil || evidence != f.evidence {
				named = slices.Clone(f.certificates())
			}
			certs = ce.forkCertificates(named, f.certs)
			evidence += "\n" + ce.moved() + ce.ch.pulled.String()
			if applied := s.appliedHeadBlock(); applied.hash != (types.Hash{}) {
				evidence += fmt.Sprintf("\napplied head: %s", applied.hash.Hex())
			}
			links = ce.certificateLines(named, certs) + ce.haltLinks()
		}
		r := s.newHalt(first, dataDir, evidence, links, certs, s.forkStores())
		if r == nil {
			s.cleanRecordSoon()
			return
		}
		if ce != nil {
			ce.ch.fork.evidence, ce.ch.fork.named, ce.ch.fork.certs = text, named, certs
		}
		s.writeHalt(r, false) // then the record is cleaned
		log.Error("hotstuff: HALTED -- two certificates name blocks on different chains. This node neither votes nor produces, "+
			"also after a restart, and moving the file alone does not free it. "+SafetyHaltAction,
			"file", SafetyHaltFilePath(dataDir), "evidence", evidence)
	}
}
