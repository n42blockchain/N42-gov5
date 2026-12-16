// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// Rotor verify-before-forward: a relay forwards a proposal only when the
// proposer's signature verifies; a forged one is not re-sent.
func TestRotorRelayForwardsOnlyVerifiedProposal(t *testing.T) {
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
	send := func(sig []byte, tag byte) int64 {
		blk, hash := types.Hash{0x9A, tag}, types.Hash{0x9B, tag}
		qc := p1QC(t, setup.keys, setup.vs, v-1, blk, SigningMessage(v-1, blk), 0, 1, 2)
		if sig == nil {
			sig = setup.keys[leader].Sign(SigningMessage(v, hash)).Marshal()
		}
		prop := &Proposal{View: v, BlockHash: hash, JustifyQC: qc, Proposer: leader, Signature: sig}
		_, before, _ := s.rotor.Stats()
		s.handleRotorStream(p0, vtfGossip(t, &ConsensusMsg{Type: MsgProposal, Payload: prop}), "p")
		_, after, _ := s.rotor.Stats()
		return after - before
	}
	refused := mxRotorForwardRefused.Get()
	if n := send(ltRandSig(), 1); n != 0 {
		t.Fatalf("forged proposal relayed %d times, want 0", n)
	}
	if mxRotorForwardRefused.Get() != refused+1 {
		t.Fatal("forged proposal not counted as refused")
	}
	if n := send(nil, 2); n != 1 {
		t.Fatalf("signed proposal relayed %d times, want 1", n)
	}
}
