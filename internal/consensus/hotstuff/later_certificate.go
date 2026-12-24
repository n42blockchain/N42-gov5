// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A verified commit and a certificate of a later view for another block, profile 1 only.
//
// K is a block with a verified CommitQC, B another one with a verified certificate of a later
// view. Members locked on K are in every later certificate, so B is above K. If it is proven
// that B is not, the member halts where B's certificate is a CommitQC. Where it is one of the
// first round, no block but K and those above it gets a vote, a commit vote or a proposal, and
// it is said. The lock rule stays on top of that. One of these proves it:
//
//	(a) the headers of K lead down to B;
//	(b) the headers of B lead down to the height of K, and the block there is not K;
//	(c) the headers of B lead down to a block, or B is one, with a verified CommitQC of an
//	    earlier view than K's, and K is none of them. K's header is not needed. Genesis is
//	    such a block, of view 0.
//	(d) the headers of both are here, and B is at the height of K or below it. A certified
//	    block had honest voters, who checked its height against its parent, so no headers
//	    between the two are needed.
//
// With none of them nothing is concluded and the headers that are missing are asked for.
// Every certificate counts with its own view. One that only covers the marker (coverView) is
// of another type and is never taken for the marker's own.
//
// notAbove is the only place where this is decided. It is asked where the known commits or
// certificates changed (committedHead), when a header came at which a way had stopped, in each
// round of commit_ask.go and at the start. The commits of an earlier view than the marker's
// that have no header here share one way down (late_commits.go), with the same proof (apartAt).

package hotstuff

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

const (
	// laterSteps bounds the headers read when something changed. A longer way is gone on
	// with in the rounds of commit_ask.go, chMaxWalk headers in each.
	laterSteps = 256
	// maxLaterMissing bounds the missing headers that are looked for in each check. The
	// others are found in the next round.
	maxLaterMissing = 4
	// maxLaterFresh bounds the commits kept for the next look although the vote rule has let
	// go of them.
	maxLaterFresh = 64
)

// laterCert is a certificate for block hash. qc is nil for a commit that was verified when it
// was noted, otherwise it is verified before anything follows from it.
type laterCert struct {
	hash types.Hash
	view ViewNumber
	qc   *QuorumCertificate
}

// laterHold: the certificate of the first round b shows that commit is not below it.
type laterHold struct {
	commit   types.Hash
	b        types.Hash
	bView    ViewNumber
	evidence string
	passed   bool // the marker stands on commit
}

// laterLine is the way already gone from top for one commit: nothing was shown down to at.
// With above the commit was met.
type laterLine struct {
	top, at types.Hash
	num     uint64
	view    ViewNumber
	changes uint64
	named   namedCommits
	above   bool
	kHere   bool // the height of the commit was known, so the way was compared with it
}

// laterKey is what the last look was made with.
type laterKey struct {
	marker, above, last types.Hash
	certs               [4]ViewNumber
	waiting             int
	changes             uint64
}

// laterCertificates is guarded by the engine mutex.
type laterCertificates struct {
	key     laterKey
	missing []types.Hash // where ways stopped
	fresh   []types.Hash // the commits noted since the last look
	shown   *QuorumCertificate
	turn    int
	lines   map[types.Hash]laterLine // by commit
	holds   []laterHold
	said    time.Time
	heads   map[types.Hash]laterHead // the headers of the blocks compared, during one look
}

type laterHead struct {
	num    uint64
	parent types.Hash
	here   bool
}

// laterHead is boundHeader of a block that is compared with many others: one look reads it
// once. Caller must hold e.mu.
func (e *ConsensusEngine) laterHead(h types.Hash) (num uint64, parent types.Hash, here bool) {
	heads := e.ch.later.heads
	if c, ok := heads[h]; ok {
		return c.num, c.parent, c.here
	}
	num, parent, here = e.boundHeader(h)
	if heads != nil {
		heads[h] = laterHead{num, parent, here}
	}
	return num, parent, here
}

type laterFinding int

const (
	laterNothing laterFinding = iota
	laterHeld
	laterHalted
)

func (l *laterCertificates) miss(h types.Hash) {
	if len(l.missing) < maxLaterMissing && !slices.Contains(l.missing, h) {
		l.missing = append(l.missing, h)
	}
}

func (l *laterCertificates) keep(k types.Hash, line laterLine) {
	if l.lines == nil {
		l.lines = make(map[types.Hash]laterLine)
	}
	l.lines[k] = line
}

// ownViews are the views of the verified CommitQCs of h itself, 0 if none is known. Caller
// must hold e.mu.
func (e *ConsensusEngine) ownViews(h types.Hash) commitViews {
	v := e.ch.commits.views[h]
	for _, qc := range []*QuorumCertificate{&e.persistedCommitted, e.roundState.LastCommittedQC()} {
		if qc.BlockHash != h || qc.View == 0 {
			continue
		}
		if v.low == 0 || qc.View < v.low {
			v.low = qc.View
		}
		v.high = max(v.high, qc.View)
	}
	return v
}

// askLater compares every known commit with every later certificate known here, if one of
// them, or a header, came since the last time. The rounds force it. Caller must hold e.mu.
func (e *ConsensusEngine) askLater(force bool) {
	if !e.profile1() || e.ch.chain == nil || e.ch.forked != (types.Hash{}) {
		return
	}
	l := &e.ch.later
	marker := e.canonicalHeadHash()
	certs := []*QuorumCertificate{e.roundState.LockedQC(), e.entryQC, l.shown}
	if tc := e.roundState.HighestTC(); tc != nil {
		certs = append(certs, &tc.HighQC)
	}
	key := laterKey{marker: marker, above: e.ch.aboveMarker, last: e.roundState.LastCommittedQC().BlockHash,
		waiting: len(e.ch.waiting.list), changes: e.ch.commits.changes}
	for i, qc := range certs {
		if qc != nil {
			key.certs[i] = qc.View
		}
	}
	came := func(h types.Hash) bool { _, _, here := e.boundHeader(h); return here }
	if !force && key == l.key && !slices.ContainsFunc(l.missing, came) {
		return
	}

	known := make(map[types.Hash]commitViews)
	var commits []types.Hash
	add := func(h types.Hash) {
		if _, ok := known[h]; ok || h == (types.Hash{}) {
			return
		}
		if v := e.ownViews(h); v.high != 0 {
			known[h] = v
			commits = append(commits, h)
		}
	}
	add(marker)
	add(e.ch.aboveMarker)
	add(key.last)
	late := make(map[types.Hash]bool)
	for _, c := range e.ch.waiting.list {
		add(c.hash)
		if c.late {
			_, _, here := e.headerOrLink(c.hash)
			late[c.hash] = !here // its own way: lookAtLate
		}
	}
	for _, h := range l.fresh {
		add(h)
	}
	var later []laterCert
	for _, h := range commits {
		later = append(later, laterCert{hash: h, view: known[h].high})
	}
	for _, qc := range certs {
		if qc != nil && qc.View != 0 {
			later = append(later, laterCert{hash: qc.BlockHash, view: qc.View, qc: qc})
		}
	}
	maps.DeleteFunc(l.lines, func(h types.Hash, _ laterLine) bool { _, ok := known[h]; return !ok })

	left := laterSteps
	if force {
		left = chMaxWalk
	}
	l.key, l.missing = key, nil
	l.heads = make(map[types.Hash]laterHead)
	defer func() { l.heads = nil }()
	for i := range commits {
		at := (l.turn + i) % len(commits)
		k := commits[at]
		if late[k] {
			continue
		}
		for _, b := range later {
			if e.judgeLater(k, known[k], b, &left) == laterHalted {
				return
			}
			if left <= 0 {
				l.turn = at // the next look begins here
				return
			}
		}
	}
	l.turn, l.fresh = 0, nil
}

// judgeLater asks the question for one commit k and one certificate b, and draws the
// consequence. Caller must hold e.mu.
func (e *ConsensusEngine) judgeLater(k types.Hash, v commitViews, b laterCert, left *int) laterFinding {
	view := v.high
	if b.view <= view {
		view = v.low
	}
	if b.view <= view || b.hash == k {
		return laterNothing
	}
	l := &e.ch.later
	if b.qc != nil && slices.ContainsFunc(l.holds, func(h laterHold) bool { return h.commit == k && h.b == b.hash && h.bView == b.view }) {
		return laterHeld
	}
	proof := e.notAbove(k, view, b.hash, left)
	if proof == "" {
		return laterNothing
	}
	commit := b.qc == nil
	if !commit {
		vs, exact := e.exactSetForViewLocked(b.view)
		if !exact || e.verifyQCAnyDomainWithSet(b.qc, vs) != nil {
			return laterNothing
		}
		commit = e.verifiedCommitQC(b.qc)
	}
	evidence := laterEvidence(k, view, b, commit, proof)
	if !commit {
		l.holds = slices.DeleteFunc(l.holds, func(h laterHold) bool { return h.commit == k })
		l.holds = append(l.holds, laterHold{commit: k, b: b.hash, bView: b.view, evidence: evidence})
		return laterHeld
	}
	num, _, _ := e.boundHeader(k)
	e.ch.fork.pair = [2]namedCert{{k, view}, {b.hash, b.view}}
	if e.compareByHeaders(k, b.hash).beside() {
		e.ch.fork.also = evidence // proveFork shows both chains
	} else {
		e.ch.fork.said = evidence
	}
	e.noteForkedCommit(k, num, b.hash, b.hash)
	return laterHalted
}

func laterEvidence(k types.Hash, view ViewNumber, b laterCert, commit bool, proof string) string {
	kind := "of the first round"
	if commit {
		kind = "a CommitQC"
	}
	return fmt.Sprintf("source: a later certificate is not above a verified commit\ncommit: block %s view %d\nlater certificate: block %s view %d, %s\n%s",
		k.Hex(), uint64(view), b.hash.Hex(), uint64(b.view), kind, proof)
}

// laterOfTwo asks the question for two verified commits that were found on two chains while
// the headers between them are not whole, and returns the evidence, empty if there is none.
// Caller must hold e.mu.
func (e *ConsensusEngine) laterOfTwo(a, b types.Hash) string {
	for _, p := range [][2]types.Hash{{a, b}, {b, a}} {
		v, later := e.ownViews(p[0]), laterCert{hash: p[1], view: e.ownViews(p[1]).high}
		view := v.high
		if later.view <= view {
			view = v.low
		}
		if view == 0 || later.view <= view || p[0] == p[1] {
			continue
		}
		left := laterSteps
		if proof := e.notAbove(p[0], view, p[1], &left); proof != "" {
			e.ch.fork.pair = [2]namedCert{{p[0], view}, {p[1], later.view}}
			return laterEvidence(p[0], view, later, true, proof)
		}
	}
	return ""
}

// notAbove returns the proof that b, with a certificate of a later view, is not above the
// commit k of view, empty if there is none. Every header on the way is checked against its
// hash. left is the number of headers that may still be read. The heights of the two are
// compared first and are a proof by themselves; the way down from k then only says more.
// Caller must hold e.mu.
func (e *ConsensusEngine) notAbove(k types.Hash, view ViewNumber, b types.Hash, left *int) (proof string) {
	l := &e.ch.later
	kNum, _, kHere := e.laterHead(k)
	if !kHere {
		l.miss(k)
	}
	bNum, bParent, bHere := e.laterHead(b)
	if kHere && bHere && bNum <= kNum {
		proof = fmt.Sprintf("by their own headers the later certificate's block is at number %d and the commit at number %d", bNum, kNum)
		if more := e.downFrom(k, kNum, b, bNum, true, left); more != "" {
			proof += "\n" + more
		}
		return proof
	}
	old := l.lines[k]
	if !old.above && (old.view != view || old.changes != e.ch.commits.changes || old.kHere != kHere) {
		old = laterLine{} // another commit on the way, or the height of k, may show something now
	}
	line := laterLine{top: b, at: b, view: view, changes: e.ch.commits.changes, kHere: kHere}
	for known := false; ; { // known: line.num is the height of line.at
		if line.at == k || old.above && line.at == old.top {
			l.keep(k, laterLine{top: b, above: true})
			return ""
		}
		if line.at == old.top && line.at != old.at {
			line.at, line.num, line.named, known = old.at, old.num, old.named, true
			old = laterLine{}
			continue
		}
		n, parent, here := bNum, bParent, bHere
		if line.at != b {
			n, parent, here = e.boundHeader(line.at)
		}
		if here && known && n != line.num {
			return ""
		}
		if here {
			line.num, known = n, true
		}
		if proof = e.apartAt(k, kNum, kHere, view, line.at, line.num, known, line.named); proof != "" {
			return "the headers of the later certificate's block lead down to " + proof
		}
		if *left--; !here || *left <= 0 {
			if !here {
				l.miss(line.at)
			}
			if known {
				l.keep(k, line)
			}
			break
		}
		line.named.note(e.headerCommit(line.at))
		line.at, line.num = parent, n-1 // n is not 0: genesis is a proof
	}
	if !kHere || bHere { // with both here b is the higher one
		return ""
	}
	// Only the missing header at which the way down from k ends can be b's.
	num, marker, _, err := e.readMarker()
	if err != nil || k == marker {
		return ""
	}
	return e.downFrom(k, kNum, b, num, false, left)
}

// downFrom follows the headers of the commit k at kNum down to the height low and says whether
// they meet b, or, if low is the height of b, which block is there instead. It is empty if they
// show neither. Caller must hold e.mu.
func (e *ConsensusEngine) downFrom(k types.Hash, kNum uint64, b types.Hash, low uint64, bHere bool, left *int) string {
	for at, num := k, kNum; ; num-- {
		if at == b {
			return fmt.Sprintf("the headers of the commit lead down from number %d to the later certificate's block at number %d", kNum, num)
		}
		if num <= low {
			if !bHere {
				return ""
			}
			return fmt.Sprintf("the headers of the commit lead down to block %s at number %d, the height of the later certificate's block", at.Hex(), num)
		}
		n, parent, here := e.boundHeader(at)
		if !here || n != num {
			e.ch.later.miss(at)
			return ""
		}
		if *left--; *left <= 0 {
			return ""
		}
		at = parent
	}
}

// apartAt says why the commit k of view is not below a later certificate whose headers lead
// down to block at, which is not k, without k: at is at k's height, or committed in an earlier
// view. known says that num is the height of at. Caller must hold e.mu.
func (e *ConsensusEngine) apartAt(k types.Hash, kNum uint64, kHere bool, view ViewNumber, at types.Hash, num uint64, known bool, named namedCommits) string {
	if kHere && known && num == kNum {
		return fmt.Sprintf("block %s at number %d, the height of the commit", at.Hex(), num)
	}
	if known && num == 0 {
		return fmt.Sprintf("genesis %s, without the commit", at.Hex())
	}
	v := e.ownViews(at).low
	if v == 0 || v >= view {
		qc := named[at]
		if qc == nil || qc.View >= view {
			return ""
		}
		if e.checkCommitQCLocked(qc) != nil {
			delete(named, at)
			return ""
		}
		v = qc.View
	}
	return fmt.Sprintf("block %s, committed in view %d, without the commit", at.Hex(), uint64(v))
}

// namedCommits are the CommitQCs in the headers read, by block, the one of the earliest view
// for each. They are verified when one is used.
type namedCommits map[types.Hash]*QuorumCertificate

func (n *namedCommits) note(qc *QuorumCertificate) {
	if qc == nil {
		return
	}
	old, ok := (*n)[qc.BlockHash]
	if ok && old.View <= qc.View || !ok && len(*n) >= maxNamedBlocks {
		return
	}
	if *n == nil {
		*n = make(namedCommits)
	}
	(*n)[qc.BlockHash] = qc
}

// heldByLater returns the commit of a hold that h is neither the block of nor above. Once the
// marker stands on that commit, h has to stand on the marker. Caller must hold e.mu.
func (e *ConsensusEngine) heldByLater(h types.Hash) (types.Hash, bool) {
	for i := range e.ch.later.holds {
		c := &e.ch.later.holds[i]
		low := c.commit
		if num, marker, present, err := e.readMarker(); err == nil && present {
			if n, _, here := e.boundHeader(low); !c.passed && here && n <= num {
				t := e.compareByHeaders(marker, low)
				c.passed = marker == low || t.missing == (types.Hash{}) && !t.paused && t.low == low && t.at == low
			}
			if c.passed {
				low = marker
			}
		}
		if !e.standsOn(h, low) {
			return c.commit, true
		}
	}
	return types.Hash{}, false
}

// sayLater names both certificates of the holds, at most once in holdLogEvery. Caller must
// hold e.mu.
func (e *ConsensusEngine) sayLater() {
	l := &e.ch.later
	if time.Since(l.said) < holdLogEvery {
		return
	}
	for _, h := range l.holds {
		if !h.passed {
			l.said = time.Now()
			log.Error("hotstuff: a later certificate of the first round is not above a verified commit; only the block of the commit and those above it get a vote",
				"commit", h.commit, "laterView", h.bView, "laterBlock", h.b, "evidence", h.evidence)
		}
	}
}
