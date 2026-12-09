// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// A Rotor relay does not forward a proposal the stateless AM36 item 5
// check dropped (justify QC not below the view); a well-formed proposal is
// still forwarded.
func TestRotorRelayDoesNotForwardJustifyNotBelowView(t *testing.T) {
	setup := newTestSetup(t, 4)
	const v = ViewNumber(5)
	probe, _ := newTestEngine(t, setup, 0)
	leader := probe.LeaderForView(v, setup.vs)
	rotor := NewRotor(3)
	relay := -1
	for _, a := range rotor.SelectRelays(v, setup.vs, leader) {
		if a.RelayIndex != leader {
			relay = int(a.RelayIndex)
			break
		}
	}
	if relay < 0 {
		t.Fatal("no relay for the view")
	}
	e, _ := newTestEngine(t, setup, relay)
	e.mu.Lock()
	if err := e.advanceToView(v); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	e.mu.Unlock()
	p0, _ := hsTMocknetPair(t)
	s := NewService(&HotStuff{engine: e}, p0, nil, "/n42/test/hotstuff_consensus", "/n42/test/hotstuff_rpc")
	t.Cleanup(s.cancel)
	s.rotor.SetEnabled(true)
	if !s.rotor.IsRelay(v, setup.vs, leader, ValidatorIndex(relay)) {
		t.Fatal("test node is not a relay")
	}

	send := func(justify ViewNumber, tag byte) int64 {
		blk, hash := types.Hash{0x8A, tag}, types.Hash{0x8B, tag}
		qc := p1QC(t, setup.keys, setup.vs, justify, blk, SigningMessage(justify, blk), 0, 1, 2)
		prop := &Proposal{View: v, BlockHash: hash, JustifyQC: qc, Proposer: leader,
			Signature: setup.keys[leader].Sign(SigningMessage(v, hash)).Marshal()}
		_, before, _ := s.rotor.Stats()
		s.handleRotorStream(p0, vtfGossip(t, &ConsensusMsg{Type: MsgProposal, Payload: prop}), "p")
		_, after, _ := s.rotor.Stats()
		return after - before
	}
	if n := send(v, 1); n != 0 {
		t.Fatalf("justify == view: relayed %d times, want 0", n)
	}
	if n := send(v+2, 2); n != 0 {
		t.Fatalf("justify > view: relayed %d times, want 0", n)
	}
	if n := send(v-1, 3); n != 1 {
		t.Fatalf("well-formed proposal: relayed %d times, want 1", n)
	}
}
