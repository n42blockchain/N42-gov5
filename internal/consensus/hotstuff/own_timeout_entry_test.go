// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A member's own Timeout in its own collector: it is counted whenever it is
// sent, and it carries the newest lock into the certificate built here.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

const ownView = ViewNumber(9)

// ownTimeoutNode is member 0 of 4 in ownView, which it does not lead next.
type ownTimeoutNode struct {
	t     *testing.T
	e     *ConsensusEngine
	setup *testSetup
	j     *switchJournal
}

func newOwnTimeoutNode(t *testing.T) *ownTimeoutNode {
	t.Helper()
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	n := &ownTimeoutNode{t: t, e: e, setup: setup, j: &switchJournal{}}
	e.SetVoteJournal(n.j)
	e.mu.Lock()
	t.Cleanup(e.mu.Unlock)
	if err := e.advanceToView(ownView); err != nil {
		t.Fatal(err)
	}
	return n
}

func (n *ownTimeoutNode) qc(view ViewNumber) QuorumCertificate {
	return p1VoteQC(n.t, n.setup, p1TestIdentity, view, types.Hash{byte(view)})
}

// lock raises the own lock without a Timeout of another member.
func (n *ownTimeoutNode) lock(qc QuorumCertificate) {
	n.t.Helper()
	if n.e.roundState.UpdateLockedQC(&qc); n.e.roundState.LockedQC().View != qc.View {
		n.t.Fatalf("lock not at view %d", qc.View)
	}
}

func (n *ownTimeoutNode) send() error { return n.e.sendTimeout(ownView, timeoutCauseTimer) }

func (n *ownTimeoutNode) mustSend() {
	n.t.Helper()
	if err := n.send(); err != nil {
		n.t.Fatal(err)
	}
}

// others delivers the Timeouts of members 1 and 2: with the own one a quorum.
func (n *ownTimeoutNode) others() {
	n.t.Helper()
	for _, i := range []int{1, 2} {
		if n.e.roundState.CurrentView() != ownView {
			n.t.Fatal("the view was left early")
		}
		if err := n.e.processTimeout(am38Timeout(n.setup, n.e, ownView, i, n.qc(3))); err != nil {
			n.t.Fatal(err)
		}
	}
}

// certified checks the certificate formed here: the own signature is in it and
// the high QC is of the view want.
func (n *ownTimeoutNode) certified(want ViewNumber) {
	n.t.Helper()
	tc := n.e.roundState.HighestTC()
	if tc == nil || tc.View != ownView {
		n.t.Fatalf("no certificate for view %d with the own Timeout: %+v", ownView, tc)
	}
	if !tc.Signers[0] || tc.HighQC.View != want {
		n.t.Errorf("own signature %v, high QC of view %d, want %d", tc.Signers[0], tc.HighQC.View, want)
	}
	if err := n.e.verifyTC(tc); err != nil {
		n.t.Errorf("the certificate does not verify: %v", err)
	}
}

func (n *ownTimeoutNode) entry() (count int, highQC ViewNumber) {
	if n.e.timeoutCollector == nil {
		return 0, 0
	}
	return n.e.timeoutCollector.TimeoutCount(), n.e.timeoutCollector.highQCView(0)
}

func TestOwnTimeoutRepeatRaisesItsHighQC(t *testing.T) {
	n := newOwnTimeoutNode(t)
	n.lock(n.qc(4))
	n.mustSend()
	n.lock(n.qc(6))
	n.mustSend()
	if c, q := n.entry(); c != 1 || q != 6 {
		t.Errorf("%d entries, own high QC of view %d, want 1 and 6", c, q)
	}
	n.others()
	n.certified(6)
}

func TestOwnTimeoutCarriesTheLockIntoTheCertificate(t *testing.T) {
	n := newOwnTimeoutNode(t)
	n.lock(n.qc(4))
	n.mustSend()
	n.lock(n.qc(6))
	n.others()
	n.certified(6)
}

// After a restart in a view that had timed out the first Timeout sent is a
// repeat; no copy of it comes back over the network here.
func TestOwnTimeoutCountsAfterRestart(t *testing.T) {
	n := newOwnTimeoutNode(t)
	n.lock(n.qc(4))
	n.e.roundState.RecordTimeoutView(ownView)
	n.e.journalledTimeoutView = ownView
	n.mustSend()
	if c, q := n.entry(); c != 1 || q != 4 {
		t.Fatalf("%d entries, own high QC of view %d, want 1 and 4", c, q)
	}
	n.others()
	n.certified(4)
}

// The same when the others' Timeouts were there first: the repeat completes
// the quorum.
func TestOwnTimeoutRepeatCompletesTheQuorum(t *testing.T) {
	n := newOwnTimeoutNode(t)
	n.e.roundState.RecordTimeoutView(ownView)
	n.e.journalledTimeoutView = ownView
	n.e.timeoutCollector = NewTimeoutCollector(ownView, 4)
	for _, i := range []int{1, 2} {
		sig := n.setup.keys[i].Sign(n.e.timeoutSigningMessage(ownView))
		if err := n.e.timeoutCollector.addVerifiedTimeoutBytes(ValidatorIndex(i), sig, sig.Marshal(), n.qc(3)); err != nil {
			t.Fatal(err)
		}
	}
	n.mustSend()
	n.certified(3)
}

func TestOwnTimeoutCountsAfterFailedJournalWrite(t *testing.T) {
	n := newOwnTimeoutNode(t)
	n.lock(n.qc(4))
	n.j.fail = true
	for range 2 { // the first Timeout, then a repeat
		if err := n.send(); err == nil {
			t.Fatal("sent without a record")
		}
		if c, _ := n.entry(); c != 0 {
			t.Fatal("counted without a record")
		}
	}
	n.j.fail = false
	n.mustSend()
	n.mustSend()
	if c, q := n.entry(); c != 1 || q != 4 {
		t.Fatalf("%d entries, own high QC of view %d, want 1 and 4", c, q)
	}
	n.others()
	n.certified(4)
}

// A lock that does not verify is not used: it lowers or removes no entry, and
// makes none.
func TestOwnTimeoutWithUnverifiableLock(t *testing.T) {
	forged := func(n *ownTimeoutNode) QuorumCertificate {
		qc := n.qc(6)
		qc.BlockHash = types.Hash{0xee}
		return qc
	}
	t.Run("entry stays", func(t *testing.T) {
		n := newOwnTimeoutNode(t)
		n.lock(n.qc(4))
		n.mustSend()
		n.lock(forged(n))
		n.mustSend()
		if c, q := n.entry(); c != 1 || q != 4 {
			t.Fatalf("%d entries, own high QC of view %d, want 1 and 4", c, q)
		}
		n.others()
		n.certified(4)
	})
	t.Run("missing stays missing", func(t *testing.T) {
		n := newOwnTimeoutNode(t)
		n.lock(forged(n))
		n.e.roundState.RecordTimeoutView(ownView)
		n.e.journalledTimeoutView = ownView
		n.mustSend()
		if c, _ := n.entry(); c != 0 {
			t.Fatalf("%d entries, want none", c)
		}
	})
}

func TestOwnTimeoutRepeatedCountsOnce(t *testing.T) {
	n := newOwnTimeoutNode(t)
	for v := ViewNumber(2); v < ownView; v++ {
		n.lock(n.qc(v))
		n.mustSend()
	}
	if c, q := n.entry(); c != 1 || q != ownView-1 || n.e.roundState.CurrentView() != ownView {
		t.Fatalf("%d entries, own high QC of view %d, view %d", c, q, n.e.roundState.CurrentView())
	}
}

// An own copy that came back over the network first, off profile 1, where it is
// collected without a check.
func TestOwnTimeoutRaisesAPendingEntry(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.advanceToView(ownView); err != nil {
		t.Fatal(err)
	}
	e.roundState.RecordTimeoutView(ownView)
	low, high := buildPaperTestQC(t, setup, 4, types.Hash{4}), buildPaperTestQC(t, setup, 6, types.Hash{6})
	if err := e.processTimeout(am38Timeout(setup, e, ownView, 0, *low)); err != nil {
		t.Fatal(err)
	}
	e.roundState.UpdateLockedQC(high)
	if err := e.sendTimeout(ownView, timeoutCauseTimer); err != nil {
		t.Fatal(err)
	}
	if c, q := e.timeoutCollector.TimeoutCount(), e.timeoutCollector.highQCView(0); c != 1 || q != 6 {
		t.Fatalf("%d entries, own high QC of view %d, want 1 and 6", c, q)
	}
}

// A repeat that completes the quorum builds one certificate, also when the
// entry of the next view cannot be written.
func TestOwnTimeoutRepeatBuildsOnce(t *testing.T) {
	n := newOwnTimeoutNode(t)
	n.e.roundState.RecordTimeoutView(ownView)
	n.e.journalledTimeoutView = ownView
	n.e.timeoutCollector = NewTimeoutCollector(ownView, 4)
	for _, i := range []int{1, 2} {
		sig := n.setup.keys[i].Sign(n.e.timeoutSigningMessage(ownView))
		if err := n.e.timeoutCollector.addVerifiedTimeoutBytes(ValidatorIndex(i), sig, sig.Marshal(), n.qc(3)); err != nil {
			t.Fatal(err)
		}
	}
	n.j.fail, n.j.calls = true, 0
	if err := n.send(); err == nil {
		t.Fatal("no error for the entry that was not written")
	}
	if n.j.calls != 1 || n.e.roundState.CurrentView() != ownView {
		t.Fatalf("%d writes tried, view %d", n.j.calls, n.e.roundState.CurrentView())
	}
}
