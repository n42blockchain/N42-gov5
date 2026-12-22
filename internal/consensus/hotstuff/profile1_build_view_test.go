// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// TestProfile1BuildViewNamesTheProposalView: BuildView is the current view
// for its leader, the next view for the next view's leader (a speculative
// build), and the current view for any other node.
func TestProfile1BuildViewNamesTheProposalView(t *testing.T) {
	setup := newTestSetup(t, 4)
	probe, _ := newP1Engine(t, setup, 0)
	v := probe.CurrentView()
	cur := int(LeaderForViewWithTenure(v, setup.vs, probe.leaderTenure))
	next := int(LeaderForViewWithTenure(v+1, setup.vs, probe.leaderTenure))
	if cur == next {
		t.Fatalf("test needs distinct leaders for views %d and %d", v, v+1)
	}
	for i := 0; i < 4; i++ {
		e, _ := newP1Engine(t, setup, i)
		want := v
		if i == next {
			want = v + 1
		}
		if got := e.BuildView(types.Hash{0xB0}); got != want {
			t.Errorf("node %d: BuildView = %d, want %d (current %d, leader %d, next leader %d)", i, got, want, v, cur, next)
		}
	}
}

// TestProfile1BuildViewInsideATenure: chain 94 runs tenure 8, so a leader
// mostly builds on its own block of the current view. That child can only be
// proposed in the next view: stamped with the current one, its header view
// equals the justify view and every member refuses it (AM38 item 6).
func TestProfile1BuildViewInsideATenure(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	e.leaderTenure = 8
	parent, own := types.Hash{0xB0}, types.Hash{0xB1}
	for _, tc := range []struct{ view, child ViewNumber }{
		{33, 34}, // the leader of 33 leads 34 too
		{39, 39}, // the last view of the tenure: another member leads 40
	} {
		e.mu.Lock()
		e.roundState.AdvanceView(tc.view)
		e.mu.Unlock()
		if !e.LeadsView(tc.view) || e.LeadsView(tc.view+1) != (tc.child > tc.view) {
			t.Fatalf("view %d: the tenure is not what the test needs", tc.view)
		}
		if got := e.BuildView(parent); got != tc.view {
			t.Errorf("view %d, before the own proposal: BuildView %d", tc.view, got)
		}
		e.mu.Lock()
		err := e.journalPrepareVote(tc.view, own)
		e.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if got := e.BuildView(own); got != tc.child {
			t.Errorf("view %d, a child of the block proposed in it: BuildView %d, want %d", tc.view, got, tc.child)
		}
		if got := e.BuildView(parent); got != tc.view {
			t.Errorf("view %d, a sibling of the block proposed in it: BuildView %d", tc.view, got)
		}
	}
}

// TestProfile1PrepareStampsTheProposalView: on profile 1 a block built by the
// next view's leader (the speculative build during the previous view) carries
// the view it will be proposed in, so its coinbase is that view's leader. The
// 4-node smoke refused every such block ("coinbase is not the leader of the
// view") because Prepare stamped the current view.
func TestProfile1PrepareStampsTheProposalView(t *testing.T) {
	f := newP1Fixture(t)
	parent := f.chainOf(1)[1]
	setup := newTestSetup(t, 4)
	probe, _ := newP1Engine(t, setup, 0)
	v := probe.CurrentView()
	next := int(LeaderForViewWithTenure(v+1, setup.vs, probe.leaderTenure))
	e, _ := newP1Engine(t, setup, next)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()

	h := &block.Header{ParentHash: parent.Hash(), Number: uint256.NewInt(2)}
	if err := f.hs.Prepare(f.chain, h); err != nil {
		t.Fatal(err)
	}
	got, err := ExtractViewFromExtra(h.Extra)
	if err != nil {
		t.Fatal(err)
	}
	if got != v+1 {
		t.Fatalf("speculative build stamped view %d, want the proposal view %d", got, v+1)
	}
}

// TestProfile1PrepareLinksParentCommitteeEvidence: with the committee pool
// wired (mandatory on profile 1, A19) Prepare stamps parentBeaconRoot =
// Blake3 of the parent's committee evidence (B5), and VerifyHeader accepts
// the sealed result. The profile-1 branch of Prepare skipped the link, so
// every follower refused block 2 ("committee-evidence link broken").
func TestProfile1PrepareLinksParentCommitteeEvidence(t *testing.T) {
	f := newP1Fixture(t)
	pool := newTestPool(t)
	f.hs.SetCommitteeEvidence(pool, nil)
	// Block 1 extends genesis: no parent evidence, zero root.
	h1 := f.child(f.genesis, 1, nil)
	h1.ParentBeaconRoot = nil
	if err := f.hs.Prepare(f.chain, h1); err != nil {
		t.Fatal(err)
	}
	if h1.ParentBeaconRoot == nil || *h1.ParentBeaconRoot != (types.Hash{}) {
		t.Fatalf("block 1 parentBeaconRoot = %v, want zero", h1.ParentBeaconRoot)
	}
	b1 := f.seal(f.child(f.genesis, 1, nil))
	f.chain.headers[1] = b1

	h2 := &block.Header{ParentHash: b1.Hash(), Number: uint256.NewInt(2)}
	if err := f.hs.Prepare(f.chain, h2); err != nil {
		t.Fatal(err)
	}
	ce, err := pool.BuildSimulatedCE(1, b1.Hash(), b1.ReceiptHash)
	if err != nil {
		t.Fatal(err)
	}
	want := ce.BeaconRoot()
	if h2.ParentBeaconRoot == nil || *h2.ParentBeaconRoot != want {
		t.Fatalf("block 2 parentBeaconRoot = %v, want Blake3(CE(block 1)) %s", h2.ParentBeaconRoot, want.Hex())
	}
	// A child carrying the stamped root passes the follower's check.
	c2 := f.child(b1, 2, nil)
	c2.ParentBeaconRoot = h2.ParentBeaconRoot
	if err := f.hs.VerifyHeader(f.chain, f.seal(c2), true); err != nil {
		t.Fatalf("VerifyHeader of the linked block 2: %v", err)
	}
}

// TestProfile1SpeculativeStampDoesNotPinTheProposal: the next view's leader
// builds speculatively during the previous view (clock T, right after the
// parent arrived). Under AM27 that build stamps the target slot directly,
// parent.time + I, known before the wait. The speculative reading is still
// not cached: if the view is entered late (here mid next slot) the proposal
// moves to the following boundary, parent.time + 2I.
func TestProfile1SpeculativeStampDoesNotPinTheProposal(t *testing.T) {
	f := newP1Fixture(t)
	parent := f.chainOf(1)[1]
	setup := newTestSetup(t, 4)
	probe, _ := newP1Engine(t, setup, 0)
	v := probe.CurrentView()
	next := int(LeaderForViewWithTenure(v+1, setup.vs, probe.leaderTenure))
	if int(LeaderForViewWithTenure(v, setup.vs, probe.leaderTenure)) == next {
		t.Fatalf("test needs distinct leaders for views %d and %d", v, v+1)
	}
	e, _ := newP1Engine(t, setup, next)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()

	clock := time.Unix(int64(parent.Time), 300_000_000)
	f.hs.now = func() time.Time { return clock }
	prepare := func() *block.Header {
		h := &block.Header{ParentHash: parent.Hash(), Number: uint256.NewInt(2)}
		if err := f.hs.Prepare(f.chain, h); err != nil {
			t.Fatal(err)
		}
		return h
	}

	spec := prepare()
	if spec.Time != parent.Time+8 {
		t.Fatalf("speculative stamp = %d, want the target slot parent.time + 8 = %d", spec.Time, parent.Time+8)
	}

	// The view turns to this node's only mid next slot (late QC): the
	// speculative stamp must not pin the proposal to the slot already begun.
	e.mu.Lock()
	e.roundState.AdvanceView(v + 1)
	e.mu.Unlock()
	clock = clock.Add(11 * time.Second)
	real := prepare()
	if real.Time != parent.Time+16 {
		t.Fatalf("proposal stamp = %d (delta %d s), want the next boundary parent.time + 16 = %d",
			real.Time, int64(real.Time)-int64(parent.Time), parent.Time+16)
	}
	// Within its own view the stamp stays fixed (one proposal per view, F6).
	clock = clock.Add(2 * time.Second)
	if again := prepare(); again.Time != real.Time {
		t.Fatalf("rebuild in the proposal view stamped %d, first stamp %d", again.Time, real.Time)
	}
}

// TestProfile1BuildAheadInsideATenureIsVoted: with full blocks or a short slot
// the block built ahead during view v is still fresh when view v+1 starts, and
// it is the one proposed. Its header passes the push gate, and a follower
// votes for it on QC(v). With the header naming v it was refused at both.
func TestProfile1BuildAheadInsideATenureIsVoted(t *testing.T) {
	const v = ViewNumber(33) // tenure 8: member 0 leads 32..39
	f := newP1Fixture(t)
	parent := f.chainOf(1)[1] // the leader's own block of view v
	setup := newTestSetup(t, 4)
	leader, _ := newP1Engine(t, setup, 0)
	follower, ch := newP1Engine(t, setup, 1)
	for _, e := range []*ConsensusEngine{leader, follower} {
		e.mu.Lock()
		e.leaderTenure = 8
		if err := e.advanceToView(v); err != nil {
			t.Fatal(err)
		}
		e.mu.Unlock()
	}
	f.hs.lock.Lock()
	f.hs.engine = leader
	f.hs.lock.Unlock()
	leader.mu.Lock()
	err := leader.journalPrepareVote(v, parent.Hash())
	leader.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	ahead := &block.Header{ParentHash: parent.Hash(), Number: uint256.NewInt(2)}
	if err := f.hs.Prepare(f.chain, ahead); err != nil {
		t.Fatal(err)
	}
	headerView, err := ExtractViewFromExtra(ahead.Extra)
	if err != nil {
		t.Fatal(err)
	}
	child := ahead.Hash()

	// QC(v) forms: both are in v+1, and the parked block is handed over.
	qc := p1VoteQC(t, setup, p1TestIdentity, v, parent.Hash())
	for _, e := range []*ConsensusEngine{leader, follower} {
		e.mu.Lock()
		e.roundState.UpdateLockedQC(&qc)
		if err := e.advanceToView(v + 1); err != nil {
			t.Fatal(err)
		}
		e.mu.Unlock()
	}
	if f.hs.SealedBlockRefused(ahead) || f.hs.ReproposalSuperseded(ahead) {
		t.Errorf("the leader cannot use its own block built ahead (header view %d)", headerView)
	}
	drainOutputs(ch)
	if err := p1Deliver(follower, MsgProposal, p1Proposal(setup, p1TestIdentity, v+1, child, qc, 0)); err != nil {
		t.Fatal(err)
	}
	follower.noteProfile1HeaderView(child, headerView) // the vote-time header check
	p1Event(t, follower, EventBlockImported, parent.Hash(), types.Hash{})
	p1Executed(t, follower, child, parent.Hash())
	p1Event(t, follower, EventBlockChecked, child, parent.Hash())
	if n := p1Votes(ch, MsgVote); n != 1 {
		t.Fatalf("header view %d in view %d on QC(%d): %d votes, want 1", headerView, v+1, v, n)
	}

	// Timed out in v+1: a block still parked for it is refused, so the miner
	// builds a new one for the next view instead of losing that view too.
	leader.RestoreHighestTimeoutView(v + 1)
	if !f.hs.SealedBlockRefused(ahead) {
		t.Fatal("a block for a timed-out view passed the gate")
	}
}
