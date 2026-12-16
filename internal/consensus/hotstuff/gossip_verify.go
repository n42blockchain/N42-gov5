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
// A message leaves the pool only with a verdict from its content. Every
// path that would end a message without one is closed:
//
//   - Members and non-members never share a budget. Waiting is bounded per
//     delivering peer (gossipVerifyPerPeer); non-members together also by
//     gossipVerifyPending. A non-member at its own cap is cut off below
//     pubsub (denied and disconnected, so nothing more of it reaches
//     validation) and its backlog is still verified; that backlog is
//     bounded by pubsub's validation concurrency and does not count
//     against the total. A member at its cap, or a non-member when the
//     non-member total is full, is answered Ignore (not forwarded) and its
//     message is kept for a late check with local delivery (the deferred
//     list). Workers alternate between the classes and, inside a class,
//     between the delivering peers.
//   - Pubsub's own validation throttle drops a message after marking it
//     seen; those messages come back through the P2P layer's throttled
//     handler into the same deferred list.
//   - The deferred list is bounded per member (gossipDeferredPerMember:
//     past it that member's own oldest is dropped) and for non-members
//     together (gossipDeferredMax: past it the oldest of the non-member
//     holding the most is dropped), counted in
//     hotstuff_gossip_deferred_dropped_total. That is the only loss left,
//     and it falls on the flooding peer's own messages: nothing a
//     non-member or another member does evicts a member's message.
//   - None of it depends on this node's view: a node far behind the
//     network, or just restarted, treats honest messages the same.
//
// A deferred message that verifies is handed to the engine (the late-message
// path) or committed (Decide follower); it is not forwarded by this node,
// whose id for it is already seen, but every other hop forwards its own
// copy. Own publishes never enter the pool.
//
// Failures (undecodable, a field out of range, a signature or certificate
// that does not verify) are counted per delivering peer. With a member list
// configured, a non-member past gossipFailBurst failures (refilled at
// gossipFailRate per second) is disconnected and denied for the gate's deny
// period; a member is only counted, never cut for what it relayed.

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
	// gossipVerifyPending is the most messages waiting for a verdict from
	// every peer together (a cut-off non-member's backlog included),
	// gossipVerifyPerPeer from one delivering peer that is not cut off.
	gossipVerifyPending = 2048
	gossipVerifyPerPeer = 64
	// gossipDeferredMax bounds the non-members' messages kept for a late
	// check, gossipDeferredPerMember each member's (its own share).
	gossipDeferredMax       = 1024
	gossipDeferredPerMember = 256
	// gossipFailBurst / gossipFailRate: the failure budget of a delivering
	// peer (a token bucket). A non-member that exhausts it is cut off.
	gossipFailBurst = 16.0
	gossipFailRate  = 1.0
	// gossipValidateConcurrency is pubsub's per-topic validation
	// concurrency on the two verified topics (pubsub default 1024). A
	// message offered past it is dropped by pubsub after its id was
	// marked seen; the throttled handler brings it back to the deferred
	// list. The pool bounds the goroutines that wait (gossipVerifyPending
	// plus workers), so slots past that only absorb short decode bursts
	// and the throttle rarely engages. Local: nothing on the wire changes.
	gossipValidateConcurrency = 4096
)

// errGossipBadSignature: a gossiped message whose signature does not verify.
var errGossipBadSignature = errors.New("consensus gossip: signature does not verify")

// verifyResult is the outcome of one check.
type verifyResult uint8

const (
	verifyOK       verifyResult = iota
	verifyFailed                // the check ran and failed
	verifyDeferred              // kept for a late check: answer Ignore now
	verifyStopped               // the service is stopping
)

type verifyJob struct {
	from  peer.ID
	class int
	run   func() error
	err  error
	// done receives the verdict of a waited check; after is called with
	// the outcome of a deferred one.
	done  chan verifyResult
	after func(error)
}

// peerQueues holds per delivering peer FIFOs served round-robin, so a
// peer with a long backlog (a flooder, or a non-member just cut off) delays
// each other peer by at most one check per turn.
type peerQueues struct {
	jobs map[peer.ID][]*verifyJob
	ring *list.List // of peer.ID, the peers with jobs, in turn order
	n    int
}

func newPeerQueues() peerQueues {
	return peerQueues{jobs: make(map[peer.ID][]*verifyJob), ring: list.New()}
}

func (q *peerQueues) push(j *verifyJob) {
	if len(q.jobs[j.from]) == 0 {
		q.ring.PushBack(j.from)
	}
	q.jobs[j.from] = append(q.jobs[j.from], j)
	q.n++
}

// pop takes the next peer's oldest job.
func (q *peerQueues) pop() *verifyJob {
	el := q.ring.Front()
	pid := el.Value.(peer.ID)
	q.ring.Remove(el)
	return q.take(pid, true)
}

// take removes pid's oldest job; requeue puts pid back at the end of the
// ring when it has more (pop already took pid off the ring).
func (q *peerQueues) take(pid peer.ID, requeue bool) *verifyJob {
	js := q.jobs[pid]
	j := js[0]
	js[0] = nil
	q.n--
	if len(js) > 1 {
		q.jobs[pid] = js[1:]
		if requeue {
			q.ring.PushBack(pid)
		}
		return j
	}
	delete(q.jobs, pid)
	if !requeue {
		for el := q.ring.Front(); el != nil; el = el.Next() {
			if el.Value.(peer.ID) == pid {
				q.ring.Remove(el)
				break
			}
		}
	}
	return j
}

// heaviest is the peer with the most jobs ("" when empty).
func (q *peerQueues) heaviest() peer.ID {
	var worst peer.ID
	most := 0
	for id, js := range q.jobs {
		if len(js) > most {
			worst, most = id, len(js)
		}
	}
	return worst
}

// Peer classes: a configured member and everyone else never share a
// budget. Without a member list every peer is in classOther.
const (
	classMember = 0
	classOther  = 1
)

// gossipVerifier is the bounded verify pool. The zero value is unusable:
// build it with newGossipVerifier.
type gossipVerifier struct {
	mu       sync.Mutex
	cond     *sync.Cond
	waited   [2]peerQueues // per class: checks a pubsub validator waits on
	deferred [2]peerQueues // per class: late checks, run when nothing waits
	turn     int           // class served first by the next worker pick
	pending  int           // classOther total, cut-off backlogs excluded
	perPeer  int
	defMax   int // classOther deferred total
	defPeer  int // deferred per member (its reserved share)
	closed   bool
	// cut marks the non-members cut off at their cap while they still
	// have checks waiting; cutN counts those checks, which do not count
	// against pending (pubsub's validation concurrency bounds them).
	cut  map[peer.ID]bool
	cutN int
	// isMember classifies a delivering peer (nil: nobody is a member).
	isMember func(peer.ID) bool
	// cutOff, when set, is asked about a non-member at its own cap: true
	// when it is now cut off (its backlog is then still verified).
	cutOff func(peer.ID) bool

	verifies        atomic.Uint64 // checks run
	failures        atomic.Uint64 // checks failed
	deferredN       atomic.Uint64 // messages kept for a late check
	deferredDropped atomic.Uint64 // deferred messages dropped unchecked
}

// newGossipVerifier starts workers goroutines that stop when ctx ends.
func newGossipVerifier(ctx context.Context, workers int) *gossipVerifier {
	v := &gossipVerifier{
		waited:   [2]peerQueues{newPeerQueues(), newPeerQueues()},
		deferred: [2]peerQueues{newPeerQueues(), newPeerQueues()},
		cut:      make(map[peer.ID]bool),
		pending:  gossipVerifyPending, perPeer: gossipVerifyPerPeer,
		defMax: gossipDeferredMax, defPeer: gossipDeferredPerMember,
	}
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

func (v *gossipVerifier) classOf(pid peer.ID) int {
	if v.isMember != nil && v.isMember(pid) {
		return classMember
	}
	return classOther
}

// verify checks run for from and waits for its verdict; err is run's error
// when the result is verifyFailed. When from is at its cap (and is not a
// non-member just cut off) or the non-member pool is full, run is kept for
// a late check instead, after gets its outcome, and the result is
// verifyDeferred. A nil pool runs the check inline.
func (v *gossipVerifier) verify(ctx context.Context, from peer.ID, run func() error, after func(error)) (verifyResult, error) {
	if v == nil {
		mxGossipVerifies.Inc()
		if err := run(); err != nil {
			return verifyFailed, err
		}
		return verifyOK, nil
	}
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return verifyStopped, nil
	}
	c := v.classOf(from)
	if v.mustDeferLocked(from, c) {
		v.deferLocked(from, c, run, after)
		v.mu.Unlock()
		return verifyDeferred, nil
	}
	j := &verifyJob{from: from, class: c, run: run, done: make(chan verifyResult, 1)}
	v.waited[c].push(j)
	if v.cut[from] {
		v.cutN++
	}
	v.cond.Signal()
	v.mu.Unlock()
	select {
	case r := <-j.done:
		return r, j.err
	case <-ctx.Done():
		return verifyStopped, nil
	}
}

// mustDeferLocked reports whether a message from from (class c) is kept
// for a late check instead of waiting. A member is bounded only by its own
// cap; non-members also by their shared total. Caller holds v.mu.
func (v *gossipVerifier) mustDeferLocked(from peer.ID, c int) bool {
	if v.cut[from] {
		return false
	}
	if len(v.waited[c].jobs[from]) >= v.perPeer {
		// A non-member at its cap is cut off below pubsub; what it already
		// delivered still gets a verdict. A member is deferred.
		if c == classMember || v.cutOff == nil || !v.cutOff(from) {
			return true
		}
		v.cut[from] = true
		v.cutN += len(v.waited[c].jobs[from])
		return false
	}
	return c == classOther && v.waited[classOther].n-v.cutN >= v.pending
}

// deferJob keeps run for a late check (a message pubsub throttled).
func (v *gossipVerifier) deferJob(from peer.ID, run func() error, after func(error)) {
	if v == nil {
		after(run())
		return
	}
	v.mu.Lock()
	if !v.closed {
		v.deferLocked(from, v.classOf(from), run, after)
	}
	v.mu.Unlock()
}

// deferLocked queues a late check. A member has its own share
// (defPeer): at it, its own oldest deferred message is dropped. Non-members
// share defMax: at it, the oldest deferred message of the non-member with
// the most is dropped. One class never evicts the other, and a member never
// evicts another member. Caller holds v.mu.
func (v *gossipVerifier) deferLocked(from peer.ID, c int, run func() error, after func(error)) {
	q := &v.deferred[c]
	drop := peer.ID("")
	switch {
	case c == classMember && len(q.jobs[from]) >= v.defPeer:
		drop = from
	case c == classOther && q.n >= v.defMax:
		drop = q.heaviest()
	}
	if drop != "" {
		q.take(drop, false)
		v.deferredDropped.Add(1)
		mxGossipDeferredDropped.Inc()
	}
	q.push(&verifyJob{from: from, class: c, run: run, after: after})
	v.deferredN.Add(1)
	mxGossipDeferred.Inc()
	v.cond.Signal()
}

func (v *gossipVerifier) close() {
	v.mu.Lock()
	v.closed = true
	for c := range v.waited {
		for v.waited[c].n > 0 {
			v.waited[c].pop().done <- verifyStopped
		}
	}
	clear(v.cut)
	v.cutN = 0
	v.cond.Broadcast()
	v.mu.Unlock()
}

// pendingLen is the number of messages waiting for a verdict.
func (v *gossipVerifier) pendingLen() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.waited[0].n + v.waited[1].n
}

// deferredLen is the number of messages kept for a late check.
func (v *gossipVerifier) deferredLen() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.deferred[0].n + v.deferred[1].n
}

// nextLocked takes the next job: waited checks before deferred ones; the
// two classes alternate, and inside a class the delivering peers take
// turns, so neither class nor any one peer holds the workers. Caller holds
// v.mu and has checked there is a job.
func (v *gossipVerifier) nextLocked() *verifyJob {
	for _, qs := range []*[2]peerQueues{&v.waited, &v.deferred} {
		for k := 0; k < 2; k++ {
			c := (v.turn + k) % 2
			if qs[c].n == 0 {
				continue
			}
			v.turn = 1 - c
			j := qs[c].pop()
			if qs == &v.waited && v.cut[j.from] {
				v.cutN--
				if len(qs[c].jobs[j.from]) == 0 {
					delete(v.cut, j.from)
				}
			}
			return j
		}
	}
	return nil
}

// worker runs checks as nextLocked orders them.
func (v *gossipVerifier) worker() {
	for {
		v.mu.Lock()
		for v.waited[0].n+v.waited[1].n+v.deferred[0].n+v.deferred[1].n == 0 && !v.closed {
			v.cond.Wait()
		}
		if v.closed {
			v.mu.Unlock()
			return
		}
		j := v.nextLocked()
		v.mu.Unlock()
		err := j.run()
		v.verifies.Add(1)
		mxGossipVerifies.Inc()
		if err != nil {
			v.failures.Add(1)
		}
		if j.done == nil {
			j.after(err)
			continue
		}
		j.err = err
		if err != nil {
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
// first), a Timeout's HighQC and a NewView's TC (the engine refuses the
// message without them). The SyncInfo HighTC attachment is not part of the
// verdict (verifySyncInfo): pin peers still re-send a TC they never
// verified, so an honest message may carry a bad one. It reads only the immutable signing domain, the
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
	// A Timeout's HighQC and a NewView's TC are not covered by the signer's
	// signature either (forward_once.go lists the signing roots), and the
	// engine refuses the whole message when they do not verify
	// (timeout.go): checked here, so the one copy forward_once.go lets
	// through is a copy the engine accepts.
	case *Vote:
		return sig(p.Voter, p.Signature, e.voteSigningMessage(p.View, p.BlockHash))
	case *CommitVote:
		return sig(p.Voter, p.Signature, e.commitSigningMessage(p.View, p.BlockHash))
	case *TimeoutMessage:
		if err := sig(p.Sender, p.Signature, e.timeoutSigningMessage(p.View)); err != nil {
			return err
		}
		if p.HighQC.View != 0 {
			return e.verifyQCAnyDomainWithSet(&p.HighQC, vs)
		}
		return nil
	case *NewViewMsg:
		if err := sig(p.Leader, p.Signature, e.newViewSigningMessage(p.View)); err != nil {
			return err
		}
		return e.verifyCarriedTC(&p.TimeoutCert, vs)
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

// verifySyncInfo checks the SyncInfo HighTC a Vote, CommitVote or Timeout
// carries (nil when it has none). Not part of the gossip verdict
// (verifyGossipMsg); forward_once.go uses it to tell a copy whose
// attachment verifies from one whose attachment does not.
func (e *ConsensusEngine) verifySyncInfo(msg *ConsensusMsg, vs *ValidatorSet) error {
	switch p := msg.Payload.(type) {
	case *Vote:
		return e.verifyCarriedTC(p.HighTC, vs)
	case *CommitVote:
		return e.verifyCarriedTC(p.HighTC, vs)
	case *TimeoutMessage:
		return e.verifyCarriedTC(p.HighTC, vs)
	}
	return nil
}

// verifyCarriedTC checks a carried TC (nil: none) and the high QC it
// carries in turn, neither covered by the carrier's signature.
func (e *ConsensusEngine) verifyCarriedTC(tc *TimeoutCertificate, vs *ValidatorSet) error {
	if tc == nil {
		return nil
	}
	if err := e.verifyTCWithSet(tc, vs); err != nil {
		return err
	}
	if tc.HighQC.View != 0 {
		return e.verifyQCAnyDomainWithSet(&tc.HighQC, vs)
	}
	return nil
}
