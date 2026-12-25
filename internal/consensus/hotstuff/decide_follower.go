// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// DecideFollower makes a profile-1 node that runs no consensus engine (mining is
// off, whether or not the key of a validator is in place) follow the committed
// chain.
// Under HotStuff the canonical head moves only by a commit
// (CommitToCanonical), which a validator takes from its engine's Decide; a
// follower has no engine, so its head never left genesis although it imported
// and executed every block. The follower subscribes to the chain-bound H2-v4
// Decide gossip the validators publish, verifies each CommitQC against the
// fixed profile-1 validator set and commits the named block exactly as a
// validator does. A Decide that arrives before its block is imported and
// applied is kept and retried.
type DecideFollower struct {
	chain    DecideFollowerChain
	p2p      DecideFollowerP2P
	hs       *HotStuff // checks the seal of a header
	set      *ValidatorSet
	identity H2V4ChainIdentity

	// named holds the blocks of verified certificates and high the highest
	// view of one. applied hands blocks just executed to the commit loop
	// (follower_names.go).
	named   *namedBlocks
	high    atomic.Uint64
	applied chan types.Hash
	// gate compares blocks before they are executed (follower_gate.go).
	gate followerGate
	// checked holds the verdicts on the certificates of headers.
	checked syncQCCache
	// bodyHere, when set, reports whether a block is here and about to run.
	bodyHere func(types.Hash) bool

	// catchUp, when set, asks the sync layer to range-fetch up to a
	// committed block the follower does not hold (a node that joined or
	// restarted behind the chain); without it the follower only waits for
	// the gossip to deliver the gap, which it never does.
	catchUp func(types.Hash)

	// tipSource and tipCatchUpTo drive the tip poll (follower_tip_poll.go).
	tipSource    TipCommitQCSource
	tipCatchUpTo func(hash types.Hash, number uint64)
	// certifiedBy finds certificates for executed blocks (follower_resume.go);
	// resumed is false while such blocks wait for one (set by Start, then used
	// by the tip poll loop only).
	certifiedBy CertifiedBlockSource
	resumed     bool
	// The rounds of asking: how many found nothing, the place the next one
	// begins at, and its time. Used by the tip poll loop only.
	askedInVain, askNext int
	answersInVain        int       // the peers' answers in those rounds
	answeredSince        time.Time // the first of them
	resumeWait           time.Duration
	resumeDue            time.Time

	// runMu is held while a run is committed (follower_resume.go); runDue is the
	// earliest time of the next one after a failure, placed the last look at the
	// place of a block that is not executed. Both guarded by runMu.
	runMu  sync.Mutex
	runDue time.Time
	placed map[types.Hash]time.Time

	links linkWaits

	// rare limits the lines that every attempt would repeat, noPeerLog the one
	// that no peer answers.
	rare, noPeerLog consensus.RareLog

	mu      sync.Mutex
	pending map[types.Hash]decidePending
	// lastDecide is when the last verified Decide arrived; tipCommitted the
	// last tip-poll block committed here (guarded by mu).
	lastDecide   time.Time
	tipCommitted types.Hash

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// DecideFollowerChain is the commit authority of the local chain.
type DecideFollowerChain interface {
	CommitToCanonical(hash types.Hash) error
}

// followerChainDB is the chain's database, when the chain exposes it.
type followerChainDB interface {
	DB() kv.RwDB
}

// recordCanonicalQC records qc for hash outside a commit transaction, only
// while hash is the canonical block at its height. A failure is logged: the
// record is bookkeeping for commit_qc/1 serving, never a commit condition.
func (f *DecideFollower) recordCanonicalQC(hash types.Hash, qc *QuorumCertificate) {
	d, ok := f.chain.(followerChainDB)
	if !ok || d.DB() == nil {
		return
	}
	err := d.DB().Update(context.Background(), func(tx kv.RwTx) error {
		n := rawdb.ReadHeaderNumber(tx, hash)
		if n == nil {
			return nil
		}
		if c, err := rawdb.ReadCanonicalHash(tx, *n); err != nil || c != hash {
			return err
		}
		return SaveFollowerCommitQC(tx, qc)
	})
	if err != nil {
		log.Warn("hotstuff: follower could not record the CommitQC of an already canonical block", "hash", hash, "err", err)
	}
}

// DecideFollowerP2P subscribes to a gossip topic.
type DecideFollowerP2P interface {
	SubscribeToTopic(topic string, opts ...pubsub.SubOpt) (*pubsub.Subscription, error)
}

type decidePending struct {
	view  ViewNumber
	qc    *QuorumCertificate // the verified CommitQC, recorded with the commit
	since time.Time
	asked time.Time // last catch-up request for this block
}

const (
	decideFollowerRetry      = 200 * time.Millisecond
	decideFollowerPendingTTL = 2 * time.Minute
	decideFollowerMaxPending = 256
	decideFollowerAskEvery   = 5 * time.Second
	// decideFollowerFirstAsk is how long the first request waits for a block
	// whose body is here.
	decideFollowerFirstAsk = time.Second
)

// SetCatchUp installs the sync layer's catch-up for committed blocks the
// follower does not hold (sync.Service.CatchUpToHash). Call before Start.
func (f *DecideFollower) SetCatchUp(catchUp func(types.Hash)) { f.catchUp = catchUp }

// SetBodyHere installs the sync layer's report whether a block that is not
// executed yet is here (sync.Service.BlockBodyHere). Call before Start.
func (f *DecideFollower) SetBodyHere(here func(types.Hash) bool) { f.bodyHere = here }

// NewDecideFollower builds the follower for a profile-1 chain; it fails when
// the chain is not profile 1 (the only chain with a fixed, engine-free
// validator set to verify CommitQCs against).
func NewDecideFollower(h *HotStuff, chain DecideFollowerChain, p2p DecideFollowerP2P, identity H2V4ChainIdentity) (*DecideFollower, error) {
	if h == nil || chain == nil || p2p == nil {
		return nil, errors.New("hotstuff decide follower: missing engine, chain or p2p")
	}
	set := h.Profile1ValidatorSet()
	if set == nil {
		return nil, errors.New("hotstuff decide follower: profile-1 validator set unavailable")
	}
	ctx, cancel := context.WithCancel(context.Background())
	f := &DecideFollower{
		chain: chain, p2p: p2p, hs: h, set: set, identity: identity,
		named: newNamedBlocks(), applied: make(chan types.Hash, 64),
		pending: make(map[types.Hash]decidePending),
		ctx:     ctx, cancel: cancel,
	}
	f.noteRecorded()
	f.noteExecuted()
	return f, nil
}

// Start commits what an earlier run executed far above its last commit, then
// subscribes to the H2-v4 Decide topic and runs the commit loop.
func (f *DecideFollower) Start() error {
	f.resumed = f.resume(f.ctx, false)
	// AM36: validate, then forward. Registered before the subscription so
	// nothing is relayed undecoded.
	unregister, err := registerTopicValidator(f.p2p, h2V4GossipTopic, f.decideTopicValidator())
	if err != nil {
		return fmt.Errorf("hotstuff decide follower: register validator for %s: %w", h2V4GossipTopic, err)
	}
	sub, err := f.p2p.SubscribeToTopic(h2V4GossipTopic)
	if err != nil {
		if unregister != nil {
			unregister()
		}
		return fmt.Errorf("hotstuff decide follower: subscribe %s: %w", h2V4GossipTopic, err)
	}
	f.wg.Add(2)
	go func() {
		defer f.wg.Done()
		defer sub.Cancel()
		if unregister != nil {
			defer unregister()
		}
		for {
			msg, err := sub.Next(f.ctx)
			if err != nil {
				return // context cancelled or subscription closed
			}
			if env, ok := msg.ValidatorData.(*H2V4Envelope); ok && env != nil {
				// Decoded by the topic validator: verify and commit only.
				if err := f.handleEnvelope(env); err != nil {
					log.Debug("hotstuff decide follower: message refused", "err", err)
				}
				continue
			}
			if err := f.HandleMessage(msg.Data); err != nil {
				log.Debug("hotstuff decide follower: message refused", "err", err)
			}
		}
	}()
	go func() {
		defer f.wg.Done()
		t := time.NewTicker(decideFollowerRetry)
		defer t.Stop()
		for {
			select {
			case <-f.ctx.Done():
				return
			case <-t.C:
				f.retryPending()
			case hash := <-f.applied:
				f.commitApplied(hash)
			}
		}
	}()
	if f.tipSource != nil {
		f.wg.Add(1)
		go f.tipPollLoop()
	}
	log.Info("hotstuff: following committed blocks through H2-v4 Decides (no consensus engine)",
		"topic", h2V4GossipTopic, "validators", f.set.Len())
	return nil
}

// Stop ends the follower.
func (f *DecideFollower) Stop() {
	f.cancel()
	f.wg.Wait()
}

// HandleMessage decodes and verifies one H2-v4 Decide gossip message and
// commits its block, or keeps it pending until the block is applied.
func (f *DecideFollower) HandleMessage(data []byte) error {
	env, err := DecodeH2V4Gossip(data, f.identity)
	if err != nil {
		return err
	}
	return f.handleEnvelope(env)
}

// verifyDecide verifies the CommitQC of a decoded H2-v4 Decide.
func (f *DecideFollower) verifyDecide(env *H2V4Envelope) (*Decide, error) {
	decide, err := VerifyH2V4Decide(env, f.set)
	if err != nil {
		return nil, err
	}
	if n := decide.CommitQC.SignerCount(); n < f.set.QuorumSize() {
		return nil, fmt.Errorf("H2-v4 Decide has %d signers, quorum is %d", n, f.set.QuorumSize())
	}
	g := f.hs.voids.Load()
	g.noteHead(&decide.CommitQC, func() bool { return true })
	if err := g.message(env.Message); err != nil {
		return nil, err
	}
	return decide, nil
}

// handleEnvelope verifies a decoded H2-v4 Decide and commits its block.
func (f *DecideFollower) handleEnvelope(env *H2V4Envelope) error {
	decide, err := f.verifyDecide(env)
	if err != nil {
		return err
	}
	qc := decide.CommitQC.Clone()
	f.note(&qc)
	f.mu.Lock()
	f.lastDecide = time.Now()
	f.mu.Unlock()
	f.commit(decide.View, decide.BlockHash, &qc)
	return nil
}

// commit canonicalizes hash; a block not yet imported or applied is kept for
// the retry loop. A commit that conflicts with the committed chain is logged
// and dropped: the canonical rows were not rewritten. When the chain commits
// with a hook, the verified CommitQC is recorded in the same transaction
// (SaveFollowerCommitQC), so the follower can serve commit_qc/1 for its tip.
// A block far above the last commit takes its ancestors in by steps first.
func (f *DecideFollower) commit(view ViewNumber, hash types.Hash, qc *QuorumCertificate) {
	err := f.commitFar(hash)
	if err != nil {
		// Kept or dropped below.
	} else if cw, ok := f.chain.(CanonicalCommitterWithTx); ok && qc != nil {
		recorded := false
		err = cw.CommitToCanonicalWith(hash, func(tx kv.RwTx) error {
			recorded = true
			return SaveFollowerCommitQC(tx, qc)
		})
		if err == nil && !recorded {
			// The block was already canonical (an embedded-QC catch-up
			// committed it first): the chain returns before its hook, so the
			// QC is recorded in a transaction of its own, if the block is
			// canonical, to keep the served tip QC up with the head.
			f.recordCanonicalQC(hash, qc)
		}
	} else {
		err = f.chain.CommitToCanonical(hash)
	}
	f.links.note(hash, err, time.Now())
	here := err != nil && f.bodyHere != nil && f.bodyHere(hash)
	f.mu.Lock()
	defer f.mu.Unlock()
	var ce *consensus.ConflictingCommitError
	switch {
	case err == nil:
		delete(f.pending, hash)
		log.Info("hotstuff: block committed (follower)", "view", view, "hash", hash)
	case errors.As(err, &ce):
		delete(f.pending, hash)
		f.logConflict(ce, hash, "view", view)
	default:
		now := time.Now()
		p, ok := f.pending[hash]
		if !ok {
			if len(f.pending) >= decideFollowerMaxPending {
				f.dropOldestLocked()
			}
			p = decidePending{view: view, qc: qc, since: now}
			if here {
				p.asked = now.Add(decideFollowerFirstAsk - decideFollowerAskEvery)
			}
			log.Debug("hotstuff: follower commit deferred", "view", view, "hash", hash, "err", err)
		}
		if f.catchUp != nil && now.Sub(p.asked) >= decideFollowerAskEvery {
			p.asked = now
			go f.catchUp(hash)
		}
		f.pending[hash] = p
	}
}

// logConflict reports a refused commit. The first line about a block matters;
// the retries repeat it rarely. There is no halt file as for a validator: a
// follower signs nothing, and its commits stay refused. Two certified chains are one
// matter, whatever block comes next.
func (f *DecideFollower) logConflict(ce *consensus.ConflictingCommitError, hash types.Hash, ctx ...interface{}) {
	f.gate.mu.Lock()
	about := hash
	if ce == f.gate.split {
		about = ce.Target
	}
	f.gate.mu.Unlock()
	if !f.rare.Due(about) {
		return
	}
	log.Error("hotstuff: CONFLICTING COMMIT on a follower -- verified CommitQC names a block that does not extend the committed chain; canonical rows were NOT rewritten",
		append(ctx, "hash", hash, "height", ce.Height, "committed", ce.Committed)...)
}

// CommitExecuted implements sync.ExecutedBlockCommitter. No CommitQC is
// recorded: hash may be an ancestor of the certified block. A failure that is
// no conflict is made up for by the next commit, which takes the ancestors in.
func (f *DecideFollower) CommitExecuted(hash types.Hash) error {
	err := f.commitFar(hash)
	if err == nil {
		err = f.chain.CommitToCanonical(hash)
	}
	f.links.note(hash, err, time.Now())
	var ce *consensus.ConflictingCommitError
	if errors.As(err, &ce) {
		f.logConflict(ce, hash)
		return err
	}
	if err != nil {
		log.Warn("hotstuff: follower could not commit an executed block", "hash", hash, "err", err)
	}
	return nil
}

func (f *DecideFollower) dropOldestLocked() {
	var oldest types.Hash
	var at time.Time
	for h, p := range f.pending {
		if at.IsZero() || p.since.Before(at) {
			oldest, at = h, p.since
		}
	}
	delete(f.pending, oldest)
}

// retryPending re-attempts every pending commit, lowest view first so a
// lineage canonicalizes in order, and expires the stale ones.
func (f *DecideFollower) retryPending() {
	f.mu.Lock()
	type item struct {
		hash types.Hash
		view ViewNumber
		qc   *QuorumCertificate
	}
	items := make([]item, 0, len(f.pending))
	now := time.Now()
	for h, p := range f.pending {
		if now.Sub(p.since) > decideFollowerPendingTTL {
			delete(f.pending, h)
			continue
		}
		items = append(items, item{h, p.view, p.qc})
	}
	f.mu.Unlock()
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j].view < items[j-1].view; j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
	for _, it := range items {
		f.commit(it.view, it.hash, it.qc)
	}
}

// PendingCount is the number of verified Decides waiting for their block.
func (f *DecideFollower) PendingCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pending)
}
