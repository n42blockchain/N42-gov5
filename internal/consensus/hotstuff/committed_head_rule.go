// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Committed-head vote rule (docs/design/committed-head-vote-rule.md, port
// of the perf-branch rule 031dd49fb / 6c6d0affb with the coordinator's
// conditions of 2026-12-14).
//
// Every signature that endorses a block -- the Round-1 vote, the Round-2
// commit vote, the leader's proposal and its own commit vote, and every
// held or re-entered form of these -- must extend this node's committed
// head C: the QC-backed HotStuffCommittedHead marker of the chain database
// (not the consensus record, not the in-memory lock). The verdict for a
// block B is
//
//   - allow: B is C, or B is at or below C's height and is the canonical
//     block there, or B's ancestor at C's height is C;
//   - refuse: B is at or below C's height and another block is canonical
//     there, or the walk from B reaches C's height on another block;
//   - wait: a link of that walk is not known, the walk bound is passed, the
//     marker or a header cannot be read, or the marker is missing on a
//     chain that holds blocks.
//
// A refuse drops the vote for good. A wait holds it: the Round-1 paths are
// re-run (tryStandingVote) and a held commit vote re-enters
// processPrepareQC on every block event (header known, checked, imported),
// when the committed head advances, and on a bounded timer. Every check of
// an immediate vote runs again on that re-entry. When the timer budget
// ends without an allow the vote is dropped and the node abstains in that
// view; a wait never becomes an allow by a timer. A view change drops it.
//
// Restart (condition 7): alignCanonicalToAppliedOnStartup may lower the
// marker to the applied head. C is then the higher of the marker and the
// committed QC the restart verified (aboveMarker), so a lowered
// marker is never taken as the committed head; blocks between the two wait
// until their headers are known.
//
// On profile 1 the same holds while running, from a verified CommitQC until the
// marker reaches its block. While that block's header is missing, a block shown to
// extend it is allowed, and every other one waits, also one on the lock's block: a
// later certificate for that lock does not show where the commit stands. Where the
// commit is on the chain voted on, its header is there before a block on it is executed.
//
// A nil reader disables the rule (unit tests, embedded harnesses); a node
// wires it in NewService (internal/node).

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// CommittedChainReader exposes this node's committed chain to the vote
// rule. Implementations must not call back into the engine: they run with
// the engine mutex held.
type CommittedChainReader interface {
	// CommittedHead returns the HotStuffCommittedHead marker and its
	// height. present is false when no marker is stored; err reports a
	// read failure or a marker whose header is not stored.
	CommittedHead() (number uint64, hash types.Hash, present bool, err error)
	// AtGenesis reports whether the chain database holds no block above
	// genesis (the only case a missing marker allows a vote).
	AtGenesis() (bool, error)
	// HeaderInfo returns a stored header's height and parent.
	HeaderInfo(hash types.Hash) (number uint64, parent types.Hash, ok bool)
	// CanonicalHash returns the canonical hash at number, if any.
	CanonicalHash(number uint64) (types.Hash, bool)
}

// headVerdict is the committed-head verdict for a block.
type headVerdict uint8

const (
	headAllow headVerdict = iota
	headRefuse
	headWait
)

func (v headVerdict) String() string {
	switch v {
	case headAllow:
		return "allow"
	case headRefuse:
		return "refuse"
	default:
		return "wait"
	}
}

const (
	// chParentWindow is the number of hash-bound parent links kept for the
	// walk beyond importedParents' window (gov5 N42_FLOOR_LAG_HEADERS, on
	// here), so a member behind on import still resolves its ancestry.
	chParentWindow = 1024
	// chMaxWalk bounds the ancestry walk of one check. Past it the verdict is
	// wait; on profile 1 the next check goes on where this one stopped
	// (header_walk.go).
	chMaxWalk = 4*MaxImportedBlocks + chParentWindow
	// maxLeadsTo bounds the parents read below the marker for a stored commit whose
	// header is missing. The header that carries a commit is close above it.
	maxLeadsTo = 256
)

var (
	// chRetryInterval is the fallback re-check period while a vote waits.
	chRetryInterval = 20 * time.Millisecond
	// chRetryMaxAttempts bounds the fallback timer to about 6 s (the base
	// view timeout); when it ends the waiting vote is dropped.
	chRetryMaxAttempts = 300
)

// committedHeadState is the engine's committed-head rule state. Guarded by
// the engine mutex.
type committedHeadState struct {
	chain CommittedChainReader
	// parents/parentsFIFO: hash-bound parent links from the header known,
	// checked and imported notices, kept in a window of chParentWindow.
	parents     map[types.Hash]types.Hash
	parentsFIFO []types.Hash
	// aboveMarker: the block of the committed QC the restart verified
	// (condition 7) or, on profile 1, of a later one; a floor under the marker
	// until the marker is at its height or above. aboveView stays after that.
	aboveMarker types.Hash
	aboveView   ViewNumber
	aboveOwn    ViewNumber // of the commit aboveMarker itself; aboveView is the highest one seen
	aboveWalk   lineWalk
	// waiting: the verified commits below aboveMarker whose link is not known yet.
	waiting waitingCommits
	// forked: a verified commit found beside the chain of another one.
	forked types.Hash
	// fork: the two commits of forked, and the halt they lead to (found_fork.go).
	fork foundFork
	// pulled: the blocks of the last pull (pulled_blocks.go).
	pulled pulledBlocks
	// cover: the view the marker counts with; snapshot: the certificate a member joined
	// with; unknown: a commit that waits for such a view (marker_view.go).
	cover    markerCover
	snapshot snapshotCommit
	unknown  unknownMarker
	// keptFull: the log has said that the list on disk is full (kept_commits.go).
	keptFull bool
	// commits: the views of the verified commits noted last.
	commits notedCommits
	// later: the commits against the certificates of later views (later_certificate.go).
	later laterCertificates
	// heard is the highest CommitQC verified while running (lastForRecord).
	heard QuorumCertificate
	// holdSaid is when the log last named the commit that the votes wait for.
	holdSaid time.Time
	// markerSaid is when the log last said that the marker's header is missing.
	markerSaid time.Time
	// gap: a block below the marker whose header is missing while a canonical row
	// names another block than the one asked for.
	gap    types.Hash
	gapNum uint64 // its height
	// links: headers fetched for the walk below the marker (header_links.go).
	links headerLinks
	// slot: the certificate for the record's slot of an undecided commit; refused: commits
	// the chain refused (other_chain.go).
	slot    QuorumCertificate
	refused []types.Hash
	// from: the marker before commits were carried out while another one had no place.
	from    types.Hash
	fromNum uint64
	// fromStart: from is the marker of the last start, when a commit had no place already.
	fromStart bool
	// src: the sources of the committed head on profile 1 (commit_sources.go).
	src commitSources
	// places: how far long ways between two blocks were followed (compareByHeaders).
	places map[types.Hash]downPlace
	// walks: long walks already made, by their lower end (header_walk.go).
	walks map[types.Hash]headerWalk
	// heldCommit: a commit vote whose verdict was wait.
	heldCommit *PrepareQCMsg
	// prepareWait: a Round-1 vote of prepareWaitView saw wait.
	prepareWait     bool
	prepareWaitView ViewNumber
	// The fallback timer: armed, attempts spent in retryView.
	retryArmed    bool
	retryView     ViewNumber
	retryAttempts int
	// abstainView: the view whose wait budget ended; no block-endorsing
	// signature is cast in it any more.
	abstainView ViewNumber
	// The last verdict logged and counted, so a re-check repeats neither.
	noted noteKey
	// This node's own proposal that passed the rule, with its justify
	// block, for the leader's own commit vote.
	ownView    ViewNumber
	ownBlock   types.Hash
	ownJustify types.Hash
}

type noteKey struct {
	view    ViewNumber
	hash    types.Hash
	verdict headVerdict
	site    string
}

// SetCommittedChain installs the committed-chain reader of the vote rule.
// Nil disables the rule. Thread-safe.
func (e *ConsensusEngine) SetCommittedChain(r CommittedChainReader) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ch.chain, e.ch.walks = r, nil
}

// recordCommittedHeadParent keeps a hash-bound parent link for the walk.
// Caller must hold e.mu.
func (e *ConsensusEngine) recordCommittedHeadParent(h, parent types.Hash) {
	if parent == (types.Hash{}) {
		return
	}
	if e.ch.parents == nil {
		e.ch.parents = make(map[types.Hash]types.Hash, chParentWindow)
	}
	if _, ok := e.ch.parents[h]; !ok {
		if len(e.ch.parentsFIFO) >= chParentWindow {
			oldest := e.ch.parentsFIFO[0]
			e.ch.parentsFIFO = e.ch.parentsFIFO[1:]
			delete(e.ch.parents, oldest)
		}
		e.ch.parentsFIFO = append(e.ch.parentsFIFO, h)
	}
	e.ch.parents[h] = parent
}

// headParent is h's parent from the engine's own links.
func (e *ConsensusEngine) headParent(h types.Hash) (types.Hash, bool) {
	if p, ok := e.importedParents[h]; ok && p != (types.Hash{}) {
		return p, true
	}
	if p, ok := e.ch.parents[h]; ok && p != (types.Hash{}) {
		return p, true
	}
	return types.Hash{}, false
}

// headParentOrStored is headParent falling back to the stored header.
func (e *ConsensusEngine) headParentOrStored(h types.Hash) (types.Hash, bool) {
	if p, ok := e.headParent(h); ok {
		return p, true
	}
	if _, p, ok := e.ch.chain.HeaderInfo(h); ok && p != (types.Hash{}) {
		return p, true
	}
	return types.Hash{}, false
}

// committedHead resolves C: the marker, or aboveMarker while the marker is below
// it. On profile 1 the verdict is wait after an alarm. have is false only on a
// chain at genesis with no marker. Caller must hold e.mu.
func (e *ConsensusEngine) committedHead() (num uint64, hash types.Hash, have bool, v headVerdict) {
	num, hash, present, err := e.readMarker()
	if e.profile1() {
		if err != nil {
			e.reportSource(&e.ch.src.markerErr, err.Error(), "err", err)
			num, hash, present = 0, types.Hash{}, false
		} else {
			e.ch.src.markerErr = ""
		}
		if !e.sourceOfCommits(present, err != nil) {
			return 0, types.Hash{}, false, headWait
		}
	} else if err != nil {
		log.Warn("hotstuff: committed head unreadable, the vote waits", "err", err)
		return 0, types.Hash{}, false, headWait
	}
	if !e.profile1() && !present && e.ch.aboveMarker == (types.Hash{}) {
		atGenesis, gerr := e.ch.chain.AtGenesis()
		if gerr != nil || !atGenesis {
			// Condition 3: a missing marker on a chain with blocks is no
			// pass; neither is an unreadable chain. A commit QC the restart
			// verified stands in for it (ruling 7: C is the higher verified
			// of the marker and the record's CommitQC), below.
			return 0, types.Hash{}, false, headWait
		}
	}
	var (
		rc    = e.ch.aboveMarker
		n     uint64
		found bool
	)
	if rc != (types.Hash{}) {
		if n, _, found = e.headerOrLink(rc); present && (rc == hash || found && n <= num) {
			// The marker is at its height or above. It is the marker or its
			// ancestor, or it stays known: its height proves nothing.
			v := headAllow
			if rc != hash {
				v = e.ancestorOfCommitted(rc, n, num, hash)
			}
			if e.profile1() && v == headRefuse {
				e.noteForkedCommit(rc, n, hash, hash)
				return num, hash, present, headWait
			}
			if e.profile1() && v == headWait {
				// Its link takes more headers than one check reads, or, below the
				// first canonical row of a member that joined from a snapshot,
				// nothing shows it. The marker is a verified commit
				// too and the higher one, so the votes are held against it.
				e.ch.waiting.add(waitingCommit{hash: rc, view: e.ch.aboveOwn, walk: e.ch.aboveWalk})
			}
			rc, e.ch.aboveMarker = types.Hash{}, types.Hash{}
		} else if present && e.profile1() && e.passedByMarker(rc, e.ch.aboveOwn) {
			e.ch.waiting.add(waitingCommit{hash: rc, view: e.ch.aboveOwn, walk: e.ch.aboveWalk, late: true})
			rc, e.ch.aboveMarker = types.Hash{}, types.Hash{}
		} else if !found && present && e.profile1() && e.ch.src.stored == rc && len(e.ch.waiting.list) == 0 && e.leadsTo(hash, rc) {
			// Committed below the marker. While other commits wait for their link, this
			// one holds the votes for them too.
			if e.ch.src.storedErr != "" {
				e.ch.src.storedErr = ""
				log.Info("hotstuff: the verified commit without its header is below the committed head, it holds no vote", "block", rc, "marker", hash)
			}
			rc, e.ch.aboveMarker = types.Hash{}, types.Hash{}
		}
	}
	if e.profile1() {
		e.settleWaitingCommits(num, hash, present)
		e.askLater(false)
		if e.ch.forked != (types.Hash{}) || e.ch.aboveMarker != rc {
			return num, hash, present, headWait // the next check begins with the new one
		}
	}
	if rc != (types.Hash{}) {
		if !found {
			if e.ch.src.stored == rc {
				e.reportSource(&e.ch.src.storedErr, rc.Hex(), "err", "the header of the verified commit is missing", "block", rc)
			}
			return 0, rc, false, headWait
		}
		if e.ch.src.stored == rc {
			e.ch.src.storedErr = ""
		}
		return n, rc, true, headAllow
	}
	return num, hash, present, headAllow
}

// leadsTo reports whether one of the first maxLeadsTo parents of h is anc, whose
// own header need not be here. Caller must hold e.mu.
func (e *ConsensusEngine) leadsTo(h, anc types.Hash) bool {
	for range maxLeadsTo {
		p, ok := e.parentForWalk(h)
		if !ok || p == anc {
			return ok
		}
		h = p
	}
	return false
}

// checkCommittedHead is the verdict for blockHash against C, with C's
// height and hash for the log. Caller must hold e.mu.
func (e *ConsensusEngine) checkCommittedHead(blockHash types.Hash) (headVerdict, uint64, types.Hash) {
	if e.ch.chain == nil {
		return headAllow, 0, types.Hash{}
	}
	v, num, hash := e.checkHighestCommit(blockHash)
	if v == headAllow {
		if c, held := e.heldByLower(blockHash); held {
			return headWait, 0, c
		}
		// Asked anew in each check, against the marker of now: that a lower commit was
		// carried out does not close the gap above it.
		if e.gapBelowHighest() {
			return headWait, 0, e.ch.aboveMarker
		}
		if c, held := e.heldByLater(blockHash); held {
			return headWait, 0, c
		}
	}
	return v, num, hash
}

// checkHighestCommit is checkCommittedHead for the highest commit alone. Caller must hold
// e.mu.
func (e *ConsensusEngine) checkHighestCommit(blockHash types.Hash) (headVerdict, uint64, types.Hash) {
	cNum, cHash, have, v := e.committedHead()
	if v != headAllow {
		if rc := e.ch.aboveMarker; e.profile1() && cHash == rc && rc != (types.Hash{}) &&
			e.shownToExtend(blockHash, rc) {
			v = headAllow
		}
		return v, cNum, cHash
	}
	if !have || blockHash == cHash {
		return headAllow, cNum, cHash
	}
	// Phase 1: the engine's links until C shows up as a parent or a stored
	// header gives a height.
	cur, steps := blockHash, uint64(0)
	for {
		p, known := e.headParent(cur)
		if !known {
			break
		}
		if p == cHash {
			return headAllow, cNum, cHash
		}
		cur, steps = p, steps+1
		if steps > chMaxWalk {
			return headWait, cNum, cHash
		}
	}
	num, parent, found := e.ch.chain.HeaderInfo(cur)
	if !found {
		return headWait, cNum, cHash
	}
	blockHeight := num + steps
	if blockHeight <= cNum {
		// At or below C's height the block must be C's ancestor there.
		return e.ancestorOfCommitted(blockHash, blockHeight, cNum, cHash), cNum, cHash
	}
	if num <= cNum {
		// The walk crossed C's height on a block other than C.
		return headRefuse, cNum, cHash
	}
	// Phase 2: heights are known from here; walk down to C's height.
	if e.profile1() {
		switch at, known := e.ancestorAt(cur, num, cHash, cNum); {
		case !known:
			return headWait, cNum, cHash
		case at == cHash:
			return headAllow, cNum, cHash
		default:
			return headRefuse, cNum, cHash
		}
	}
	for num > cNum+1 {
		if steps++; steps > chMaxWalk {
			return headWait, cNum, cHash
		}
		cur, num = parent, num-1
		p, ok := e.headParentOrStored(cur)
		if !ok {
			return headWait, cNum, cHash
		}
		parent = p
	}
	if parent == cHash {
		return headAllow, cNum, cHash
	}
	return headRefuse, cNum, cHash
}

// shownToExtend reports whether the known links lead from h to a above the marker, where
// the walk ends. Caller must hold e.mu.
func (e *ConsensusEngine) shownToExtend(h, a types.Hash) bool {
	marker := e.canonicalHeadHash()
	for steps := 0; steps <= chMaxWalk; steps++ {
		if h == a {
			return true
		}
		if h == marker {
			return false
		}
		p, ok := e.headParentOrStored(h)
		if !ok {
			return false
		}
		h = p
	}
	return false
}

// ancestorOfCommitted decides a block at height n <= C's height: allow when
// it is C's ancestor at n. On profile 1 C's own headers decide (belowOnChain).
// Elsewhere the canonical row answers when present (it is the committed chain
// below the marker); without it (rows above a lowered marker are truncated) C's
// own ancestry is walked down to n. Caller must hold e.mu.
func (e *ConsensusEngine) ancestorOfCommitted(blockHash types.Hash, n, cNum uint64, cHash types.Hash) headVerdict {
	if n == cNum {
		return headRefuse // blockHash != C was checked by the caller
	}
	if e.profile1() {
		v, _ := e.belowOnChain(blockHash, n, cHash, cNum)
		return v
	}
	if ch, ok := e.ch.chain.CanonicalHash(n); ok && cHash == e.canonicalHeadHash() {
		if ch == blockHash {
			return headAllow
		}
		return headRefuse
	}
	cur := cHash
	for num := cNum; num > n; num-- {
		if cNum-num > chMaxWalk {
			return headWait
		}
		p, ok := e.headParentOrStored(cur)
		if !ok {
			return headWait
		}
		cur = p
	}
	if cur == blockHash {
		return headAllow
	}
	return headRefuse
}

// canonicalHeadHash is the marker's hash (the head of the canonical table),
// or zero when it cannot be read. Caller must hold e.mu.
func (e *ConsensusEngine) canonicalHeadHash() types.Hash {
	_, h, present, err := e.readMarker()
	if err != nil || !present {
		return types.Hash{}
	}
	return h
}

// committedHeadVerdict is checkCommittedHead for a vote site: a view whose
// wait budget ended abstains, and refuse and wait are logged and counted
// apart (condition 4), once per view, block and site. Caller must hold e.mu.
func (e *ConsensusEngine) committedHeadVerdict(view ViewNumber, blockHash types.Hash, site string) headVerdict {
	if e.ch.chain == nil {
		return headAllow
	}
	if e.ch.abstainView != 0 && e.ch.abstainView == view {
		return headRefuse
	}
	v, cNum, cHash := e.checkCommittedHead(blockHash)
	if v == headAllow {
		return v
	}
	key := noteKey{view: view, hash: blockHash, verdict: v, site: site}
	if e.ch.noted == key {
		return v
	}
	e.ch.noted = key
	if v == headRefuse {
		metricCommittedHeadRefused.Inc()
		log.Warn("hotstuff vote REFUSED: block does not extend this node's committed head",
			"site", site, "view", view, "blockHash", blockHash, "committedNumber", cNum, "committedHash", cHash)
	} else {
		metricCommittedHeadWait.Inc()
		log.Info("hotstuff vote waits: ancestry to the committed head is not resolved",
			"site", site, "view", view, "blockHash", blockHash, "committedNumber", cNum, "committedHash", cHash)
	}
	return v
}

// committedHeadAllowsPrepare is the rule for the Round-1 vote paths: true
// only on allow; a wait arms the re-check. Caller must hold e.mu.
func (e *ConsensusEngine) committedHeadAllowsPrepare(view ViewNumber, blockHash types.Hash) bool {
	v := e.committedHeadVerdict(view, blockHash, "prepare")
	if v == headWait && e.isMember() {
		e.ch.prepareWait, e.ch.prepareWaitView = true, view
		e.armCommittedHeadRetry(view)
	}
	return v == headAllow
}

// committedHeadAllowsOwn is the rule for the leader's own block (proposal
// and own commit vote). The own block's parent link may not be recorded
// yet off profile 1; the block was built on its justify block (the lock at
// proposal time, which the proposal path checks against the parent when it
// is known), so the verdict of that block stands in then. Nothing is held
// for the leader: a wait drops the signature (the view times out). Caller
// must hold e.mu.
func (e *ConsensusEngine) committedHeadAllowsOwn(view ViewNumber, blockHash, justifyBlock types.Hash, site string) bool {
	if e.ch.chain == nil {
		return true
	}
	target := blockHash
	if _, known := e.headParentOrStored(blockHash); !known && justifyBlock != (types.Hash{}) {
		target = justifyBlock
	}
	ok := e.committedHeadVerdict(view, target, site) == headAllow
	if ok && site == "propose" {
		e.ch.ownView, e.ch.ownBlock, e.ch.ownJustify = view, blockHash, justifyBlock
	}
	return ok
}

// ownJustifyBlock is the justify block of this node's own proposal of
// blockHash in view, if it proposed it. Caller must hold e.mu.
func (e *ConsensusEngine) ownJustifyBlock(view ViewNumber, blockHash types.Hash) types.Hash {
	if e.ch.ownView == view && e.ch.ownBlock == blockHash {
		return e.ch.ownJustify
	}
	return types.Hash{}
}

// holdCommittedHeadCommit holds a commit vote whose verdict was wait.
// Caller must hold e.mu.
func (e *ConsensusEngine) holdCommittedHeadCommit(pqc *PrepareQCMsg) {
	held := *pqc
	e.ch.heldCommit = &held
	metricCommittedHeadHeld.Inc()
	if e.profile1() {
		// Only the vote waits. The PrepareQC is verified and counts for the lock, and for what a
		// Timeout carries, at once.
		_, _ = e.adoptQC(&held.QC, adoptSrc{name: "prepareqc-committed-head-held", carrierView: held.View, quiet: true})
	}
	log.Info("hotstuff commit vote held: ancestry to the committed head not known yet, re-checking",
		"view", pqc.View, "blockHash", pqc.BlockHash)
	e.armCommittedHeadRetry(pqc.View)
}

// armCommittedHeadRetry schedules one fallback re-check for view unless one
// is pending. When view's budget is spent the waiting votes are dropped
// (condition 2). Caller must hold e.mu.
func (e *ConsensusEngine) armCommittedHeadRetry(view ViewNumber) {
	if e.ch.retryView != view {
		e.ch.retryView, e.ch.retryAttempts = view, 0
	}
	if e.ch.retryArmed {
		return
	}
	if e.ch.retryAttempts >= chRetryMaxAttempts {
		e.expireCommittedHeadWaits(view)
		return
	}
	e.ch.retryArmed = true
	e.ch.retryAttempts++
	time.AfterFunc(chRetryInterval, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.ch.retryArmed = false
		e.retryCommittedHeadWaits("timer")
		if e.ch.heldCommit != nil || e.ch.prepareWait {
			e.armCommittedHeadRetry(e.roundState.CurrentView())
		}
	})
}

// expireCommittedHeadWaits drops the waiting votes of view and abstains in
// it: the wait budget ended without an allow. Caller must hold e.mu.
func (e *ConsensusEngine) expireCommittedHeadWaits(view ViewNumber) {
	e.ch.abstainView = view
	if h := e.ch.heldCommit; h != nil {
		e.ch.heldCommit = nil
		// The PrepareQC was verified when it was held; it still raises the
		// lock (AM38 item 1). No vote.
		_, _ = e.adoptQC(&h.QC, adoptSrc{name: "prepareqc-committed-head-expired", carrierView: h.View})
	}
	e.ch.prepareWait = false
	metricCommittedHeadExpired.Inc()
	log.Warn("hotstuff: committed-head wait budget ended, abstaining in this view", "view", view)
}

// RecheckCommittedHeadWaits re-evaluates waiting votes after this node's
// committed head advanced (the service calls it once CommitToCanonical
// lands). Thread-safe.
func (e *ConsensusEngine) RecheckCommittedHeadWaits() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.retryCommittedHeadWaits("committed")
}

// dropCommittedHeadWaitsOnViewChange drops the waits of views left behind.
// Caller must hold e.mu.
func (e *ConsensusEngine) dropCommittedHeadWaitsOnViewChange(newView ViewNumber) {
	if h := e.ch.heldCommit; h != nil && h.View < newView {
		e.ch.heldCommit = nil
		log.Info("hotstuff held commit vote dropped: view changed",
			"view", h.View, "blockHash", h.BlockHash, "newView", newView)
	}
	if e.ch.prepareWait && e.ch.prepareWaitView < newView {
		e.ch.prepareWait = false
	}
}

// retryCommittedHeadWaits re-evaluates the waiting votes. A held commit
// vote whose verdict is now allow re-enters processPrepareQC, so every
// check of an immediate vote runs again; a refuse drops it. A Round-1 wait
// re-runs the ordinary Round-1 paths. Caller must hold e.mu.
func (e *ConsensusEngine) retryCommittedHeadWaits(trigger string) {
	if e.ch.chain == nil {
		return
	}
	view := e.roundState.CurrentView()
	if h := e.ch.heldCommit; h != nil {
		switch {
		case h.View != view:
			e.ch.heldCommit = nil
		case e.ch.abstainView == view:
			e.ch.heldCommit = nil
		default:
			v, _, _ := e.checkCommittedHead(h.BlockHash)
			switch v {
			case headRefuse:
				e.ch.heldCommit = nil
				_ = e.committedHeadVerdict(view, h.BlockHash, "commit-held")
				_, _ = e.adoptQC(&h.QC, adoptSrc{name: "prepareqc-committed-head-refused", carrierView: h.View})
			case headAllow:
				e.ch.heldCommit = nil
				metricCommittedHeadReleased.Inc()
				log.Info("hotstuff held commit vote: ancestry resolved, re-evaluating",
					"view", view, "blockHash", h.BlockHash, "trigger", trigger)
				if err := e.processPrepareQC(h, msgTiming{}); err != nil {
					log.Debug("hotstuff held commit vote release failed", "view", view, "err", err)
				}
			}
		}
	}
	if e.ch.prepareWait {
		if e.ch.prepareWaitView != view || e.roundState.HasVotedInView(view) || e.ch.abstainView == view {
			e.ch.prepareWait = false
			return
		}
		pending, ok := e.pendingProposals[view]
		if !ok {
			e.ch.prepareWait = false
			return
		}
		if v, _, _ := e.checkCommittedHead(pending); v == headWait {
			return
		}
		e.ch.prepareWait = false // a fresh wait below sets it again
		if _, err := e.tryStandingVote(view); err != nil {
			log.Debug("hotstuff waiting prepare vote failed", "view", view, "trigger", trigger, "err", err)
		}
	}
}

// ErrRestartCommittedConflictsMarker: the committed QC the restart verified
// and the HotStuffCommittedHead marker name blocks on different chains. Both
// are verified commit evidence, so this is a safety failure upstream (or a
// damaged store); the start is refused.
var ErrRestartCommittedConflictsMarker = errors.New("hotstuff: the verified committed QC of the restart record conflicts with the committed-head marker; refusing to start")

// checkRestartCommittedAgainstMarkerLocked refuses a verified restart C that
// does not lie on the marker's chain: above the marker it must extend it, at
// the marker's height it must be it, below it must be its ancestor. A side
// that cannot be decided from the stored headers (missing header, walk past
// chMaxWalk) passes here; the vote rule takes the higher of the two. Every outcome is
// logged once per start, so an operator can tell a checked pass from one
// that could not be decided. source names where C came from. Caller must
// hold e.mu.
func (e *ConsensusEngine) checkRestartCommittedAgainstMarkerLocked(qc *QuorumCertificate, source string) error {
	if e.ch.chain == nil || qc == nil || qc.View == 0 {
		return nil
	}
	if qc.BlockHash == (types.Hash{}) {
		log.Warn("hotstuff: restart committed QC names no block; not checked against the committed-head marker",
			"committedView", qc.View)
		return nil
	}
	log.Info("hotstuff: restart committed QC verified; checking it against the committed-head marker",
		"committedView", qc.View, "committedBlock", qc.BlockHash, "source", source)
	undecided := func(reason string, extra ...interface{}) error {
		log.Warn("hotstuff: restart committed QC not checked against the committed-head marker; "+
			"the vote rule takes the higher of the two; while the header of this one is missing, a vote waits unless its block is shown to extend it", append([]interface{}{"reason", reason,
			"committedView", qc.View, "committedBlock", qc.BlockHash}, extra...)...)
		return nil
	}
	mNum, mHash, present, err := e.readMarker()
	if err != nil {
		return undecided("marker-unreadable", "err", err)
	}
	if !present {
		log.Info("hotstuff: no committed-head marker stored; restart committed QC accepted as is",
			"committedView", qc.View, "committedBlock", qc.BlockHash)
		return nil
	}
	if mHash == qc.BlockHash {
		log.Info("hotstuff: restart committed QC names the committed-head marker",
			"committedView", qc.View, "marker", mHash, "markerNumber", mNum)
		return nil
	}
	cNum, _, found := e.ch.chain.HeaderInfo(qc.BlockHash)
	if !found {
		return undecided("committed-header-missing", "marker", mHash, "markerNumber", mNum)
	}
	hi, hiNum, lo, loNum := qc.BlockHash, cNum, mHash, mNum
	if cNum < mNum {
		hi, hiNum, lo, loNum = mHash, mNum, qc.BlockHash, cNum
	}
	cur := hi
	// On profile 1 this walk has no bound: it runs once, before the engine does.
	p1 := e.profile1()
	if p1 && e.canonicalAt(hi, hiNum) && e.canonicalAt(lo, loNum) {
		cur, hiNum = lo, loNum
	}
	for n := hiNum; n > loNum; n-- {
		if !p1 && hiNum-n > chMaxWalk {
			return undecided("walk-limit", "committedNumber", cNum, "marker", mHash, "markerNumber", mNum,
				"maxWalk", chMaxWalk)
		}
		_, p, ok := e.ch.chain.HeaderInfo(cur)
		if !ok {
			return undecided("ancestor-header-missing", "committedNumber", cNum, "marker", mHash,
				"markerNumber", mNum, "missing", cur, "missingNumber", n)
		}
		cur = p
	}
	if cur == lo {
		log.Info("hotstuff: restart committed QC is on the committed-head marker's chain",
			"committedView", qc.View, "committedNumber", cNum, "marker", mHash, "markerNumber", mNum)
		return nil
	}
	log.Error("hotstuff: verified restart committed QC and the committed-head marker are on different chains",
		"committedView", qc.View, "committedBlock", qc.BlockHash, "committedNumber", cNum,
		"marker", mHash, "markerNumber", mNum)
	return fmt.Errorf("%w: committed QC view %d block %x (number %d), marker %x (number %d)",
		ErrRestartCommittedConflictsMarker, qc.View, qc.BlockHash, cNum, mHash, mNum)
}

// noteRestartCommitted records the committed QC the restart verified as a
// floor under the marker (condition 7). Caller must hold e.mu.
func (e *ConsensusEngine) noteRestartCommitted(qc *QuorumCertificate) {
	if qc == nil || qc.View == 0 || qc.BlockHash == (types.Hash{}) {
		return
	}
	if !e.profile1() {
		e.ch.aboveMarker = qc.BlockHash
		return
	}
	e.ch.src.stored = qc.BlockHash
	e.noteSource(qc)
}

// noteCommitted does the same for a commit of the running node. Profile 1 only.
// Caller must hold e.mu.
func (e *ConsensusEngine) noteCommitted(qc *QuorumCertificate) {
	if !e.profile1() || qc == nil || qc.View == 0 || qc.BlockHash == (types.Hash{}) {
		return
	}
	e.noteAbstentionCommitLocked(qc)
	if e.ch.chain != nil && e.ch.src.known.view == 0 {
		e.committedHead() // did the member wait for this one?
	}
	e.noteSource(qc)
	if e.ch.chain != nil {
		e.committedHead() // compares it now, not at the next vote
	}
}

// DBCommittedChain reads the committed chain from the chain database: the
// QC-backed HotStuffCommittedHead marker, the header and canonical tables.
type DBCommittedChain struct {
	ctx context.Context
	db  kv.RoDB
}

// NewDBCommittedChain returns a CommittedChainReader over db.
func NewDBCommittedChain(ctx context.Context, db kv.RoDB) *DBCommittedChain {
	return &DBCommittedChain{ctx: ctx, db: db}
}

var errCommittedHeadHeaderMissing = errors.New("committed-head marker names a block whose header is not stored")

// errMarkerUnreadable: the read of the marker failed, or it is no hash. Other
// chains than profile 1 take what the plain reader makes of it (readMarker).
var errMarkerUnreadable = errors.New("committed-head marker is not readable")

// errMarkerNotRead comes with errMarkerUnreadable where the database failed: what the marker
// holds is not known then.
var errMarkerNotRead = errors.New("the read failed")

// markerIsDamaged reports whether the marker was read and names no block with a header here.
func markerIsDamaged(err error) bool {
	return errors.Is(err, errCommittedHeadHeaderMissing) || errors.Is(err, errMarkerUnreadable) && !errors.Is(err, errMarkerNotRead)
}

// CommittedHead implements CommittedChainReader.
func (c *DBCommittedChain) CommittedHead() (number uint64, hash types.Hash, present bool, err error) {
	err = c.db.View(c.ctx, func(tx kv.Tx) error {
		raw, rerr := rawdb.ReadHotStuffCommittedHeadRaw(tx)
		if rerr != nil {
			return fmt.Errorf("%w: %w: %v", errMarkerUnreadable, errMarkerNotRead, rerr)
		}
		h := types.BytesToHash(raw)
		if h == (types.Hash{}) {
			if len(raw) != 0 {
				return fmt.Errorf("%w: %d zero bytes", errMarkerUnreadable, len(raw))
			}
			return nil
		}
		present, hash = true, h
		n := rawdb.ReadHeaderNumber(tx, h)
		if n == nil {
			return fmt.Errorf("%w: %x", errCommittedHeadHeaderMissing, h)
		}
		number = *n
		if len(raw) != types.HashLength {
			return fmt.Errorf("%w: %d bytes", errMarkerUnreadable, len(raw))
		}
		return nil
	})
	return number, hash, present, err
}

// AtGenesis implements CommittedChainReader: no canonical block at height
// one and the head block is genesis (or unset). Both move only with a
// commit on a leader-driven chain (CommitToCanonicalWith, a snapshot join's
// pivot), so blocks stored but not committed keep a fresh chain at genesis,
// while a chain that committed anything, a snapshot-joined one included,
// is not.
func (c *DBCommittedChain) AtGenesis() (bool, error) {
	atGenesis := false
	err := c.db.View(c.ctx, func(tx kv.Tx) error {
		one, err := rawdb.ReadCanonicalHash(tx, 1)
		if err != nil {
			return err
		}
		if one != (types.Hash{}) {
			return nil
		}
		if h := rawdb.ReadHeadBlockHash(tx); h != (types.Hash{}) {
			if n := rawdb.ReadHeaderNumber(tx, h); n == nil || *n > 0 {
				return nil
			}
		}
		atGenesis = true
		return nil
	})
	return atGenesis, err
}

// HeaderInfo implements CommittedChainReader.
func (c *DBCommittedChain) HeaderInfo(hash types.Hash) (number uint64, parent types.Hash, ok bool) {
	_ = c.db.View(c.ctx, func(tx kv.Tx) error {
		n := rawdb.ReadHeaderNumber(tx, hash)
		if n == nil {
			return nil
		}
		hdr := rawdb.ReadHeader(tx, hash, *n)
		if hdr == nil {
			return nil
		}
		number, parent, ok = *n, hdr.ParentHash, true
		return nil
	})
	return number, parent, ok
}

// headerExtraReader is a CommittedChainReader that knows the CommitQC of an ancestor in a
// profile 1 header.
type headerExtraReader interface {
	HeaderCommit(hash types.Hash) *QuorumCertificate
}

// HeaderCommit is the certificate in the profile 1 header of hash, not verified, nil if
// there is none.
func (c *DBCommittedChain) HeaderCommit(hash types.Hash) *QuorumCertificate {
	_, qc := c.headerExtra(hash)
	return qc
}

func (c *DBCommittedChain) headerExtra(hash types.Hash) (view ViewNumber, qc *QuorumCertificate) {
	_ = c.db.View(c.ctx, func(tx kv.Tx) error {
		if n := rawdb.ReadHeaderNumber(tx, hash); n != nil {
			if hdr := rawdb.ReadHeader(tx, hash, *n); hdr != nil {
				if v, q, _, err := decodeProfile1Extra(hdr.Extra); err == nil {
					view, qc = v, q
				}
			}
		}
		return nil
	})
	return view, qc
}

// CanonicalHash implements CommittedChainReader.
func (c *DBCommittedChain) CanonicalHash(number uint64) (types.Hash, bool) {
	var h types.Hash
	_ = c.db.View(c.ctx, func(tx kv.Tx) error {
		ch, err := rawdb.ReadCanonicalHash(tx, number)
		if err == nil {
			h = ch
		}
		return nil
	})
	return h, h != (types.Hash{})
}
