// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
)

// smForgedVote is a vote naming voter but signed with another key.
func smForgedVote(setup *testSetup, e *ConsensusEngine, view ViewNumber, voter ValidatorIndex, hash types.Hash) *ConsensusMsg {
	other := (int(voter) + 1) % len(setup.keys)
	sig := setup.keys[other].Sign(e.voteSigningMessage(view, hash)).Marshal()
	return &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: view, BlockHash: hash, Voter: voter, Signature: sig}}
}

// smService is a profile-1 service with the member gate on for members.
func smService(t *testing.T, members ...peer.ID) (*testSetup, *ConsensusEngine, *Service) {
	t.Helper()
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.SetProfile1(setup.vs)
	s := vtfService(t, e)
	s.memberGate, _ = mgTestGate(t, members...)
	return setup, e, s
}

func smCapture(t *testing.T) *[]string {
	t.Helper()
	var logged []string
	prev := staleMemberErrorLog
	staleMemberErrorLog = func(msg string, _ ...interface{}) { logged = append(logged, msg) }
	t.Cleanup(func() { staleMemberErrorLog = prev })
	return &logged
}

// At start: a member list naming fewer peers (this node excluded) than
// there are other validators is an ERROR; with validator indices on the
// entries, the line names the indices that have no entry.
func TestStaleMemberListAtStart(t *testing.T) {
	logged := smCapture(t)
	short := newMemberGate(MemberGateConfig{Members: []peer.ID{"self", "m1", "m2"}}, "self")
	if !reportMemberListSize(short, 4, 0) || len(*logged) != 1 || (*logged)[0] != staleMemberStartMsg {
		t.Fatalf("2 other members for 3 other validators: logged %q", *logged)
	}
	full := newMemberGate(MemberGateConfig{Members: []peer.ID{"m1", "m2", "m3"}}, "self")
	if reportMemberListSize(full, 4, 0) || reportMemberListSize(nil, 4, 0) || len(*logged) != 1 {
		t.Fatalf("complete list or gate off logged %q", *logged)
	}
	var ctx []interface{}
	prev := staleMemberErrorLog
	staleMemberErrorLog = func(_ string, c ...interface{}) { ctx = c }
	defer func() { staleMemberErrorLog = prev }()
	// Validator 0 is this node; 1 and 3 are listed with their indices, 2
	// is listed under index 3's slot twice over by mistake: 2 has no entry.
	idx := newMemberGate(MemberGateConfig{Members: []peer.ID{"m1", "m3", "m3b"},
		Indexes: map[peer.ID]int{"m1": 1, "m3": 3, "m3b": 3}}, "self")
	if !reportMemberListSize(idx, 4, 0) {
		t.Fatal("index 2 missing, nothing logged")
	}
	var named []int
	for i := 0; i+1 < len(ctx); i += 2 {
		if ctx[i] == "noEntryForValidators" {
			named = ctx[i+1].([]int)
		}
	}
	if len(named) != 1 || named[0] != 2 {
		t.Fatalf("named %v, want validator 2", named)
	}
}

// At run time: a validator's peer missing from the list is refused on the
// direct streams; once its own verified messages span more than
// staleMemberViews views, one ERROR names it (sampled once per peer per
// interval, then at most once a minute). A relayed proposal and a forged
// vote do not count.
func TestStaleMemberListAtRuntime(t *testing.T) {
	logged := smCapture(t)
	setup, e, s := smService(t, "m1")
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
	offer(smForgedVote(setup, e, v+50, 2, types.Hash{1}))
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
