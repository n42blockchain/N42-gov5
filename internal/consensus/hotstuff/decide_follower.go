// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// DecideFollower makes a node that runs no consensus engine (a profile-1
// non-validator: no BLS key, no --engine.miner) follow the committed chain.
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
	set      *ValidatorSet
	identity H2V4ChainIdentity

	// catchUp, when set, asks the sync layer to range-fetch up to a
	// committed block the follower does not hold (a node that joined or
	// restarted behind the chain); without it the follower only waits for
	// the gossip to deliver the gap, which it never does.
	catchUp func(types.Hash)

	// tipSource and tipCatchUpTo drive the tip poll (follower_tip_poll.go).
	tipSource    TipCommitQCSource
	tipCatchUpTo func(hash types.Hash, number uint64)

	// gate is the consensus member gate (nil = off): on the Decide topic it
	// only decides who is cut off for failed verifications (a non-member
	// past its failure budget). refusals is the rate-limited log; set
	// before Start (SetMemberGate).
	gate     *memberGate
	refusals refusalLogger
	// verify is the bounded verify-before-forward pool (gossip_verify.go),
	// built by Start; nil checks inline.
	verify *gossipVerifier
	// forward forwards one verified Decide per view (forward_once.go),
	// built with the topic validator.
	forward *forwardOnce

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
)

// SetCatchUp installs the sync layer's catch-up for committed blocks the
// follower does not hold (sync.Service.CatchUpToHash). Call before Start.
func (f *DecideFollower) SetCatchUp(catchUp func(types.Hash)) { f.catchUp = catchUp }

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
	return &DecideFollower{
		chain: chain, p2p: p2p, set: set, identity: identity,
		pending: make(map[types.Hash]decidePending),
		ctx:     ctx, cancel: cancel,
	}, nil
}

// SetMemberGate configures the member list on the Decide topic. Gossip is
// verified before it is forwarded, whoever relayed it (gossip_verify.go);
// the list only decides who may be cut off: a non-member that delivers
// more than its budget of Decides that fail to decode or verify is
// disconnected and denied, a member is only counted. Empty list: nobody is
// cut off. self is this node's peer id; call before Start.
func (f *DecideFollower) SetMemberGate(cfg MemberGateConfig, self peer.ID) {
	g := newMemberGate(cfg, self)
	if g != nil {
		g.disconnect = func(pid peer.ID, deny time.Duration) {
			if d, ok := f.p2p.(peerDenier); ok && deny > 0 {
				d.DenyPeerFor(pid, deny)
			}
			if d, ok := f.p2p.(peerDisconnector); ok {
				_ = d.Disconnect(pid)
			}
		}
	}
	f.gate = g
	mxGateEnabled.Set(0)
	if g.enabled() {
		mxGateEnabled.Set(1)
		log.Info("hotstuff decide follower: member list on", "members", g.memberCount())
	}
	mxGateMembers.Set(uint64(g.memberCount()))
}

// noteFailure counts one Decide that failed to decode or verify against the
// delivering peer; a non-member past its budget is cut off.
func (f *DecideFollower) noteFailure(from peer.ID, reason string, err error) {
	f.refusals.note(from, reason, "decide", err)
	f.gate.noteGossipFailure(from, time.Now())
}

// Start subscribes to the H2-v4 Decide topic and runs the commit loop.
func (f *DecideFollower) Start() error {
	// AM36: validate, then forward. Registered before the subscription so
	// nothing is relayed unverified.
	f.verify = newGossipVerifier(f.ctx, gossipVerifyWorkers)
	f.verify.isMember = func(pid peer.ID) bool {
		return f.gate.enabled() && f.gate.isMember(pid)
	}
	f.verify.cutOff = func(pid peer.ID) bool {
		return f.gate.cutNonMember(pid, time.Now(), "verify backlog at its cap")
	}
	unregister, err := registerTopicValidator(f.p2p, h2V4GossipTopic, f.decideTopicValidator(),
		pubsub.WithValidatorConcurrency(gossipValidateConcurrency))
	if err != nil {
		return fmt.Errorf("hotstuff decide follower: register validator for %s: %w", h2V4GossipTopic, err)
	}
	// Decides pubsub throttled after marking them seen get a late check.
	if th, ok := f.p2p.(gossipThrottleHandler); ok && unregister != nil {
		th.SetThrottledHandler(h2V4GossipTopic, f.deferThrottled)
		inner := unregister
		unregister = func() {
			th.SetThrottledHandler(h2V4GossipTopic, nil)
			inner()
		}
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
			if vd, ok := msg.ValidatorData.(*verifiedDecide); ok && vd != nil {
				// Verified by the topic validator: commit only.
				f.commitDecide(vd.decide)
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
			}
		}
	}()
	if f.tipSource != nil {
		f.wg.Add(1)
		go f.tipPollLoop()
	}
	log.Info("hotstuff: following committed blocks through H2-v4 Decides (non-validator)",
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

// handleEnvelope verifies a decoded H2-v4 Decide and commits its block.
func (f *DecideFollower) handleEnvelope(env *H2V4Envelope) error {
	decide, err := f.verifyEnvelope(env)
	if err != nil {
		return err
	}
	f.commitDecide(decide)
	return nil
}

// verifyEnvelope verifies a decoded H2-v4 Decide against the follower's set:
// its CommitQC verifies and carries a quorum.
func (f *DecideFollower) verifyEnvelope(env *H2V4Envelope) (*Decide, error) {
	decide, err := VerifyH2V4Decide(env, f.set)
	if err != nil {
		return nil, err
	}
	if decide.CommitQC.SignerCount() < f.set.QuorumSize() {
		return nil, fmt.Errorf("H2-v4 Decide has %d signers, quorum is %d", decide.CommitQC.SignerCount(), f.set.QuorumSize())
	}
	return decide, nil
}

// commitDecide commits the block of a verified Decide.
func (f *DecideFollower) commitDecide(decide *Decide) {
	qc := decide.CommitQC.Clone()
	f.mu.Lock()
	f.lastDecide = time.Now()
	f.mu.Unlock()
	f.commit(decide.View, decide.BlockHash, &qc)
}

// commit canonicalizes hash; a block not yet imported or applied is kept for
// the retry loop. A commit that conflicts with the committed chain is logged
// and dropped: the canonical rows were not rewritten. When the chain commits
// with a hook, the verified CommitQC is recorded in the same transaction
// (SaveFollowerCommitQC), so the follower can serve commit_qc/1 for its tip.
func (f *DecideFollower) commit(view ViewNumber, hash types.Hash, qc *QuorumCertificate) {
	var err error
	if cw, ok := f.chain.(CanonicalCommitterWithTx); ok && qc != nil {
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
	f.mu.Lock()
	defer f.mu.Unlock()
	var ce *consensus.ConflictingCommitError
	switch {
	case err == nil:
		delete(f.pending, hash)
		log.Info("hotstuff: block committed (follower)", "view", view, "hash", hash)
	case errors.As(err, &ce):
		delete(f.pending, hash)
		log.Error("hotstuff: CONFLICTING COMMIT on a follower -- verified CommitQC names a block that does not extend the committed chain; canonical rows were NOT rewritten",
			"view", view, "hash", hash, "height", ce.Height, "committed", ce.Committed)
	default:
		now := time.Now()
		p, ok := f.pending[hash]
		if !ok {
			if len(f.pending) >= decideFollowerMaxPending {
				f.dropOldestLocked()
			}
			p = decidePending{view: view, qc: qc, since: now}
			log.Debug("hotstuff: follower commit deferred", "view", view, "hash", hash, "err", err)
		}
		if f.catchUp != nil && now.Sub(p.asked) >= decideFollowerAskEvery {
			p.asked = now
			go f.catchUp(hash)
		}
		f.pending[hash] = p
	}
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
