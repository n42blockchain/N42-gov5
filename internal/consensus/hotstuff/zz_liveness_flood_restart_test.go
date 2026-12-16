// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// T2 (gossip flood) and T3 (restart of a member that fell behind) on the
// liveness harness (zz_liveness_harness_test.go).
//
// T2 LAYER: there is no libp2p pubsub in this harness. The member's
// consensus subscription is modelled as what go-libp2p-pubsub hands it: one
// FIFO queue of consensusSubscriptionBuffer entries, filled with a
// non-blocking send that drops when full ("subscriber too slow"), drained
// by one goroutine calling the real Service.processConsensusMsg, exactly as
// subscribeMessages does for a validator-decoded message. Honest messages
// and the flood share that queue. Not modelled: pubsub's validation queue
// and throttle, gossipsub peer scoring, the per-peer limiter on the AM42
// consensus_msg stream (main only), and the late-gossip queue.

package hotstuff

import (
	"crypto/rand"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
)

// ltQueue is the member's subscription queue model.
type ltQueue struct {
	ch            chan ltQueued
	honestIn      atomic.Int64
	honestDropped atomic.Int64
	floodIn       atomic.Int64
	floodDropped  atomic.Int64
	processed     atomic.Int64
	floodBusy     atomic.Int64 // ns spent processing flood messages
}

type ltQueued struct {
	msg   ConsensusMsg
	from  peer.ID
	flood bool
}

func (q *ltQueue) push(m ltQueued) {
	if m.flood {
		q.floodIn.Add(1)
	} else {
		q.honestIn.Add(1)
	}
	select {
	case q.ch <- m:
	default:
		if m.flood {
			q.floodDropped.Add(1)
		} else {
			q.honestDropped.Add(1)
		}
	}
}

func ltRandHash() types.Hash {
	var h types.Hash
	_, _ = rand.Read(h[:])
	return h
}

// ltSigPool holds well-formed BLS signatures (valid G2 points) by a key
// outside the validator set over random messages: they pass every format
// check and fail only the pairing check, the most expensive rejection.
var ltSigPool [][]byte

func ltRandSig() []byte {
	if ltSigPool == nil {
		sk, err := bls.RandKey()
		if err != nil {
			panic(err)
		}
		for i := 0; i < 64; i++ {
			var m [32]byte
			_, _ = rand.Read(m[:])
			ltSigPool = append(ltSigPool, sk.Sign(m[:]).Marshal())
		}
	}
	var b [1]byte
	_, _ = rand.Read(b[:])
	return ltSigPool[int(b[0])%len(ltSigPool)]
}

// ltForged builds one decodable, field-valid consensus message that no
// validator signed: a proposal for the member's current view in its
// leader's name carrying a real (public) QC as justify, or a Round-1 /
// commit vote in another validator's name.
func ltForged(n *ltNet, i int) ConsensusMsg {
	e, _ := n.member()
	v := e.CurrentView()
	leader := LeaderForView(v, n.setup.vs)
	switch i % 3 {
	case 0:
		return ConsensusMsg{Type: MsgProposal, Payload: &Proposal{
			View: v, BlockHash: ltRandHash(), JustifyQC: e.LockedQC(), Proposer: leader, Signature: ltRandSig(),
		}}
	case 1:
		return ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: ltRandHash(), Voter: ValidatorIndex((n.m + 1) % len(n.nodes)), Signature: ltRandSig()}}
	default:
		return ConsensusMsg{Type: MsgCommitVote, Payload: &CommitVote{View: v, BlockHash: ltRandHash(), Voter: ValidatorIndex((n.m + 2) % len(n.nodes)), Signature: ltRandSig()}}
	}
}

// TestLivenessT2GossipFlood: an attacker peer floods the member's consensus
// subscription with forged messages for 20 s, as fast as one goroutine can
// enqueue, after a 10 s baseline; then 30 s without the flood. Measured:
// honest messages lost, the member's votes and commits during the flood,
// and how long after the flood stops it votes and commits again.
func TestLivenessT2GossipFlood(t *testing.T) {
	ltSkipShort(t)
	n := newLTNet(t, 4, ltMemberIx)
	ltRandSig() // build the signature pool before the flood
	q := &ltQueue{ch: make(chan ltQueued, consensusSubscriptionBuffer)}
	stop := make(chan struct{})
	defer close(stop)
	honestPeer, attacker := peer.ID("honest-relay"), peer.ID("attacker")
	go func() {
		for {
			select {
			case <-stop:
				return
			case m := <-q.ch:
				_, s := n.member()
				t0 := time.Now()
				msg := m.msg
				ltProcess(s, &msg, m.from)
				if m.flood {
					q.floodBusy.Add(int64(time.Since(t0)))
				}
				q.processed.Add(1)
			}
		}
	}()
	n.mu.Lock()
	n.inbox = func(msg ConsensusMsg) { q.push(ltQueued{msg: msg, from: honestPeer}) }
	n.mu.Unlock()

	t0 := time.Now()
	n.run(10*time.Second, ltGap, nil)
	baseVotes := len(n.memberSignedSince(t0))
	baseCommits := len(n.memberCommitsBetween(t0, time.Now()))

	baseMed, baseMax, _ := n.memberCommitLag(t0, time.Now())
	netAtStart := n.honestHeight()
	floodStart := time.Now()
	floodStop := make(chan struct{})
	floodDone := make(chan struct{})
	go func() {
		defer close(floodDone)
		for i := 0; ; i++ {
			select {
			case <-floodStop:
				return
			default:
			}
			q.push(ltQueued{msg: ltForged(n, i), from: attacker, flood: true})
		}
	}()
	honestDroppedBefore := q.honestDropped.Load()
	honestInBefore := q.honestIn.Load()
	n.run(20*time.Second, ltGap, nil)
	close(floodStop)
	<-floodDone
	floodEnd := time.Now()
	floodIn, floodDropped := q.floodIn.Load(), q.floodDropped.Load()
	honestIn := q.honestIn.Load() - honestInBefore
	honestDropped := q.honestDropped.Load() - honestDroppedBefore
	backlog := len(q.ch)
	votesDuring := 0
	for _, s := range n.memberSignedSince(floodStart) {
		if s.at.Before(floodEnd) {
			votesDuring++
		}
	}
	commitsDuring := len(n.memberCommitsBetween(floodStart, floodEnd))
	floodMed, floodMax, _ := n.memberCommitLag(floodStart, floodEnd)
	netAtEnd := n.honestHeight()
	mCanonAtEnd, _ := n.chain.heads()

	n.run(30*time.Second, ltGap, nil)
	end := time.Now()
	var firstVote, firstCommit time.Duration = -1, -1
	for _, s := range n.memberSignedSince(floodEnd) {
		if s.kind == MsgVote {
			firstVote = s.at.Sub(floodEnd)
			break
		}
	}
	if cs := n.memberCommitsBetween(floodEnd, end); len(cs) > 0 {
		firstCommit = cs[0].at.Sub(floodEnd)
	}
	processedFlood := floodIn - floodDropped
	perMsg := time.Duration(0)
	if processedFlood > 0 {
		perMsg = time.Duration(q.floodBusy.Load() / processedFlood)
	}
	canon, applied := n.chain.heads()
	t.Logf("T2 baseline 10 s: M signed %d votes, %d commits; M commit lag behind the first honest commit: median %v, max %v", baseVotes, baseCommits, baseMed.Round(time.Millisecond), baseMax.Round(time.Millisecond))
	t.Logf("T2 flood: M commit lag median %v, max %v; at flood stop M canonical %d vs network %d; timed-out views: baseline %d, flood %d, after %d",
		floodMed.Round(time.Millisecond), floodMax.Round(time.Millisecond), mCanonAtEnd, netAtEnd,
		n.timeoutsBetween(t0, floodStart), n.timeoutsBetween(floodStart, floodEnd), n.timeoutsBetween(floodEnd, end))
	inStep := n.memberInStepAfter(floodEnd, 100*time.Millisecond)
	t.Logf("T2 after the flood: M back in step (commit within 100 ms of the network) %v after the flood stopped", inStep.Round(time.Millisecond))
	t.Logf("T2 flood 20 s: forged enqueued %d, dropped at the full queue %d (processed ~%d, %v per forged message); honest messages for M %d, dropped %d (%.1f%%); M signed %d votes and committed %d blocks during the flood; queue backlog at flood stop %d; network height %d -> %d",
		floodIn, floodDropped, processedFlood, perMsg, honestIn, honestDropped, 100*float64(honestDropped)/float64(max(honestIn, 1)),
		votesDuring, commitsDuring, backlog, netAtStart, netAtEnd)
	t.Logf("T2 after the flood: first M vote %v, first M commit %v after the flood stopped; end: M canonical %d applied %d, network %d; M view %d, honest view %d",
		firstVote.Round(time.Millisecond), firstCommit.Round(time.Millisecond), canon, applied, n.honestHeight(),
		func() ViewNumber { e, _ := n.member(); return e.CurrentView() }(), n.honestView())
	if inStep < 0 {
		t.Fatal("STALL: M never got back in step with the network after the flood")
	}
	if firstVote < 0 || firstCommit < 0 {
		t.Fatalf("STALL: M did not vote (%v) or commit (%v) within 30 s after the flood stopped", firstVote, firstCommit)
	}
	if lag := n.honestHeight() - canon; lag > 3 {
		t.Fatalf("M ends %d blocks behind the network", lag)
	}
}

// TestLivenessT3RestartBehind: M runs 8 s, is killed, the network runs 12 s
// without it, and M restarts on the same store (Service.recoverState). It
// must reach the network head and vote again, never in a view at or below
// what its journal recorded (no double vote, no lower view).
func TestLivenessT3RestartBehind(t *testing.T) {
	ltSkipShort(t)
	n := newLTNet(t, 4, ltMemberIx)
	t0 := time.Now()
	n.run(8*time.Second, ltGap, nil)
	n.stopMember()
	time.Sleep(50 * time.Millisecond)
	journal := loadState(t, n.db)
	before := n.memberSignedSince(t0)
	canonAtStop, _ := n.chain.heads()

	n.run(12*time.Second, ltGap, nil)
	netAtRestart := n.honestHeight()
	restart := time.Now()
	if err := n.startMember(nil); err != nil {
		t.Fatalf("restart: %v", err)
	}
	e, _ := n.member()
	startView, honestAtRestart := e.CurrentView(), n.honestView()
	var caughtUp time.Duration = -1
	n.run(30*time.Second, ltGap, func(*ltBlock) {
		if caughtUp >= 0 {
			return
		}
		if c, _ := n.chain.heads(); c+2 >= n.honestHeight() && c > netAtRestart {
			caughtUp = time.Since(restart)
		}
	})
	after := n.memberSignedSince(restart)
	canon, applied := n.chain.heads()
	var firstVote time.Duration = -1
	var firstVoteView ViewNumber
	for _, s := range after {
		if s.kind == MsgVote {
			firstVote, firstVoteView = s.at.Sub(restart), s.view
			break
		}
	}
	t.Logf("T3: journal at stop: view %d, last vote %d, last commit vote %d, highest timeout %d; M canonical %d at stop; network %d at restart; M restarted in view %d (honest view %d)",
		journal.View, journal.LastVotedView, journal.LastCommitVotedView, journal.HighestTimeoutView, canonAtStop, netAtRestart, startView, honestAtRestart)
	t.Logf("T3: caught up to the network head %v after restart; first vote %v after restart in view %d; votes after restart %d; end: M canonical %d applied %d, network %d",
		caughtUp.Round(time.Millisecond), firstVote.Round(time.Millisecond), firstVoteView, len(after), canon, applied, n.honestHeight())
	if caughtUp < 0 {
		t.Fatalf("STALL: M did not reach the network head within 30 s (canonical %d, network %d)", canon, n.honestHeight())
	}
	if firstVote < 0 {
		t.Fatal("STALL: M did not vote within 30 s after restart")
	}
	for _, s := range after {
		floor := journal.LastVotedView
		if s.kind == MsgCommitVote {
			floor = journal.LastCommitVotedView
		}
		if s.view <= floor || s.view <= journal.HighestTimeoutView {
			t.Fatalf("restarted M signed %v in view %d, at or below its journal (vote %d, commit vote %d, timeout %d)",
				s.kind, s.view, journal.LastVotedView, journal.LastCommitVotedView, journal.HighestTimeoutView)
		}
	}
	seen := map[[2]uint64]types.Hash{}
	for _, s := range append(before, after...) {
		k := [2]uint64{uint64(s.kind), uint64(s.view)}
		if h, ok := seen[k]; ok && h != s.hash {
			t.Fatalf("M double-signed %v in view %d: %x and %x", s.kind, s.view, h[:4], s.hash[:4])
		}
		seen[k] = s.hash
	}
}
