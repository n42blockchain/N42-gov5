// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// TestRestartResentTimeoutCountsOwnSignatureViaGossip: a member that sent
// Timeout(v) before a crash restarts with v recorded as timed out, so the
// engine takes the re-send branch of sendTimeout, which does not add the
// member's own Timeout to its collector. In production the re-sent Timeout
// is published on the gossip topic, gossipsub delivers a node's own
// publish to its local subscription, and the Service's receive path hands
// it to the engine like any other Timeout. With the Timeouts of two other
// members, the TC for v forms at the restarted member with its own
// signature counted.
//
// Real Service (Start: recoverState, processOutputs, subscribeMessages,
// pacemaker) over a real gossipsub instance on a mocknet host.
func TestRestartResentTimeoutCountsOwnSignatureViaGossip(t *testing.T) {
	setup := newTestSetup(t, 4)
	p0, _ := hsTMocknetPair(t)

	const v = ViewNumber(5)
	db := memdb.NewTestDB(t)
	// The record a crash right after sending Timeout(v) leaves: view v,
	// highest timeout view v.
	saveState(t, db, &ConsensusState{View: v, HighestTimeoutView: v, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()})

	s := hsTNewWiredService(t, setup, 0, p0, "/n42/hotstuff/gossip", "/n42/hotstuff/rpc")
	s.db = db
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(s.Stop)
	e := s.engine.Engine()
	e.mu.Lock()
	view, timedOut := e.roundState.CurrentView(), e.roundState.TimedOutInView(v)
	e.mu.Unlock()
	if view != v || !timedOut {
		t.Fatalf("restart: view %d timed out in %d: %v", view, v, timedOut)
	}

	// The Timeouts of members 1 and 2: with the member's own, a quorum (3 of 4).
	for _, i := range []int{1, 2} {
		tm := &TimeoutMessage{
			View:      v,
			HighQC:    GenesisQC(),
			Sender:    ValidatorIndex(i),
			Signature: setup.keys[i].Sign(TimeoutSigningMessage(v)).Marshal(),
		}
		if err := e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgTimeout, Payload: tm}}); err != nil {
			t.Logf("timeout from %d: %v", i, err)
		}
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		tc := e.roundState.HighestTC()
		var got *TimeoutCertificate
		if tc != nil && tc.View == v {
			c := tc.Clone()
			got = &c
		}
		cur := e.roundState.CurrentView()
		e.mu.Unlock()
		if got != nil {
			if len(got.Signers) == 0 || !got.Signers[0] {
				t.Fatalf("TC(%d) formed without the restarted member's own signature: signers %v", v, got.Signers)
			}
			if cur <= v {
				t.Fatalf("TC(%d) formed but the view did not advance (view %d)", v, cur)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no TC(%d) formed: the re-sent own Timeout was not counted (liveness defect)", v)
}
