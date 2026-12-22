// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// Drafts (N42_K1_PIPELINE, perf only): block N executes beside the state
// root of N-1 at deferred depth 1.
//
// Header N carries the result of N-1, so N is sealed only after root(N-1).
// Its execution needs none of that result, only N-1's post-state, which the
// lag pipeline publishes before the root (lag_pipeline_exec.go,
// lag_early_snapshot.go). So the node that expects to lead N builds a draft
// of it as soon as N-1 is queued here: the frames and the header with the
// result fields left zero. The draft takes the place of N-1's queued child
// in the pipeline: its ahead run starts at N-1's post-state publication
// exactly as a sealed child's would, on the same layers.
//
// When N-1's result is final the leader builds N's header as it always does
// and seals it. BindDraft then compares the sealed block with the draft, all
// of what execution reads (ExecEnv), and hands the run over: from there on
// it is the sealed block's ahead run, with every check an ahead run passes
// at its import (lagPipeTake). In every other case the draft is dropped and
// the block takes the path it would have taken without one.
//
// What a dropped draft leaves behind: nothing. The run writes to an overlay
// of its own (IntraBlockState over a read transaction and the pipeline's
// layers), which goes with it. The draft's frames are not marked in flight,
// not claimed, not pinned. Its preparation, sender job and sender record are
// keyed by the draft's hash, which no block has, and are deleted. What it may
// fill are the caches of recovered senders: the frame store's, keyed by the
// frame's hash, and the process-wide one, keyed by the transaction's hash.
// Both hold a function of their key, whoever computes it.
//
// At most one draft exists. It is guarded by lagPipeline.mu.

// Draft is a block this node expects to seal, not sealed yet.
type Draft struct {
	blk    *block.Block
	hash   types.Hash
	parent types.Hash
	number uint64
	env    ExecEnv

	begun, ready time.Time
	// settled closes once nothing the draft started writes its senders.
	settled chan struct{}
	// clean removes what the draft registered under its hash (cleanDraft).
	clean func()
	prep  *aheadPrep // nil without N42_AHEAD_PREP

	// Under lagPipeline.mu.
	run     *aheadExec
	bound   bool
	boundAt time.Time
	dropped string
	// lost: why the bound run was not used by the block's import.
	lost string
}

// Why a draft was dropped.
const (
	dropSibling = iota
	dropParentFailed
	dropParentForgotten
	dropReset
	dropSuperseded
	dropEnv
	dropFrames
	dropNotSealed
	dropNotLaunched
	dropReplaced
	dropShutdown
	dropReasons
)

var dropNames = [dropReasons]string{"sibling", "parentFailed", "parentForgotten", "reset", "superseded",
	"environment", "frames", "notSealed", "notLaunched", "replaced", "shutdown"}

// draftStats: drafts made, bound to their sealed block, used by its import,
// lost after binding (the import could not use the run), and dropped before
// it by reason.
type draftStats struct {
	made, bound, used, lost atomic.Uint64
	dropped                 [dropReasons]atomic.Uint64
	stopped                 bool // under lagPipeline.mu
	// last: what became of the last draft (under lagPipeline.mu), for the
	// log line of the block at its height.
	last struct {
		number uint64
		why    string
	}
}

// DraftStats is a snapshot of the draft counters.
type DraftStats struct {
	Made, Bound, Used, Lost uint64
	Dropped                 map[string]uint64
}

// DraftStats returns the draft counters (since start).
func (bc *BlockChain) DraftStats() DraftStats {
	s := &bc.lagPipe.draftStats
	out := DraftStats{Made: s.made.Load(), Bound: s.bound.Load(), Used: s.used.Load(), Lost: s.lost.Load(), Dropped: map[string]uint64{}}
	for i := range s.dropped {
		if n := s.dropped[i].Load(); n > 0 {
			out.Dropped[dropNames[i]] = n
		}
	}
	return out
}

var errDraftUnusable = errors.New("draft: not usable here")

// SetDraftHook attaches the builder of drafts: it is told, on a goroutine of
// its own, each block queued for the lag executor, a possible parent.
func (bc *BlockChain) SetDraftHook(fn func(parent *block.Block)) {
	if fn == nil {
		bc.lagExec.draftHook.Store(nil)
		return
	}
	bc.lagExec.draftHook.Store(&fn)
}

// draftNext offers b, just queued, as the parent of a draft.
func (bc *BlockChain) draftNext(b *block.Block) {
	fn := bc.lagExec.draftHook.Load()
	if fn == nil || !bc.lagPipeUsable() || bc.insertStopped() {
		return
	}
	go (*fn)(b)
}

// StartDraft resolves blk, a frame block built without execution whose
// result fields are not set yet, and registers it as the draft of its
// parent's child: it runs as soon as the parent's post-state is published.
// begun is when its build began (logging). The caller must not use blk
// afterwards.
func (bc *BlockChain) StartDraft(blk *block.Block, begun time.Time) (*Draft, error) {
	if !block.K1Pipeline() || !bc.lagPipeUsable() || bc.insertStopped() {
		return nil, errDraftUnusable
	}
	env, ok := execEnvOf(blk)
	body, _ := blk.Body().(*block.Body)
	if !ok || !body.IsFrameBody() {
		return nil, fmt.Errorf("%w: not a frame block", errDraftUnusable)
	}
	d := &Draft{blk: blk, hash: blk.Hash(), parent: env.ParentHash, number: env.Number, env: env, begun: begun, settled: make(chan struct{})}
	d.clean = func() { bc.cleanDraft(d) }
	if len(body.FrameData) == len(body.FrameHashes) {
		// Its local frames are not in the frame store yet.
		body.SetHeldFrames(body.FrameData)
	}
	if err := bc.resolveFrames(blk, true); err != nil {
		return nil, err
	}
	d.ready = time.Now()

	p := &bc.lagPipe
	p.mu.Lock()
	switch {
	case p.draftStats.stopped:
		p.mu.Unlock()
		return nil, errDraftUnusable
	case bc.lagQueuedChild(d.parent) != nil:
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: its parent has a child", errDraftUnusable)
	case p.draft != nil && p.draft.hash == d.hash:
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: the same draft exists", errDraftUnusable)
	}
	p.dropDraftLocked(dropReplaced)
	// Before the draft can launch: the run claims its preparation.
	pr := bc.newAheadPrep(blk)
	d.prep = pr
	p.draft = d
	p.draftStats.made.Add(1)
	p.mu.Unlock()

	var once sync.Once
	bc.startSenderJob(blk, func(ok bool) {
		once.Do(func() { close(d.settled) })
		switch {
		case pr == nil:
		case !ok:
			bc.dropAheadPrep(pr.hash)
		default:
			go bc.runAheadPrep(pr, blk)
		}
	})
	bc.lagPipeLaunch(lagLaunchEnqueue)
	bc.lagPipeLaunchEarly(lagLaunchEnqueue)
	return d, nil
}

// launchChildLocked returns the block to run ahead on parent: its queued
// child, else its draft (p.mu held).
func (bc *BlockChain) launchChildLocked(parent types.Hash) (*block.Block, *Draft) {
	p := &bc.lagPipe
	child := bc.lagQueuedChild(parent)
	d := p.draft
	if d == nil || d.parent != parent || d.run != nil {
		return child, nil
	}
	if child != nil {
		p.dropDraftLocked(dropSibling)
		return child, nil
	}
	return d.blk, d
}

// launchedLocked records a as d's run (p.mu held); d may be nil.
func (d *Draft) launchedLocked(a *aheadExec) {
	if d != nil {
		d.run, a.draft = a, d
	}
}

// draftOnEnqueue settles the draft against b, just queued for the lag
// executor (binding a block takes its draft out of the pipeline, so b is
// never the draft's own sealed block here), and reports whether b runs on a
// bound draft: it needs no preparation then.
func (bc *BlockChain) draftOnEnqueue(b *block.Block) bool {
	p := &bc.lagPipe
	p.mu.Lock()
	defer p.mu.Unlock()
	n, h := b.Number64().Uint64(), b.Hash()
	if d := p.draft; d != nil {
		switch {
		case b.ParentHash() == d.parent:
			p.dropDraftLocked(dropSibling)
		case n >= d.number, n+1 == d.number && h != d.parent:
			// The chain went on without it, or its parent has a rival.
			p.dropDraftLocked(dropSuperseded)
		}
	}
	for _, a := range []*aheadExec{p.spec, p.next, p.next2} {
		if a != nil && a.draft != nil && a.draft.bound && a.blk.Hash() == h {
			return true
		}
	}
	return false
}

// BindDraft hands d's run to sealed, the block sealed in d's place, which no
// one else has seen yet. It reports false when the draft was dropped, here or
// before: the block then takes the path of a block without one.
func (bc *BlockChain) BindDraft(d *Draft, sealed *block.Block) bool {
	if d == nil || sealed == nil {
		return false
	}
	p := &bc.lagPipe
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.draft != d {
		return false
	}
	env, ok := execEnvOf(sealed)
	if fn := draftSealedEnvForTest; fn != nil {
		fn(&env)
	}
	if !ok || env != d.env {
		log.Warn("k1 draft: the sealed block differs from its draft", "n", d.number, "why", d.env.diff(env))
		p.dropDraftLocked(dropEnv)
		return false
	}
	a := d.run
	if a == nil {
		p.dropDraftLocked(dropNotLaunched)
		return false
	}
	if !sealed.AdoptResolvedFrames(d.blk) {
		p.dropDraftLocked(dropFrames)
		return false
	}
	h := sealed.Hash()
	hdr := sealed.Header().(*block.Header)
	// The run's early snapshot is the sealed block's from now on. Nothing
	// read it by its old name: only a child of the draft would.
	for _, es := range []*earlySnap{p.early, p.early2, p.parked} {
		if es != nil && es.hash == d.hash {
			es.hash, es.header = h, hdr
		}
	}
	a.blk = sealed
	d.bound, d.boundAt = true, time.Now()
	p.draft = nil
	p.draftStats.bound.Add(1)
	return true
}

// draftSealedEnvForTest may change the sealed block's environment before it
// is compared (tests: every field must discard the draft).
var draftSealedEnvForTest func(env *ExecEnv)

// DraftLive reports whether d is still the pipeline's draft.
func (bc *BlockChain) DraftLive(d *Draft) bool {
	p := &bc.lagPipe
	p.mu.Lock()
	defer p.mu.Unlock()
	return d != nil && p.draft == d
}

// DraftMatches reports whether blk, built to be sealed in d's place, has d's
// execution environment and d is still live; why names what differs.
func (bc *BlockChain) DraftMatches(d *Draft, blk *block.Block) (ok bool, why string) {
	p := &bc.lagPipe
	p.mu.Lock()
	live := p.draft == d
	dropped := d.dropped
	p.mu.Unlock()
	if !live {
		return false, dropped
	}
	env, ok := execEnvOf(blk)
	if !ok {
		return false, "no environment"
	}
	why = d.env.diff(env)
	return why == "", why
}

// DropDraftEnv, DropDraftFrames and DropDraftNotSealed drop d, if it is still
// live, for the miner: the header it built differs from the draft's, a frame
// of the draft is no longer free, or no block was sealed from it.
func (bc *BlockChain) DropDraftEnv(d *Draft)       { bc.dropDraft(d, dropEnv) }
func (bc *BlockChain) DropDraftFrames(d *Draft)    { bc.dropDraft(d, dropFrames) }
func (bc *BlockChain) DropDraftNotSealed(d *Draft) { bc.dropDraft(d, dropNotSealed) }

func (bc *BlockChain) dropDraft(d *Draft, why int) {
	if d == nil {
		return
	}
	p := &bc.lagPipe
	p.mu.Lock()
	if p.draft == d {
		p.dropDraftLocked(why)
	}
	p.mu.Unlock()
}

// dropDraftLocked drops the draft, if there is one, and its run (p.mu held).
// The parent's snapshot is free again for another child.
func (p *lagPipeline) dropDraftLocked(why int) {
	d := p.draft
	if d == nil {
		return
	}
	p.forgetDraftLocked(d, why)
	if a := d.run; a != nil {
		switch a {
		case p.spec:
			p.spec = nil
			if par := p.parent; par != nil && par.hash == a.parent {
				par.launched = false
			}
		case p.next:
			p.next = nil
		case p.next2:
			p.next2 = nil
		}
		p.discardLocked(a, &p.discDraft)
	}
	go d.clean()
}

// forgetDraftLocked takes d out of the pipeline and counts it (p.mu held).
func (p *lagPipeline) forgetDraftLocked(d *Draft, why int) {
	p.draft = nil
	d.dropped = dropNames[why]
	p.draftStats.dropped[why].Add(1)
	p.draftStats.last.number, p.draftStats.last.why = d.number, d.dropped
	log.Debug("k1 draft dropped", "n", d.number, "parent", d.parent.Hex()[:12], "reason", d.dropped, "launched", d.run != nil)
}

// draftRunDiscardedLocked: the pipeline discards a (p.mu held). A live draft
// goes with its run; a bound one is counted lost.
func (p *lagPipeline) draftRunDiscardedLocked(a *aheadExec, cnt *atomic.Uint64) {
	d := a.draft
	if d == nil || d.dropped != "" {
		return
	}
	why := dropSuperseded
	switch cnt {
	case &p.discFail:
		why = dropParentFailed
	case &p.discForget:
		why = dropParentForgotten
	case &p.discReset:
		why = dropReset
	}
	if d.bound {
		p.draftStats.lost.Add(1)
		d.lost = dropNames[why]
		return
	}
	if p.draft == d {
		p.forgetDraftLocked(d, why)
		go d.clean()
	}
}

// cleanDraft removes what a dropped draft registered under its hash.
func (bc *BlockChain) cleanDraft(d *Draft) {
	bc.dropAheadPrep(d.hash)
	<-d.settled
	if a := d.run; a != nil {
		<-a.done
	}
	bc.dropSenderJob(d.hash)
	bc.forgetSendersDone(d.hash)
}

// stopDrafts drops the draft and refuses later ones (shutdown), and waits
// for its run: it reads the store that is about to close.
func (bc *BlockChain) stopDrafts() {
	p := &bc.lagPipe
	p.mu.Lock()
	p.draftStats.stopped = true
	d := p.draft
	p.dropDraftLocked(dropShutdown)
	if d != nil && d.run != nil && d.run.es != nil {
		// The run may wait for the complete post-state of a parent that is
		// not going to be imported any more.
		p.dropEarlyLocked()
	}
	p.mu.Unlock()
	if d != nil && d.run != nil {
		d.run.release()
	}
}

// stampBlockHash gives the run's logs the hash of the block it was used for:
// a draft executed under its own.
func (a *aheadExec) stampBlockHash(h types.Hash) {
	if a.run == nil {
		return
	}
	for _, l := range a.run.Logs {
		l.BlockHash = h
	}
	for _, r := range a.run.Receipts {
		for _, l := range r.Logs {
			l.BlockHash = h
		}
	}
}

// k1RootSpan is the state root of a block imported here.
type k1RootSpan struct {
	hash       types.Hash
	start, end time.Time
}

// overlapOf returns how long [a0, a1] and [b0, b1] ran together.
func overlapOf(a0, a1, b0, b1 time.Time) time.Duration {
	if a0.IsZero() || b0.IsZero() {
		return 0
	}
	if b0.After(a0) {
		a0 = b0
	}
	if b1.Before(a1) {
		a1 = b1
	}
	if d := a1.Sub(a0); d > 0 {
		return d
	}
	return 0
}

// logK1Pipeline writes the block's "k1 pipeline" line: what became of its
// draft and the times of its stages, on the leader and on a full follower
// alike. rootEnd is when the block's Finalize returned, future its receipts
// part; queuedTMs is when it was queued for execution (sealed here, or
// checked available), resultTMs when its executed result was complete (0:
// not yet).
func (bc *BlockChain) logK1Pipeline(b *block.Block, ahead *aheadExec, ph ProcessPhases, rootEnd time.Time, future *receiptsResultFuture, importStart time.Time) {
	p := &bc.lagPipe
	n := b.Number64().Uint64()
	queued, _ := bc.lagQueuedTimes(b.Hash())
	// The result is complete once both the root and the receipts part are.
	result := rootEnd
	if future != nil {
		if us := future.resUs.Load(); us == 0 {
			result = time.Time{}
		} else if t := future.startedAt.Add(time.Duration(us) * time.Microsecond); t.After(result) {
			result = t
		}
	}
	rootTook := ph.RootPrep.Compute
	if rootTook == 0 {
		rootTook = ph.Finalize
	}
	rootEnd = rootEnd.Add(-ph.FinAfter)
	span := k1RootSpan{hash: b.Hash(), start: rootEnd.Add(-rootTook), end: rootEnd}
	s := &p.draftStats
	p.mu.Lock()
	par := p.rootSpan
	p.rootSpan = span
	var d *Draft
	draft, why := "none", ""
	var boundAt time.Time
	if ahead != nil {
		d = ahead.draft
	}
	if d != nil {
		draft, boundAt = "used", d.boundAt
	} else if s.last.number == n {
		draft, why = "discarded", s.last.why
	}
	p.mu.Unlock()
	if par.hash != b.ParentHash() {
		par = k1RootSpan{}
	}
	f := []interface{}{"n", n, "txs", len(b.Transactions()), "draft", draft, "why", why,
		"parentRootStartTMs", tsMs(par.start), "parentRootEndTMs", tsMs(par.end)}
	if d != nil {
		f = append(f, "draftBeginTMs", tsMs(d.begun), "draftReadyTMs", tsMs(d.ready), "draftBuild", d.ready.Sub(d.begun),
			"sealedTMs", tsMs(boundAt))
	}
	if ahead != nil {
		execEnd := ph.StmEnd
		execStart := execEnd.Add(-ph.Exec)
		f = append(f, "publishTMs", tsMs(ahead.hookAt), "publishToRun", ahead.launchLag, "early", ahead.es != nil,
			"runStartTMs", tsMs(ahead.started), "execStartTMs", tsMs(execStart), "execEndTMs", tsMs(execEnd),
			"runEndTMs", tsMs(ahead.started.Add(ahead.took)),
			"runBesideParentRoot", overlapOf(ahead.started, ahead.started.Add(ahead.took), par.start, par.end),
			"execBesideParentRoot", overlapOf(execStart, execEnd, par.start, par.end))
	}
	f = append(f, "queuedTMs", tsMs(queued), "importStartTMs", tsMs(importStart),
		"rootStartTMs", tsMs(span.start), "rootEndTMs", tsMs(span.end), "rootTook", rootTook, "resultTMs", tsMs(result),
		"drafts", s.made.Load(), "draftsBound", s.bound.Load(), "draftsUsed", s.used.Load(), "draftsLost", s.lost.Load())
	for i := range s.dropped {
		if c := s.dropped[i].Load(); c > 0 {
			f = append(f, "drop_"+dropNames[i], c)
		}
	}
	log.Info("k1 pipeline", f...)
}
