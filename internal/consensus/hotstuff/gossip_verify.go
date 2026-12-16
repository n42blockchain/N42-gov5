// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Gossip verify-before-forward (consensus gossip-flood fix, phase 1).
//
// The consensus topic and the H2-v4 Decide topic forward only what
// verifies: a message is Accepted (handed to the engine and forwarded by
// pubsub) when its signer is in the validator set and its BLS signature (or
// its certificate) checks, whoever relayed it, and Ignored otherwise. No
// membership or rate check runs on gossip before the content is judged, so
// an honest message relayed by a non-member is delivered, and nothing a
// forger can produce is forwarded.
//
// Ignoring a message marks its pubsub id seen (pubsub validation.go:329
// marks before the user validator runs). The id is
// Keccak256(genesisHash || topic || data)[:20] (internal/p2p/message_id.go,
// installed at internal/p2p/pubsub.go:265), and data carries the signature,
// so a forged copy never shares an honest message's id: the Ignore of a
// forgery cannot poison the honest message.
//
// The work is bounded. Signatures are checked by a small worker pool, never
// on pubsub's loop nor under the engine lock; a pubsub validator goroutine
// waits for its result. At most gossipVerifyPending messages wait; past
// that the oldest message of the peer holding the most waiting messages is
// dropped (Ignored unverified), so one flooding peer evicts its own
// messages, not a member's. Own publishes never enter the pool. The cap is
// far below pubsub's per-topic validation concurrency on these topics
// (gossipValidateConcurrency), so pubsub's own throttle, which drops after
// marking the id seen, engages only on a burst of decodes that outruns
// the scheduler.
//
// Failures (undecodable, a field out of range, a signature or certificate
// that does not verify) are counted per delivering peer. With a member list
// configured, a non-member past gossipFailBurst failures (refilled at
// gossipFailRate per second) is disconnected and denied for the gate's deny
// period, and its waiting messages are dropped; a member is only counted,
// never cut for what it relayed.

package hotstuff

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/libp2p/go-libp2p/core/peer"
)

const (
	// gossipVerifyWorkers is the number of concurrent signature checks.
	gossipVerifyWorkers = 4
	// gossipVerifyPending is the most messages waiting for a check.
	gossipVerifyPending = 256
	// gossipFailBurst / gossipFailRate: the failure budget of a delivering
	// peer (a token bucket). A non-member that exhausts it is cut off.
	gossipFailBurst = 16.0
	gossipFailRate  = 1.0
	// gossipValidateConcurrency is pubsub's per-topic validation
	// concurrency on the two verified topics (pubsub default 1024). A
	// message offered past it is dropped by pubsub after its id was
	// marked seen, an honest one included; the verify pool already bounds
	// the goroutines that wait (gossipVerifyPending + workers), so the
	// slots past that only absorb short decode bursts and the drops move
	// to the pool, which drops the flooding peer's messages first. Local:
	// nothing on the wire changes.
	gossipValidateConcurrency = 4096
)

// errGossipBadSignature: a gossiped message whose signature does not verify.
var errGossipBadSignature = errors.New("consensus gossip: signature does not verify")

// errGossipCutOff: the check was skipped because the delivering peer was
// cut off while the message waited (not a failure, not a check).
var errGossipCutOff = errors.New("consensus gossip: delivering peer cut off")

// verifyResult is the outcome of one queued check.
type verifyResult uint8

const (
	verifyOK      verifyResult = iota
	verifyFailed               // the check ran and failed
	verifyDropped              // evicted or stopped before the check ran
)

type verifyJob struct {
	from peer.ID
	run  func() error
	err  error
	done chan verifyResult // buffered: a worker never blocks on it
}

// gossipVerifier is the bounded verify pool. The zero value is unusable:
// build it with newGossipVerifier.
type gossipVerifier struct {
	mu     sync.Mutex
	cond   *sync.Cond
	queue  *list.List                  // FIFO of *verifyJob
	byPeer map[peer.ID][]*list.Element // FIFO per delivering peer
	cap    int
	closed bool

	verifies atomic.Uint64 // checks run
	failures atomic.Uint64 // checks failed
	dropped  atomic.Uint64 // evicted / purged / stopped unverified
}

// newGossipVerifier starts workers goroutines that stop when ctx ends.
func newGossipVerifier(ctx context.Context, workers, pending int) *gossipVerifier {
	v := &gossipVerifier{queue: list.New(), byPeer: make(map[peer.ID][]*list.Element), cap: pending}
	v.cond = sync.NewCond(&v.mu)
	for i := 0; i < workers; i++ {
		go v.worker()
	}
	go func() {
		<-ctx.Done()
		v.close()
	}()
	return v
}

// verify queues run for from and waits for its outcome. err is run's error
// when the result is verifyFailed. A nil pool runs the check inline.
func (v *gossipVerifier) verify(ctx context.Context, from peer.ID, run func() error) (verifyResult, error) {
	if v == nil {
		err := run()
		if errors.Is(err, errGossipCutOff) {
			return verifyDropped, nil
		}
		mxGossipVerifies.Inc()
		if err != nil {
			return verifyFailed, err
		}
		return verifyOK, nil
	}
	j := &verifyJob{from: from, run: run, done: make(chan verifyResult, 1)}
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		v.dropped.Add(1)
		mxGossipVerifyDropped.Inc()
		return verifyDropped, nil
	}
	if v.queue.Len() >= v.cap {
		v.evictLocked()
	}
	el := v.queue.PushBack(j)
	v.byPeer[from] = append(v.byPeer[from], el)
	v.cond.Signal()
	v.mu.Unlock()
	select {
	case r := <-j.done:
		return r, j.err
	case <-ctx.Done():
		return verifyDropped, nil
	}
}

// evictLocked drops the oldest waiting message of the peer with the most
// waiting messages. Caller holds v.mu.
func (v *gossipVerifier) evictLocked() {
	var worst peer.ID
	most := 0
	for id, els := range v.byPeer {
		if len(els) > most {
			worst, most = id, len(els)
		}
	}
	if most == 0 {
		return
	}
	v.removeLocked(worst, v.byPeer[worst][0])
}

// removeLocked takes el (pid's oldest waiting message) out of the queue
// and answers it verifyDropped. Caller holds v.mu.
func (v *gossipVerifier) removeLocked(pid peer.ID, el *list.Element) {
	j := v.queue.Remove(el).(*verifyJob)
	if els := v.byPeer[pid][1:]; len(els) > 0 {
		v.byPeer[pid] = els
	} else {
		delete(v.byPeer, pid)
	}
	v.dropped.Add(1)
	mxGossipVerifyDropped.Inc()
	j.done <- verifyDropped
}

// purge drops every waiting message delivered by pid (a peer just cut).
func (v *gossipVerifier) purge(pid peer.ID) {
	if v == nil {
		return
	}
	v.mu.Lock()
	for len(v.byPeer[pid]) > 0 {
		v.removeLocked(pid, v.byPeer[pid][0])
	}
	v.mu.Unlock()
}

func (v *gossipVerifier) close() {
	v.mu.Lock()
	v.closed = true
	for v.queue.Len() > 0 {
		j := v.queue.Front().Value.(*verifyJob)
		v.removeLocked(j.from, v.queue.Front())
	}
	v.cond.Broadcast()
	v.mu.Unlock()
}

// pendingLen is the number of waiting messages.
func (v *gossipVerifier) pendingLen() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.queue.Len()
}

func (v *gossipVerifier) worker() {
	for {
		v.mu.Lock()
		for v.queue.Len() == 0 && !v.closed {
			v.cond.Wait()
		}
		if v.closed {
			v.mu.Unlock()
			return
		}
		el := v.queue.Front()
		j := el.Value.(*verifyJob)
		// FIFO order is shared, so el is also the front of its peer's list.
		v.queue.Remove(el)
		if els := v.byPeer[j.from][1:]; len(els) > 0 {
			v.byPeer[j.from] = els
		} else {
			delete(v.byPeer, j.from)
		}
		v.mu.Unlock()
		err := j.run()
		if errors.Is(err, errGossipCutOff) {
			v.dropped.Add(1)
			mxGossipVerifyDropped.Inc()
			j.done <- verifyDropped
			continue
		}
		v.verifies.Add(1)
		mxGossipVerifies.Inc()
		if err != nil {
			v.failures.Add(1)
			j.err = err
			j.done <- verifyFailed
			continue
		}
		j.done <- verifyOK
	}
}

// verifyGossipMsg checks a decoded consensus message against the profile-1
// genesis set vs before it is forwarded: the signer's BLS signature for an
// individually signed message (Proposal, Vote, CommitVote, Timeout,
// NewView), a Proposal's JustifyQC and PrepareQC, the certificate of a
// PrepareQC message and of a Decide (bound to the message's view and block
// first). The SyncInfo attachments (a HighTC, a Timeout's HighQC, a
// NewView's TC) are left to the engine, which verifies them before any use:
// pin peers still re-send a TC they never verified, so an honest message may
// carry a bad one. It reads only the immutable signing domain, the
// profile-1 set fixed at InitEngine and the certificate cache, so it runs
// without e.mu.
func (e *ConsensusEngine) verifyGossipMsg(msg *ConsensusMsg, vs *ValidatorSet) error {
	if msg == nil || vs == nil {
		return errors.New("consensus gossip: nothing to verify against")
	}
	sig := func(signer ValidatorIndex, signature, signed []byte) error {
		pk, err := vs.GetPublicKey(signer)
		if err != nil {
			return err
		}
		if !VerifyBLSSignature(signature, pk, signed) {
			return errGossipBadSignature
		}
		return nil
	}
	switch p := msg.Payload.(type) {
	case *Proposal:
		// The certificates are not covered by the proposer's signature: a
		// copy carrying a bad JustifyQC or PrepareQC would otherwise pass
		// and be forwarded everywhere (as checkFutureMsg).
		if err := sig(p.Proposer, p.Signature, e.proposalSigningMessage(p.View, p.BlockHash)); err != nil {
			return err
		}
		if p.JustifyQC.View != 0 {
			if err := e.verifyQCAnyDomainWithSet(&p.JustifyQC, vs); err != nil {
				return err
			}
		}
		if p.PrepareQC != nil {
			return e.verifyQCWithSet(p.PrepareQC, vs)
		}
		return nil
	case *Vote:
		return sig(p.Voter, p.Signature, e.voteSigningMessage(p.View, p.BlockHash))
	case *CommitVote:
		return sig(p.Voter, p.Signature, e.commitSigningMessage(p.View, p.BlockHash))
	case *TimeoutMessage:
		return sig(p.Sender, p.Signature, e.timeoutSigningMessage(p.View))
	case *NewViewMsg:
		return sig(p.Leader, p.Signature, e.newViewSigningMessage(p.View))
	case *PrepareQCMsg:
		if p.QC.View != p.View || p.QC.BlockHash != p.BlockHash {
			return errors.New("consensus gossip: PrepareQC does not match its message")
		}
		return e.certCache.verifyQCCached(&p.QC, vs, e.voteSigningMessage(p.QC.View, p.QC.BlockHash), "QC")
	case *Decide:
		if p.CommitQC.View != p.View || p.CommitQC.BlockHash != p.BlockHash {
			return errors.New("consensus gossip: Decide does not match its CommitQC")
		}
		return e.certCache.verifyQCCached(&p.CommitQC, vs, e.commitSigningMessage(p.View, p.BlockHash), "CommitQC")
	}
	return fmt.Errorf("consensus gossip: no check for %T", msg.Payload)
}
