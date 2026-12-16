// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Review item (b): votes and timeouts in a seven-member fleet once the
// Rotor relay forwards only verified proposals (rotorForwardable). Votes
// and timeouts are not re-forwarded by Rotor (its relay set excludes the
// view's leader in any case); they reach the leader directly over a link
// and through gossip, which every member publishes (handleSendToValidator
// always gossips, as standard E16 requires) and every member forwards once
// it verifies (gossip_verify.go; TestGossipVerifyNonMemberFirstRealLibp2p
// shows the forward across a missing link on real libp2p).
//
// LAYER: the liveness harness with a connection graph (ltNet.links): a
// Broadcast floods along the links, a SendToValidator goes direct over a
// link and floods too.

package hotstuff

import (
	"testing"
	"time"
)

func ltMeshRun(t *testing.T, links func(i, j int) bool) {
	t.Helper()
	n := newLTNetP1(t, 7, ltMemberIx)
	n.links = links
	t0 := time.Now()
	blocks := n.run(5*time.Second, ltGap, nil)
	canon, _ := n.chain.heads()
	sent, delivered := n.directSent.Load(), n.directDelivered.Load()
	t.Logf("7 members: %d blocks in 5 s, timed-out views %d, network height %d, M canonical %d; votes/timeouts to a validator %d, reached it %d",
		len(blocks), n.timeoutsBetween(t0, time.Now()), n.honestHeight(), canon, sent, delivered)
	if sent == 0 || delivered != sent {
		t.Fatalf("%d of %d messages for a validator reached it", delivered, sent)
	}
	if to := n.timeoutsBetween(t0, time.Now()); to != 0 {
		t.Fatalf("%d views timed out", to)
	}
	if n.honestHeight() < uint64(len(blocks))-2 || n.honestHeight()-canon > 2 {
		t.Fatalf("network height %d for %d blocks, M canonical %d", n.honestHeight(), len(blocks), canon)
	}
}

func TestLivenessMeshSevenFull(t *testing.T) {
	ltSkipShort(t)
	ltMeshRun(t, func(i, j int) bool { return i != j })
}

// One missing link, between two members other than M: whatever pair it
// cuts, a leader still gets every vote, through gossip.
func TestLivenessMeshSevenMissingLink(t *testing.T) {
	ltSkipShort(t)
	a, b := (ltMemberIx+1)%7, (ltMemberIx+2)%7
	ltMeshRun(t, func(i, j int) bool {
		return i != j && !(i == a && j == b) && !(i == b && j == a)
	})
}

// One missing link at M itself.
func TestLivenessMeshSevenMissingLinkAtMember(t *testing.T) {
	ltSkipShort(t)
	a := (ltMemberIx + 3) % 7
	ltMeshRun(t, func(i, j int) bool {
		return i != j && !(i == ltMemberIx && j == a) && !(i == a && j == ltMemberIx)
	})
}
