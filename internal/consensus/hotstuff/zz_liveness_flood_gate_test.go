// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// T2 rerun with verify-before-forward on M's consensus gossip topic
// (gossip_verify.go, gossip_validator.go) and M's member list, on the
// liveness harness (zz_liveness_harness_test.go) and the T2 subscription
// queue model (zz_liveness_flood_restart_test.go).
//
// LAYER: as T2, no libp2p. Every message for M, honest or forged, is
// encoded to its gossip bytes and judged by M's real consensus topic
// validator (decode, field checks, age, BLS through the bounded verify
// pool), each call on its own goroutine as pubsub runs async validators,
// under pubsub's per-topic validation concurrency (gossipValidateConcurrency: a message offered
// past it is dropped, as pubsub's throttle does). An Accept enters M's
// subscription queue; a late message reaches the engine through the late
// loop. Honest messages arrive from the peer id of the member that sent
// them (a full static mesh). A cut-off by the member list stops a
// non-member flooder for good (it is denied).
package hotstuff

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"sort"
	gosync "sync"
	"sync/atomic"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pubsubpb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/internal/p2p/encoder"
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
	honestGated              int64 // honest messages Ignored, late ones excluded
	honestThrottled          int64 // honest messages past the validation concurrency
	honestRewrapped          int64 // honest copies Ignored as content already forwarded
	floodDelivered           int64 // forged messages that reached the validator
	verifies                 uint64
	deferred, deferDropped   uint64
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
	var honestGated, honestThrottled, honestRewrapped, floodDelivered, lateIn atomic.Int64
	var forwardedKeys gosync.Map // forwardKey of every honest message accepted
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
	// M's consensus topic validator and its late loop.
	enc := &encoder.SszNetworkEncoder{}
	late := make(chan lateGossip, lateGossipQueue)
	val := s.consensusTopicValidator(enc, late)
	go func() {
		for {
			select {
			case <-stop:
				return
			case g := <-late:
				lateIn.Add(1)
				_, s := n.member()
				ltProcess(s, g.msg, g.from)
			}
		}
	}()
	encode := func(msg *ConsensusMsg) []byte {
		raw, err := EncodeConsensusMsg(msg)
		if err != nil {
			panic(err)
		}
		var buf bytes.Buffer
		if _, err := enc.EncodeGossip(&buf, &rawSSZMarshaler{data: raw}); err != nil {
			panic(err)
		}
		return buf.Bytes()
	}
	slots := make(chan struct{}, gossipValidateConcurrency) // pubsub's per-topic validation concurrency
	var admitted atomic.Int64
	validate := func(msg ConsensusMsg, from peer.ID, flood bool) {
		data := encode(&msg)
		select {
		case slots <- struct{}{}:
		default:
			if !flood {
				honestThrottled.Add(1)
			}
			return
		}
		if flood {
			floodDelivered.Add(1)
		}
		go func() {
			defer func() { <-slots }()
			pm := &pubsub.Message{Message: &pubsubpb.Message{Data: data}}
			e, _ := n.member()
			current := classifyGossipAge(&msg, ViewNumber(e.viewHint.Load())) == gossipCurrent
			k, _, _, _, _ := forwardKeyOf(&msg)
			if val(context.Background(), from, pm) != pubsub.ValidationAccept {
				if !flood && current {
					if _, ok := forwardedKeys.Load(k); ok {
						honestRewrapped.Add(1) // forward_once.go: content already forwarded
					} else {
						honestGated.Add(1)
					}
				}
				return
			}
			if flood {
				admitted.Add(1)
			} else {
				forwardedKeys.Store(k, true)
			}
			q.push(ltQueued{msg: *pm.ValidatorData.(*decodedGossip).msg, from: from, flood: flood})
		}()
	}
	n.mu.Lock()
	n.inbox = func(msg ConsensusMsg) { validate(msg, ltFromPeer(n, msg), false) }
	n.mu.Unlock()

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
	throttledBefore := honestThrottled.Load()
	gv := s.gossipVerify
	verifiesBefore, deferredBefore, deferDroppedBefore := gv.verifies.Load(), gv.deferredN.Load(), gv.deferredDropped.Load()
	rewrappedBefore, floodDeliveredBefore := honestRewrapped.Load(), floodDelivered.Load()
	floodStop := make(chan struct{})
	floodDone := make(chan struct{})
	var offered atomic.Int64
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
			offered.Add(1)
			validate(ltForged(n, i), attacker, true)
		}
	}()
	n.run(20*time.Second, ltGap, nil)
	close(floodStop)
	<-floodDone
	floodEnd := time.Now()
	r.floodViewLg = takeLag()
	r.floodMed, r.floodMax, _ = n.memberCommitLag(floodStart, floodEnd)
	r.baseTimeouts, r.floodTO = n.timeoutsBetween(t0, floodStart), n.timeoutsBetween(floodStart, floodEnd)
	r.floodIn, r.floodAdmitted = offered.Load(), admitted.Load()
	r.honestThrottled = honestThrottled.Load() - throttledBefore
	r.verifies = gv.verifies.Load() - verifiesBefore
	r.deferred = gv.deferredN.Load() - deferredBefore
	r.deferDropped = gv.deferredDropped.Load() - deferDroppedBefore
	r.honestRewrapped = honestRewrapped.Load() - rewrappedBefore
	r.floodDelivered = floodDelivered.Load() - floodDeliveredBefore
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
	t.Logf("%s flood traffic: forged offered %d, reached the validator %d, accepted %d; checks %d, deferred %d, dropped at the deferred bound %d; honest for M accepted %d, ignored (not late) %d, ignored as content already forwarded %d, throttled %d, dropped at the queue %d; own-output drops %d; flooder disconnects at %v",
		label, r.floodIn, r.floodDelivered, r.floodAdmitted, r.verifies, r.deferred, r.deferDropped, r.honestIn, r.honestGated, r.honestRewrapped, r.honestThrottled, r.honestDropped, r.ownDrops, r.disconnects)
}

// TestLivenessT2GossipFloodGated: a non-member floods forged consensus
// messages at M as fast as it can. Asserted: no forged message accepted, no
// honest message ignored, throttled or dropped, no own drop, M at most one
// view behind, the flooder cut off within 2 s.
func TestLivenessT2GossipFloodGated(t *testing.T) {
	ltSkipShort(t)
	r := ltGateFlood(t, "attacker", false)
	ltLogGateFlood(t, "T2-verified non-member", r)
	if r.floodViewLg > 1 {
		t.Errorf("M lagged %d views during the flood, want at most 1", r.floodViewLg)
	}
	ltCheckHonest(t, r, 0)
	// The cut-off flooder's backlog waits for its checks (pubsub's
	// validation concurrency bounds it): nothing is deferred, nothing is
	// dropped unjudged.
	if r.deferred != 0 || r.deferDropped != 0 {
		t.Errorf("%d messages deferred, %d dropped at the deferred bound; want 0 and 0", r.deferred, r.deferDropped)
	}
	if len(r.disconnects) == 0 || r.disconnects[0] > 2*time.Second {
		t.Errorf("non-member flooder disconnects %v, want one within 2 s", r.disconnects)
	}
}

// ltCheckHonest asserts the flood cost nothing honest past the validation
// concurrency: at most maxThrottled honest messages offered while every
// validation slot was taken.
func ltCheckHonest(t *testing.T, r ltGateFloodResult, maxThrottled int64) {
	t.Helper()
	if r.floodAdmitted != 0 {
		t.Errorf("%d forged messages accepted", r.floodAdmitted)
	}
	if r.ownDrops != 0 || r.honestGated != 0 || r.honestDropped != 0 || r.honestThrottled > maxThrottled {
		t.Errorf("own drops %d, honest ignored %d, dropped %d, throttled %d; want 0, 0, 0, at most %d",
			r.ownDrops, r.honestGated, r.honestDropped, r.honestThrottled, maxThrottled)
	}
}

// The member-key flood: a configured member peer floods forged messages as
// fast as one goroutine can encode them (~400k/s). A member is never cut off
// for what it relays: every forged message reaches the bounded pool; past
// its per-peer cap they are deferred (Ignored, judged later), and past the
// deferred bound the member's oldest deferred message is dropped. Two
// variants:
//
//   - TestLivenessT2GossipFloodMemberKeySafety runs in every package run and
//     asserts only what must hold whatever CPU M gets: no forged message
//     accepted, no honest message ignored by the validator or dropped at the
//     queue, no own output dropped, the member never cut off.
//
//   - TestLivenessT2GossipFloodMemberKeySolo adds the performance bounds
//     (commit lag, view lag, timed-out views, honest messages throttled by
//     the validation concurrency). They hold only when the test has the CPU
//     to itself, so it is skipped unless N42_SOLO_FLOOD=1. Run it alone:
//
//     N42_SOLO_FLOOD=1 go test -tags nosqlite,noboltdb -count=1 -v \
//     -run 'TestLivenessT2GossipFloodMemberKeySolo$' ./internal/consensus/hotstuff/
func TestLivenessT2GossipFloodMemberKeySafety(t *testing.T) {
	ltSkipShort(t)
	r := ltGateFlood(t, "byzantine-member", true)
	ltLogGateFlood(t, "T2-verified member-key (safety)", r)
	ltCheckMemberKeySafety(t, r)
}

func ltCheckMemberKeySafety(t *testing.T, r ltGateFloodResult) {
	t.Helper()
	ltCheckHonest(t, r, r.honestThrottled)
	if len(r.disconnects) != 0 {
		t.Errorf("member cut off at %v for what it relayed", r.disconnects)
	}
}

// Solo bounds. Six solo runs (2026-12-16, slotguard, cores 192-255 minus
// 227, box load ~30): commit lag max 4-36 ms, view lag 1, 0 timed-out
// views, 0-3 of ~300 honest messages throttled (at most 1%). Each bound
// leaves margin: one view gap (250 ms) of lag, one extra view behind, one
// timed-out view, three times the worst throttle rate. A solo run on a box
// busier than that (one rerun gave 2 timed-out views and 10 throttled)
// can exceed them: run it on a quiet box.
const (
	ltSoloMaxCommitLag   = 250 * time.Millisecond
	ltSoloMaxViewLag     = 2
	ltSoloMaxTimeouts    = 1
	ltSoloMaxThrottledPc = 3 // percent of honest messages
)

func TestLivenessT2GossipFloodMemberKeySolo(t *testing.T) {
	if os.Getenv("N42_SOLO_FLOOD") != "1" {
		t.Skip("performance bounds need the CPU to themselves: set N42_SOLO_FLOOD=1 and run this test alone")
	}
	r := ltGateFlood(t, "byzantine-member", true)
	ltLogGateFlood(t, "T2-verified member-key (solo)", r)
	ltCheckMemberKeySafety(t, r)
	if r.floodMax > ltSoloMaxCommitLag {
		t.Errorf("M commit lag max %v, want at most %v", r.floodMax, ltSoloMaxCommitLag)
	}
	if r.floodViewLg > ltSoloMaxViewLag {
		t.Errorf("M lagged %d views, want at most %d", r.floodViewLg, ltSoloMaxViewLag)
	}
	if r.floodTO > ltSoloMaxTimeouts {
		t.Errorf("%d views timed out, want at most %d", r.floodTO, ltSoloMaxTimeouts)
	}
	if limit := r.honestIn * ltSoloMaxThrottledPc / 100; r.honestThrottled > limit {
		t.Errorf("%d honest messages throttled of %d, want at most %d", r.honestThrottled, r.honestIn, limit)
	}
}
