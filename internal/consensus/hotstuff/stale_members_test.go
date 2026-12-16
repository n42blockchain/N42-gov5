// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
)

func smCapture(t *testing.T) *[]string {
	t.Helper()
	var logged []string
	prev := staleMemberErrorLog
	staleMemberErrorLog = func(msg string, _ ...interface{}) { logged = append(logged, msg) }
	t.Cleanup(func() { staleMemberErrorLog = prev })
	return &logged
}

// At start: a member list naming fewer peers (this node excluded) than
// there are other validators is an ERROR.
func TestStaleMemberListAtStart(t *testing.T) {
	logged := smCapture(t)
	short := newMemberGate(MemberGateConfig{Members: []peer.ID{"self", "m1", "m2"}}, "self")
	if !reportMemberListSize(short, 4) || len(*logged) != 1 || (*logged)[0] != staleMemberStartMsg {
		t.Fatalf("2 other members for 3 other validators: logged %q", *logged)
	}
	full := newMemberGate(MemberGateConfig{Members: []peer.ID{"m1", "m2", "m3"}}, "self")
	if reportMemberListSize(full, 4) || reportMemberListSize(nil, 4) || len(*logged) != 1 {
		t.Fatalf("complete list or gate off logged %q", *logged)
	}
}

// At run time: a validator's peer missing from the list is refused on the
// direct streams; once its own verified messages span more than
// staleMemberViews views, one ERROR names it (sampled once per peer per
// interval, then at most once a minute). A relayed proposal and a forged
// vote do not count.
func TestStaleMemberListAtRuntime(t *testing.T) {
	logged := smCapture(t)
	setup, e, s, _ := gvService(t, "m1")
	clock := time.Unix(1_800_000_000, 0)
	s.staleMembers.now = func() time.Time { return clock }
	decodes := 0
	offer := func(msg *ConsensusMsg) {
		s.checkRefusedValidator("missing", "rotor", func() (*ConsensusMsg, error) {
			decodes++
			return msg, nil
		})
	}
	v := e.CurrentView()
	// A proposal forwarded by a relay, and a forged vote: never counted.
	prop := &ConsensusMsg{Type: MsgProposal, Payload: &Proposal{View: v, Proposer: 2,
		Signature: setup.keys[2].Sign(e.proposalSigningMessage(v, types.Hash{})).Marshal()}}
	offer(prop)
	clock = clock.Add(staleMemberSampleEvery)
	offer(gvForgedVote(setup, e, v+50, 2, types.Hash{1}))
	clock = clock.Add(staleMemberSampleEvery)
	// Validator 2's own votes.
	offer(vtfVote(setup, e, v+1, 2, types.Hash{1}))
	for i := 0; i < 100; i++ { // inside the interval: not even decoded
		offer(vtfVote(setup, e, v+30, 2, types.Hash{1}))
	}
	if decodes != 3 || len(*logged) != 0 {
		t.Fatalf("decodes %d, logged %q; want 3 decodes and no line yet", decodes, *logged)
	}
	clock = clock.Add(staleMemberSampleEvery)
	offer(vtfVote(setup, e, v+1+staleMemberViews, 2, types.Hash{1}))
	if len(*logged) != 0 {
		t.Fatalf("logged %q at exactly %d views", *logged, staleMemberViews)
	}
	clock = clock.Add(staleMemberSampleEvery)
	offer(vtfVote(setup, e, v+2+staleMemberViews, 2, types.Hash{1}))
	if len(*logged) != 1 || (*logged)[0] != staleMemberListMsg {
		t.Fatalf("logged %q, want the stale list line", *logged)
	}
	clock = clock.Add(staleMemberSampleEvery)
	offer(vtfVote(setup, e, v+40, 2, types.Hash{1}))
	if len(*logged) != 1 {
		t.Fatal("logged again inside a minute")
	}
	clock = clock.Add(staleMemberLogEvery)
	offer(vtfVote(setup, e, v+60, 2, types.Hash{1}))
	if len(*logged) != 2 {
		t.Fatalf("logged %d lines after a minute, want 2", len(*logged))
	}
	// A member is never sampled (it is admitted, not refused); the gate
	// off samples nothing.
	s.memberGate = nil
	before := decodes
	clock = clock.Add(time.Hour)
	offer(vtfVote(setup, e, v+90, 2, types.Hash{1}))
	if decodes != before {
		t.Fatal("sampled with the gate off")
	}
}

// Wired on the Rotor stream: a refused non-member's own verified votes
// reach the detector.
func TestStaleMemberListRotorWired(t *testing.T) {
	logged := smCapture(t)
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.SetProfile1(setup.vs)
	p0, _ := hsTMocknetPair(t)
	s := NewService(&HotStuff{engine: e}, p0, nil, "/n42/test/hotstuff_consensus", "/n42/test/hotstuff_rpc")
	t.Cleanup(s.cancel)
	s.memberGate, _ = mgTestGate(t, "m1")
	clock := time.Unix(1_800_000_000, 0)
	s.staleMembers.now = func() time.Time { return clock }
	v := e.CurrentView()
	for i := 0; i <= staleMemberViews+1; i += staleMemberViews + 1 {
		s.handleRotorStream(p0, vtfGossip(t, vtfVote(setup, e, v+ViewNumber(i), 3, types.Hash{2})), "missing")
		clock = clock.Add(staleMemberSampleEvery)
	}
	if len(*logged) != 1 || (*logged)[0] != staleMemberListMsg {
		t.Fatalf("logged %q, want the stale list line", *logged)
	}
}
