// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	gosync "sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/log"
)

// A block is named when its hash stands in the first signed proposal of a view,
// in a verified certificate, in this member's journal, or as the parent of a
// block that a certificate names, and so on down (nameParent). A pushed or
// gossiped block that is not named is executed (vote check and import alike) if
// it is the first one of its view and the view is near, and one such block at a
// time. Every other one waits here until it is named, or is dropped and fetched
// by hash then. Named blocks do not wait here. Voting is not touched.

// BlockNamer is implemented by a consensus layer that knows which blocks were
// named (profile 1). None of its methods may block on the engine.
type BlockNamer interface {
	HeaderViewGate
	// NamedBlock reports whether a signed proposal, a verified certificate or
	// this member's journal named the block.
	NamedBlock(hash types.Hash) bool
	// CertifiedBlock reports whether a verified certificate named the block.
	CertifiedBlock(hash types.Hash) bool
	// ProposedIn returns the last view in which a signed proposal, or this
	// member's journal, named the block; false: none did.
	ProposedIn(hash types.Hash) (view uint64, ok bool)
	// NearViews returns this member's view and the last view of the tenure
	// after its own; first is 0 while the view is not known. With last below
	// first no block runs without a name.
	NearViews() (first, last uint64)
	// CheckBlockSeal checks the seal and the leader of a header's view.
	CheckBlockSeal(h block.IHeader) error
	// WatchNamedBlocks has changed called, without a lock held, after a block
	// was named or the view moved; false: it never will be.
	WatchNamedBlocks(changed func()) bool
}

// AppliedBlockListener is implemented by a BlockNamer that waits for blocks to
// be executed. The call must not block.
type AppliedBlockListener interface {
	NotifyBlockApplied(hash types.Hash)
}

// blockHeaderChecker is the chain's check of a header against its parent.
type blockHeaderChecker interface {
	CheckBlockHeader(h block.IHeader) error
}

var _ blockHeaderChecker = (*internal.BlockChain)(nil)

const (
	// maxWaitingPerView and maxWaitingBlocks bound the bodies that wait.
	maxWaitingPerView = 2
	maxWaitingBlocks  = 16
	// waitingBehind is how many views back a waiting body is kept: a block
	// proposed again after a timeout has the view it was built in.
	waitingBehind = 16
	// maxDroppedHashes bounds the hashes of dropped bodies that are fetched as
	// soon as they are named. The engine's own request covers one forgotten.
	maxDroppedHashes = 256
	// parentRetry is how often a waiting block is tried again whose parent was
	// unknown; an import on a road that does not wake the gate is found so.
	parentRetry = 100 * time.Millisecond
)

var (
	unnamedWaiting = promauto.NewCounter(prometheus.CounterOpts{
		Name: "n42_sync_unnamed_blocks_waiting_total",
		Help: "Blocks without a name that did not run at once.",
	})
	unnamedDropped = promauto.NewCounter(prometheus.CounterOpts{
		Name: "n42_sync_unnamed_blocks_dropped_total",
		Help: "Bodies of blocks without a name that were dropped for want of room.",
	})
)

type waitingBlock struct {
	blk    *block.Block
	hash   types.Hash
	view   uint64
	round  uint64 // the round in which its header could not be judged
	orphan bool   // the parent was missing then, or a local read failed
}

// unnamedGate decides which blocks without a name are executed. mu is held for
// bookkeeping only: every call out of the gate is made without it.
type unnamedGate struct {
	ctx   context.Context // when it is done the gate starts nothing more
	names BlockNamer
	check func(block.IHeader) error // against the parent
	fits  func(*block.Block) bool   // the body is the one of the header
	// run executes blk; it returns when check and import are done. runNamed is
	// the same for named blocks, parents first.
	run      func(blk *block.Block)
	runNamed func(blks []*block.Block)
	fetch    func(hash types.Hash)
	now      func() time.Time

	away *gaveWay // blocks that never got here, by hash; nil: none are noted

	pairs sealPairs

	mu      gosync.Mutex
	waiting []*waitingBlock       // in order of arrival
	places  map[uint64]types.Hash // the unnamed block executed for a near view
	slot    types.Hash            // the unnamed block being executed, if any
	dropped []types.Hash
	taken   map[types.Hash]int // bodies on the way from here to the import
	parents parentNames
	wanted  []*wantedParent
	round   uint64
	timer   bool

	// The import lock does not serve in order. So that no block waits there for
	// two unnamed ones, the next unnamed one starts only when every import that
	// stood there as the last one ended is done.
	turns  map[uint64]struct{} // imports at the lock or behind it
	turn   uint64
	before uint64 // the turns up to this one go first
}

// enter is called by every import before the import lock, and the function it
// returns after it.
func (g *unnamedGate) enter() (leave func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.turn++
	turn := g.turn
	if g.turns == nil {
		g.turns = make(map[uint64]struct{})
	}
	g.turns[turn] = struct{}{}
	return func() {
		g.mu.Lock()
		delete(g.turns, turn)
		last := turn <= g.before && !g.othersFirstLocked()
		g.mu.Unlock()
		if last {
			g.changed()
		}
	}
}

func (g *unnamedGate) othersFirstLocked() bool {
	for turn := range g.turns {
		if turn <= g.before {
			return true
		}
	}
	return false
}

// hold takes a block that came in without a request and is not stored. False:
// the block is named, its body fits, and the caller goes on with it. True: the
// gate has dealt with it: it was executed, waits, or was dropped.
func (g *unnamedGate) hold(blk *block.Block) bool {
	hdr, ok := blk.Header().(*block.Header)
	if !ok {
		return !g.fits(blk)
	}
	view, ok := g.names.HeaderView(hdr)
	if !ok {
		return !g.fits(blk)
	}
	hash := blk.Hash()
	first, _ := g.names.NearViews()
	if g.known(hash) && !g.named(hash) {
		return true // another copy
	}
	sealed := g.names.CheckBlockSeal(hdr)
	if sealed != nil {
		// Named or not: it is not executed and names nothing.
		log.Debug("sync: block dropped, seal or leader wrong", "number", blk.Number64(), "hash", hash, "err", sealed)
		return true
	}
	g.pairs.note(view, hdr, first, g.now())
	if !g.fits(blk) {
		// It would keep the true body out, or take its place. That one is
		// fetched once the block is named.
		g.mu.Lock()
		if g.indexLocked(hash) < 0 {
			g.noteDroppedLocked(hash)
		}
		g.mu.Unlock()
		g.wakeNamed() // it may have been named meanwhile
		return true
	}
	if g.named(hash) {
		// Its waiting ancestors go first.
		g.runTaken(g.takeNamed(blk))
		return false
	}
	g.park(&waitingBlock{blk: blk, hash: hash, view: view}, first)
	g.wakeNamed() // it may have been named meanwhile
	g.nextRound()
	g.runFree()
	g.mu.Lock()
	// A second copy finds the first one in the slot, about to run.
	waits := g.indexLocked(hash) >= 0 && g.slot != hash
	g.mu.Unlock()
	if waits {
		unnamedWaiting.Inc()
		log.Debug("sync: a block without a name waits", "number", blk.Number64(), "hash", hash, "view", view)
	}
	return true
}

// known reports whether the block waits, runs, or had its turn.
func (g *unnamedGate) known(hash types.Hash) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.slot == hash || g.indexLocked(hash) >= 0 {
		return true
	}
	for _, h := range g.places {
		if h == hash {
			return true
		}
	}
	return false
}

func (g *unnamedGate) indexLocked(hash types.Hash) int {
	return slices.IndexFunc(g.waiting, func(w *waitingBlock) bool { return w.hash == hash })
}

// park lets w wait. When there is no room the body farthest from the current
// view gives way, the higher view first, or w itself. Within a view that has not
// had its execution, w takes the room of the highest block that waits for its
// parent, which leaves room for one that may be able to run.
func (g *unnamedGate) park(w *waitingBlock, current uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.indexLocked(w.hash) >= 0 {
		return
	}
	same, orphan := 0, -1
	for i, o := range g.waiting {
		if o.view != w.view {
			continue
		}
		same++
		if o.orphan && (orphan < 0 || o.blk.Number64().Gt(g.waiting[orphan].blk.Number64())) {
			orphan = i
		}
	}
	if same >= maxWaitingPerView {
		if _, used := g.places[w.view]; used || orphan < 0 {
			g.dropLocked(w)
			return
		}
		g.dropLocked(g.waiting[orphan])
		g.waiting = slices.Delete(g.waiting, orphan, orphan+1)
	}
	g.waiting = append(g.waiting, w)
	g.dropped = slices.DeleteFunc(g.dropped, func(h types.Hash) bool { return h == w.hash }) // it is here again
	if len(g.waiting) <= maxWaitingBlocks {
		return
	}
	far := func(w *waitingBlock) uint64 {
		if w.view < current {
			return current - w.view
		}
		return w.view - current
	}
	out := len(g.waiting) - 1
	for i, o := range g.waiting {
		if a, b := far(o), far(g.waiting[out]); a > b || a == b && o.view > g.waiting[out].view {
			out = i
		}
	}
	g.dropLocked(g.waiting[out])
	g.waiting = slices.Delete(g.waiting, out, out+1)
}

// dropLocked forgets the body and keeps the hash, so that it is fetched as soon
// as it is named. It is no refusal: no other list learns of it.
func (g *unnamedGate) dropLocked(w *waitingBlock) {
	unnamedDropped.Inc()
	g.noteDroppedLocked(w.hash)
}

// wayRank orders the bodies by who gives way: a higher rank to a lower one. The
// view this node is in comes last, then the next view, then the views behind it, the
// nearest last. What is above the next view goes before all of them, the farthest
// first.
func wayRank(view, current uint64) uint64 {
	switch {
	case view <= current:
		if view == current {
			return 0
		}
		return current - view + 1
	case view == current+1:
		return 1
	}
	return math.MaxUint64/2 + min(view-current, math.MaxUint64/2)
}

// yields returns the ranks of the bodies that wait without a name and give way to a
// block of view. The one whose turn it is isn't among them.
func (g *unnamedGate) yields(view uint64) map[types.Hash]uint64 {
	current, _ := g.names.NearViews()
	mine := wayRank(view, current)
	g.mu.Lock()
	ranks := make(map[types.Hash]uint64)
	for _, w := range g.waiting {
		if r := wayRank(w.view, current); r > mine && w.hash != g.slot {
			ranks[w.hash] = r
		}
	}
	g.mu.Unlock()
	maps.DeleteFunc(ranks, func(h types.Hash, _ uint64) bool { return g.named(h) })
	return ranks
}

func (g *unnamedGate) current(view uint64) bool {
	first, _ := g.names.NearViews()
	return first != 0 && first == view
}

// giveWay drops a waiting body for one that goes before it and keeps its hash.
func (g *unnamedGate) giveWay(hash types.Hash) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if i := g.indexLocked(hash); i >= 0 && g.slot != hash {
		g.dropLocked(g.waiting[i])
		g.waiting = slices.Delete(g.waiting, i, i+1)
	}
}

func (g *unnamedGate) noteDroppedLocked(hash types.Hash) {
	if slices.Contains(g.dropped, hash) {
		return
	}
	if len(g.dropped) >= maxDroppedHashes {
		g.dropped = slices.Delete(g.dropped, 0, 1)
	}
	g.dropped = append(g.dropped, hash)
}

// unfinished is told that the unnamed block could not be executed for want of
// an ancestor. It keeps its place and is fetched again once it is named.
func (g *unnamedGate) unfinished(hash types.Hash) {
	g.mu.Lock()
	g.noteDroppedLocked(hash)
	g.mu.Unlock()
	g.wakeNamed()
}

// take gives out the waiting body of a block that somebody asks for by hash.
func (g *unnamedGate) take(hash types.Hash, may func(*block.Block) bool) *block.Block {
	g.mu.Lock()
	i := g.indexLocked(hash)
	if i < 0 {
		g.mu.Unlock()
		return nil
	}
	blk := g.waiting[i].blk
	g.mu.Unlock()
	if !may(blk) {
		return nil
	}
	return g.remove(hash)
}

func (g *unnamedGate) remove(hash types.Hash) *block.Block {
	g.mu.Lock()
	defer g.mu.Unlock()
	i := g.indexLocked(hash)
	if i < 0 {
		return nil
	}
	blk := g.waiting[i].blk
	g.waiting = slices.Delete(g.waiting, i, i+1)
	return blk
}

// claim is remove for a block that runs next: runTaken ends the claim.
func (g *unnamedGate) claim(hash types.Hash) *block.Block {
	g.mu.Lock()
	defer g.mu.Unlock()
	i := g.indexLocked(hash)
	if i < 0 {
		return nil
	}
	blk := g.waiting[i].blk
	g.waiting = slices.Delete(g.waiting, i, i+1)
	g.takeLocked(hash)
	return blk
}

func (g *unnamedGate) takeLocked(hash types.Hash) {
	if g.taken == nil {
		g.taken = make(map[types.Hash]int)
	}
	g.taken[hash]++
}

func (g *unnamedGate) release(hash types.Hash) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.taken[hash]--; g.taken[hash] <= 0 {
		delete(g.taken, hash)
	}
}

// runTaken runs claimed blocks.
func (g *unnamedGate) runTaken(blks []*block.Block) {
	if len(blks) == 0 {
		return
	}
	g.runNamed(blks)
	for _, blk := range blks {
		g.release(blk.Hash())
	}
}

// here reports whether the body waits or is on its way to the import.
func (g *unnamedGate) here(hash types.Hash) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.taken[hash] > 0 || g.slot == hash || g.indexLocked(hash) >= 0
}

// takeNamed passes the name of blk on to its ancestors as far as nameParent
// allows and claims the named ones that wait, the oldest first. A waiting
// copy of blk itself goes too.
func (g *unnamedGate) takeNamed(blk *block.Block) (ancestors []*block.Block) {
	g.remove(blk.Hash())
	for cur := blk; ; {
		if !g.nameParent(cur.Hash(), cur.ParentHash()) && !g.named(cur.ParentHash()) {
			break
		}
		parent := g.claim(cur.ParentHash())
		if parent == nil {
			break
		}
		ancestors = append(ancestors, parent)
		cur = parent
	}
	slices.Reverse(ancestors)
	return ancestors
}

// changed is called after a name, a view or an import that is new. It starts
// what may run now and does not wait for it.
func (g *unnamedGate) changed() {
	if g.ctx.Err() != nil {
		return
	}
	g.mu.Lock()
	idle := len(g.waiting) == 0 && len(g.dropped) == 0 && len(g.wanted) == 0
	g.mu.Unlock()
	if idle && g.away.empty() {
		return
	}
	g.wakeNamed()
	g.nextRound()
	go g.runFree()
}

// nextRound has the parents of the waiting blocks looked for again.
func (g *unnamedGate) nextRound() {
	g.mu.Lock()
	g.round++
	g.mu.Unlock()
}

// wakeNamed starts the waiting blocks that are named by now, each after its
// waiting ancestors, and fetches the dropped ones and the wanted parents. Of the
// blocks that gave way before they got here it fetches the certified ones and those
// that a proposal names whose view isn't over.
func (g *unnamedGate) wakeNamed() {
	g.wakeWanted()
	g.mu.Lock()
	waiting := slices.Clone(g.waiting)
	dropped := slices.Clone(g.dropped)
	g.mu.Unlock()
	// The highest first: it takes its ancestors with it.
	slices.SortStableFunc(waiting, func(a, b *waitingBlock) int {
		return b.blk.Number64().Cmp(a.blk.Number64())
	})
	for _, w := range waiting {
		if !g.named(w.hash) {
			continue
		}
		if g.claim(w.hash) == nil {
			continue // another call has it
		}
		go g.runTaken(append(g.takeNamed(w.blk), w.blk))
	}
	for _, hash := range dropped {
		if !g.named(hash) {
			continue
		}
		g.mu.Lock()
		i := slices.Index(g.dropped, hash)
		if i >= 0 {
			g.dropped = slices.Delete(g.dropped, i, i+1)
		}
		g.mu.Unlock()
		if i >= 0 {
			g.fetch(hash)
		}
	}
	if g.away.empty() {
		return
	}
	first, _ := g.names.NearViews()
	for _, hash := range g.away.take(func(h types.Hash) bool {
		view, proposed := g.names.ProposedIn(h)
		return (g.names.CertifiedBlock(h) || proposed && view >= first) && !g.here(h)
	}) {
		g.fetch(hash)
	}
}

// runFree executes, one after the other, the waiting blocks that may run
// although they have no name. It returns when there is none or when another
// unnamed block is being executed; whoever executes that one goes on here.
func (g *unnamedGate) runFree() {
	for g.ctx.Err() == nil {
		w, round := g.next()
		if w == nil {
			return
		}
		err := g.check(w.blk.Header())
		if g.begin(w, err, round) {
			g.run(w.blk)
			g.letOthersFirst()
			g.nextRound() // it may be the parent of one that waits
		}
		g.end(w.hash)
	}
}

// next picks a block for the unnamed slot, the lowest view first, and takes
// the slot for it. The block goes on waiting until its header is checked, for
// the round that is returned with it.
func (g *unnamedGate) next() (*waitingBlock, uint64) {
	for {
		g.mu.Lock()
		slot := g.slot
		g.mu.Unlock()
		// A block that was named while it runs no longer counts as unnamed.
		if slot != (types.Hash{}) && !g.named(slot) {
			return nil, 0
		}
		first, last := g.names.NearViews()
		if first == 0 {
			return nil, 0
		}
		g.mu.Lock()
		if g.slot != slot {
			g.mu.Unlock()
			continue
		}
		if g.othersFirstLocked() {
			g.mu.Unlock()
			return nil, 0 // the last of them goes on here
		}
		w, round := g.pickLocked(first, last), g.round
		if w != nil {
			g.slot = w.hash
		}
		g.mu.Unlock()
		return w, round
	}
}

func (g *unnamedGate) pickLocked(first, last uint64) (best *waitingBlock) {
	for v := range g.places {
		if v < first {
			delete(g.places, v)
		}
	}
	g.waiting = slices.DeleteFunc(g.waiting, func(w *waitingBlock) bool {
		if w.view < first && first-w.view > waitingBehind {
			g.dropLocked(w)
			return true
		}
		return false
	})
	for _, w := range g.waiting {
		if w.view < first || w.view > last || w.orphan && w.round >= g.round {
			continue
		}
		if _, used := g.places[w.view]; used {
			continue
		}
		if best == nil || w.view < best.view {
			best = w
		}
	}
	return best
}

// begin settles what the header check found. It reports whether w is to be
// executed: then w has the place of its view.
func (g *unnamedGate) begin(w *waitingBlock, err error, round uint64) bool {
	first, last := g.names.NearViews()
	g.mu.Lock()
	defer g.mu.Unlock()
	i := g.indexLocked(w.hash)
	if i < 0 {
		return false // named or evicted meanwhile
	}
	switch {
	case errors.Is(err, consensus.ErrUnknownAncestor), errors.Is(err, consensus.ErrInternal):
		// Nothing is known against the block: it is looked at again.
		w.orphan, w.round = true, round
		g.armLocked()
		return false
	case err != nil:
		log.Debug("sync: unnamed block dropped, header refused", "number", w.blk.Number64(), "hash", w.hash, "err", err)
		g.waiting = slices.Delete(g.waiting, i, i+1)
		g.noteDroppedLocked(w.hash)
		return false
	case w.view < first || w.view > last:
		return false // the view moved; it is looked at again
	}
	g.waiting = slices.Delete(g.waiting, i, i+1)
	if g.places == nil {
		g.places = make(map[uint64]types.Hash)
	}
	g.places[w.view] = w.hash
	return true
}

func (g *unnamedGate) letOthersFirst() {
	g.mu.Lock()
	g.before = g.turn
	g.mu.Unlock()
}

func (g *unnamedGate) end(hash types.Hash) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.slot == hash {
		g.slot = types.Hash{}
	}
}

// armLocked has the gate look again at a header that could not be judged.
func (g *unnamedGate) armLocked() {
	if g.timer {
		return
	}
	g.timer = true
	time.AfterFunc(parentRetry, func() {
		g.mu.Lock()
		g.timer = false
		g.mu.Unlock()
		g.changed()
	})
}

// startUnnamedGate sets up the gate on profile 1 when the consensus layer
// supplies names.
func (s *Service) startUnnamedGate(n any) {
	s.unnamed.Store(nil)
	if !s.profile1Chain() {
		return
	}
	if _, ok := n.(blockSealChecker); !ok {
		log.Error("ALARM sync: no block is taken from the topic or a push, only by hash and range: a needed connection is missing", "consensus", ok)
	}
	names, okN := n.(BlockNamer)
	chain, okC := s.cfg.chain.(blockHeaderChecker)
	if !okN || !okC {
		log.Error("ALARM sync: the rule for blocks without a proposal or certificate is OFF: a needed connection is missing",
			"consensus", okN, "chain", okC)
		return
	}
	g := &unnamedGate{ctx: s.ctx, names: names, check: chain.CheckBlockHeader, now: time.Now,
		fits: func(blk *block.Block) bool { return s.bodyFits("unnamed", blk) },
		run:  s.importUnnamed, runNamed: s.importNamed,
		fetch: s.fetchNamed,
		away:  &s.gaveWay,
	}
	s.unnamed.Store(g)
	if !names.WatchNamedBlocks(g.changed) {
		s.unnamed.Store(nil)
		log.Error("ALARM sync: the rule for blocks without a proposal or certificate is OFF: no consensus engine")
	}
}

// UnnamedBlocksBounded reports whether the rule for unnamed blocks is in force.
func (s *Service) UnnamedBlocksBounded() bool { return s.unnamed.Load() != nil }

// SealedTwice returns the kept pairs of different headers that a leader sealed
// for one view, the oldest first.
func (s *Service) SealedTwice() []SealPair {
	if g := s.unnamed.Load(); g != nil {
		return g.pairs.list()
	}
	return nil
}

// holdUnnamed reports whether the gate has dealt with blk (unnamedGate.hold).
// Without a gate only a body that does not fit is dropped.
func (s *Service) holdUnnamed(how string, blk *block.Block) bool {
	if g := s.unnamed.Load(); g != nil {
		return g.hold(blk)
	}
	return !s.bodyFits(how, blk)
}

// leaveUnfinished is told that an ancestor of blk is missing. True: the block
// is not named, so it fetches nothing and stands in no queue.
func (s *Service) leaveUnfinished(blk block.IBlock) bool {
	g := s.unnamed.Load()
	if g == nil || g.named(blk.Hash()) {
		return false
	}
	g.unfinished(blk.Hash())
	return true
}

// orphaned reports whether the import of blk, which ended with err, found no
// parent. The chain may queue such a block and return no error; that is looked
// at only where the gate is on.
func (s *Service) orphaned(blk block.IBlock, err error) bool {
	if err != nil {
		return isAncestorError(err)
	}
	number := blk.Number64().Uint64()
	return s.UnnamedBlocksBounded() && number > 0 && !s.cfg.chain.HasBlock(blk.Hash(), number) &&
		!s.cfg.chain.HasBlock(blk.ParentHash(), number-1)
}

// withParent calls fetch, which gets the missing or unapplied parent of child.
// Where the gate is on it waits until the parent is certified. fetch must not
// hold a block body.
func (s *Service) withParent(child block.IBlock, fetch func()) {
	if g := s.unnamed.Load(); g != nil {
		g.wantParent(child.Hash(), child.ParentHash(), fetch)
		return
	}
	fetch()
}

// importAncestors executes the waiting ancestors of blk that are named.
func (s *Service) importAncestors(blk block.IBlock) {
	g := s.unnamed.Load()
	b, ok := blk.(*block.Block)
	if g != nil && ok {
		g.runTaken(g.takeNamed(b))
	}
}

// BlockBodyHere reports whether the body of a block that is not executed yet
// waits here or is on its way to the import, so that nobody has to send it.
func (s *Service) BlockBodyHere(hash types.Hash) bool {
	if g := s.unnamed.Load(); g != nil && g.here(hash) {
		return true
	}
	for _, m := range []*gosync.Map{&s.pushInflight, &s.passiveImporting, &s.fetchAligning} {
		if _, ok := m.Load(hash); ok {
			return true
		}
	}
	return false
}

// bodyOnItsWay marks the body of hash for BlockBodyHere until done is called.
func (s *Service) bodyOnItsWay(hash types.Hash) (done func()) {
	g := s.unnamed.Load()
	if g == nil {
		return func() {}
	}
	g.mu.Lock()
	g.takeLocked(hash)
	g.mu.Unlock()
	return func() { g.release(hash) }
}

// enterImport brackets a call into the import lock (unnamedGate.enter).
func (s *Service) enterImport() (leave func()) {
	if g := s.unnamed.Load(); g != nil {
		return g.enter()
	}
	return func() {}
}

// insertOne imports blk without branch-switch authority. orphan: it was not
// imported because its parent is missing (orphaned), whatever err says.
func (s *Service) insertOne(blk block.IBlock) (orphan bool, err error) {
	defer s.enterImport()()
	_, err = s.cfg.chain.InsertChain([]block.IBlock{blk})
	return s.orphaned(blk, err), err
}

// wakeUnnamed tells the gate that a block was imported.
func (s *Service) wakeUnnamed(hash types.Hash) {
	if g := s.unnamed.Load(); g != nil {
		if l, ok := g.names.(AppliedBlockListener); ok {
			l.NotifyBlockApplied(hash)
		}
		g.changed()
	}
}

// importUnnamed executes the one unnamed block that the gate let through.
func (s *Service) importUnnamed(blk *block.Block) {
	if s.mayImportHeld(blk) {
		s.importPushed(blk, DeferredCheckConcurrentOn())
	}
}

// importNamed executes blocks that waited until they were named.
func (s *Service) importNamed(blks []*block.Block) {
	for _, blk := range blks {
		if s.mayImportHeld(blk) {
			s.importPushed(blk, DeferredCheckConcurrentOn())
		}
	}
}

// mayImportHeld repeats, for a block that waited, what its road checked when
// it came in.
func (s *Service) mayImportHeld(blk *block.Block) bool {
	number := blk.Number64().Uint64()
	if s.ctx.Err() != nil || s.rejectBadBlock(s.ctx, blk) || s.cfg.chain.HasBlock(blk.Hash(), number) {
		return false
	}
	if s.syncOwnsHeight(number) {
		s.noteLiveSkip("unnamed", number, blk.Hash())
		return false
	}
	return true
}

// takeWaiting gives the waiting body of a block that is asked for by hash to
// the caller, if its header view is at most maxView.
func (s *Service) takeWaiting(hash types.Hash, maxView uint64) *block.Block {
	g := s.unnamed.Load()
	if g == nil {
		return nil
	}
	return g.take(hash, func(blk *block.Block) bool { return s.headerViewAtMost("fetch", blk, maxView) })
}
