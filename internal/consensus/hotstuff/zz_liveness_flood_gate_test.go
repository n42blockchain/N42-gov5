// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// T2 rerun with the consensus member gate (member_gate.go) on M, on the
// liveness harness (zz_liveness_harness_test.go) and the T2 subscription
// queue model (zz_liveness_flood_restart_test.go).
//
// LAYER: as T2, no libp2p. What the gossip topic validator does before
// decode is modelled by calling the real memberGate.admit with the
// delivering peer before a message enters M's subscription queue, as the
// validator does before pubsub delivers. Honest messages arrive from the
// peer id of the member that sent them (a full static mesh). A disconnect
// by the gate stops the flooder: a non-member for good (it is denied), a
// member for 1 s, after which it reconnects (static redial) and resumes.

package hotstuff

import (
	"fmt"
	"sort"
	gosync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

func ltMemberPeer(i int) peer.ID { return peer.ID(fmt.Sprintf("member-%d", i)) }

// ltFromPeer is the member peer that delivered msg to M: the signer's for
// a signed message, the leader's for a certificate.
func ltFromPeer(n *ltNet, msg ConsensusMsg) peer.ID {
	if idx, ok := messageSenderIndex(&msg); ok {
		return ltMemberPeer(int(idx))
	}
	return ltMemberPeer(n.leaderFor(messageView(msg)))
}

type ltGateFloodResult struct {
	baseMed, baseMax         time.Duration
	floodMed, floodMax       time.Duration
	baseTimeouts, floodTO    int
	baseViewLag, floodViewLg ViewNumber
	floodIn, floodAdmitted   int64
	honestIn, honestDropped  int64
	honestGated              int64
	ownDrops                 uint64
	votesDuring, commitsDur  int
	disconnects              []time.Duration
	netStart, netEnd, mCanon uint64
}

// ltGateFlood runs T2 with M gated: 10 s baseline, 20 s flood from
// attacker (in members or not), 10 s after.
func ltGateFlood(t *testing.T, attacker peer.ID, attackerIsMember bool) ltGateFloodResult {
	n := newLTNet(t, 4, ltMemberIx)
	ltRandSig()
	members := []peer.ID{}
	for i := 0; i < 4; i++ {
		if i != ltMemberIx {
			members = append(members, ltMemberPeer(i))
		}
	}
	if attackerIsMember {
		members = append(members, attacker)
	}
	_, s := n.member()
	gate := newMemberGate(MemberGateConfig{Members: members}, ltMemberPeer(ltMemberIx))
	s.memberGate = gate
	var floodStartAt atomic.Int64
	var discMu gosync.Mutex
	var disconnects []time.Duration
	var pausedUntil atomic.Int64 // unix ns; the flooder sends nothing before
	gate.disconnect = func(pid peer.ID, deny time.Duration) {
		if pid != attacker {
			t.Errorf("honest peer %s disconnected", pid)
			return
		}
		discMu.Lock()
		disconnects = append(disconnects, time.Since(time.Unix(0, floodStartAt.Load())))
		discMu.Unlock()
		pause := time.Second // a member redials
		if deny > 0 {
			pause = deny
		}
		pausedUntil.Store(time.Now().Add(pause).UnixNano())
	}

	q := &ltQueue{ch: make(chan ltQueued, consensusSubscriptionBuffer)}
	var honestGated atomic.Int64
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case m := <-q.ch:
				_, s := n.member()
				msg := m.msg
				ltProcess(s, &msg, m.from)
				q.processed.Add(1)
			}
		}
	}()
	n.mu.Lock()
	n.inbox = func(msg ConsensusMsg) {
		from := ltFromPeer(n, msg)
		if gate.admit(from, time.Now()) != gateAdmit {
			honestGated.Add(1)
			return
		}
		q.push(ltQueued{msg: msg, from: from})
	}
	n.mu.Unlock()

	// View lag sampler: honest view minus M's view, max per window.
	var lagMu gosync.Mutex
	var maxLag ViewNumber
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
			e, _ := n.member()
			h, m := n.honestView(), e.CurrentView()
			if h > m {
				lagMu.Lock()
				if h-m > maxLag {
					maxLag = h - m
				}
				lagMu.Unlock()
			}
		}
	}()
	takeLag := func() ViewNumber {
		lagMu.Lock()
		defer lagMu.Unlock()
		l := maxLag
		maxLag = 0
		return l
	}

	var r ltGateFloodResult
	t0 := time.Now()
	n.run(10*time.Second, ltGap, nil)
	r.baseMed, r.baseMax, _ = n.memberCommitLag(t0, time.Now())
	r.baseViewLag = takeLag()
	r.netStart = n.honestHeight()
	ownBefore := mxOutputDrops.Get() + mxOwnOutputDrops.Get()
	floodStart := time.Now()
	floodStartAt.Store(floodStart.UnixNano())
	honestInBefore, honestDroppedBefore, gatedBefore := q.honestIn.Load(), q.honestDropped.Load(), honestGated.Load()
	floodStop := make(chan struct{})
	floodDone := make(chan struct{})
	var admitted atomic.Int64
	go func() {
		defer close(floodDone)
		for i := 0; ; i++ {
			select {
			case <-floodStop:
				return
			default:
			}
			if until := pausedUntil.Load(); until != 0 && time.Now().UnixNano() < until {
				time.Sleep(time.Millisecond)
				continue
			}
			q.floodIn.Add(1)
			if gate.admit(attacker, time.Now()) != gateAdmit {
				continue // Ignored by the validator before decode
			}
			admitted.Add(1)
			q.floodIn.Add(-1) // push counts it again
			q.push(ltQueued{msg: ltForged(n, i), from: attacker, flood: true})
		}
	}()
	n.run(20*time.Second, ltGap, nil)
	close(floodStop)
	<-floodDone
	floodEnd := time.Now()
	r.floodViewLg = takeLag()
	r.floodMed, r.floodMax, _ = n.memberCommitLag(floodStart, floodEnd)
	r.baseTimeouts, r.floodTO = n.timeoutsBetween(t0, floodStart), n.timeoutsBetween(floodStart, floodEnd)
	r.floodIn, r.floodAdmitted = q.floodIn.Load(), admitted.Load()
	r.honestIn = q.honestIn.Load() - honestInBefore
	r.honestDropped = q.honestDropped.Load() - honestDroppedBefore
	r.honestGated = honestGated.Load() - gatedBefore
	r.ownDrops = mxOutputDrops.Get() + mxOwnOutputDrops.Get() - ownBefore
	for _, sg := range n.memberSignedSince(floodStart) {
		if sg.at.Before(floodEnd) {
			r.votesDuring++
		}
	}
	r.commitsDur = len(n.memberCommitsBetween(floodStart, floodEnd))
	r.netEnd = n.honestHeight()
	r.mCanon, _ = n.chain.heads()
	n.run(10*time.Second, ltGap, nil)
	discMu.Lock()
	r.disconnects = append([]time.Duration(nil), disconnects...)
	discMu.Unlock()
	sort.Slice(r.disconnects, func(i, j int) bool { return r.disconnects[i] < r.disconnects[j] })
	if canon, _ := n.chain.heads(); n.honestHeight()-canon > 3 {
		t.Errorf("M ends %d blocks behind the network", n.honestHeight()-canon)
	}
	return r
}

func ltLogGateFlood(t *testing.T, label string, r ltGateFloodResult) {
	t.Logf("%s baseline 10 s: M commit lag median %v max %v; max view lag %d; timed-out views %d",
		label, r.baseMed.Round(time.Millisecond), r.baseMax.Round(time.Millisecond), r.baseViewLag, r.baseTimeouts)
	t.Logf("%s flood 20 s: M commit lag median %v max %v; max view lag %d; timed-out views %d; M signed %d, committed %d; network %d -> %d, M canonical %d at flood stop",
		label, r.floodMed.Round(time.Millisecond), r.floodMax.Round(time.Millisecond), r.floodViewLg, r.floodTO,
		r.votesDuring, r.commitsDur, r.netStart, r.netEnd, r.mCanon)
	t.Logf("%s flood traffic: forged offered %d, admitted past the gate %d; honest for M %d, gated %d, dropped at the queue %d; own-output drops %d; flooder disconnects at %v",
		label, r.floodIn, r.floodAdmitted, r.honestIn, r.honestGated, r.honestDropped, r.ownDrops, r.disconnects)
}

// TestLivenessT2GossipFloodGated: the T2 forged-signature flood from ONE
// non-member peer, with M's member gate on. Pass: M's view lag at most one
// view, no own output dropped, no honest message gated or dropped, the
// flooder disconnected, nothing forged admitted.
func TestLivenessT2GossipFloodGated(t *testing.T) {
	ltSkipShort(t)
	r := ltGateFlood(t, "attacker", false)
	ltLogGateFlood(t, "T2-gated non-member", r)
	if r.floodViewLg > 1 {
		t.Errorf("M lagged %d views during the flood, want at most 1", r.floodViewLg)
	}
	if r.ownDrops != 0 || r.honestGated != 0 || r.honestDropped != 0 {
		t.Errorf("own drops %d, honest gated %d, honest dropped %d; want 0", r.ownDrops, r.honestGated, r.honestDropped)
	}
	if r.floodAdmitted != 0 {
		t.Errorf("%d forged messages from a non-member admitted", r.floodAdmitted)
	}
	if len(r.disconnects) == 0 || r.disconnects[0] > 2*time.Second {
		t.Errorf("non-member flooder disconnects %v, want one within 2 s", r.disconnects)
	}
}

// TestLivenessT2GossipFloodMemberKey: the same flood from a configured
// member peer (forged signatures, far over its budget). Measured: how much
// gets past the per-peer bucket, M's lag, own drops and whether the member
// is cut off (10 s at 4x its budget). Asserted: no own drop, no honest
// message lost, the flooder disconnected at least once.
func TestLivenessT2GossipFloodMemberKey(t *testing.T) {
	ltSkipShort(t)
	r := ltGateFlood(t, "byzantine-member", true)
	ltLogGateFlood(t, "T2-gated member-key", r)
	if r.ownDrops != 0 || r.honestGated != 0 || r.honestDropped != 0 {
		t.Errorf("own drops %d, honest gated %d, honest dropped %d; want 0", r.ownDrops, r.honestGated, r.honestDropped)
	}
	if len(r.disconnects) == 0 {
		t.Error("member flooding at many times its budget for 20 s was never disconnected")
	}
}
