package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// The HotStuff extends rule fails closed: no Round-1 vote (sent or
// journalled) for a proposal whose block does not extend its JustifyQC
// block, nor while the block's parent is not yet known. The vote is cast
// once a notice reports a parent that extends.

func efcVotedOrSent(e *ConsensusEngine, ch chan EngineOutput, view ViewNumber) (int, bool) {
	n := p1Votes(ch, MsgVote)
	e.mu.Lock()
	j := e.roundState.HasVotedInView(view)
	e.mu.Unlock()
	return n, j
}

// efcStanding runs the standing-vote catch-up paths: the standing vote and
// the caught-up report (which may also announce the view with a Timeout).
func efcStanding(t *testing.T, e *ConsensusEngine, view ViewNumber) {
	t.Helper()
	efcStandingVote(t, e, view)
	if err := e.OnCaughtUp(); err != nil {
		t.Logf("OnCaughtUp: %v", err)
	}
}

// efcStandingVote runs only the standing vote.
func efcStandingVote(t *testing.T, e *ConsensusEngine, view ViewNumber) {
	t.Helper()
	e.mu.Lock()
	_, err := e.tryStandingVote(view)
	e.mu.Unlock()
	if err != nil {
		t.Logf("tryStandingVote: %v", err)
	}
}

func efcEvent(t *testing.T, e *ConsensusEngine, typ ConsensusEventType, h, parent types.Hash) {
	t.Helper()
	if err := e.ProcessEvent(ConsensusEvent{Type: typ, Hash: h, ParentHash: parent}); err != nil {
		t.Logf("event %d: %v", typ, err)
	}
}

// efcP1Follower is a profile-1 follower (index 0) in view 2.
func efcP1Follower(t *testing.T, setup *testSetup, lock *QuorumCertificate) (*ConsensusEngine, chan EngineOutput) {
	t.Helper()
	e, ch := newP1Engine(t, setup, 0)
	e.mu.Lock()
	if err := e.advanceToView(2); err != nil {
		t.Fatal(err)
	}
	if lock != nil {
		e.roundState.UpdateLockedQC(lock)
	}
	e.mu.Unlock()
	drainOutputs(ch)
	return e, ch
}

// efcP1Run drives a profile-1 follower in view 2 with a proposal from
// validator 2 carrying justify, for block whose real parent is parent,
// with the proposal delivered first or last.
func efcP1Run(t *testing.T, setup *testSetup, justify QuorumCertificate, block, parent types.Hash, proposalLast bool, lock *QuorumCertificate) (int, bool) {
	t.Helper()
	e, ch := efcP1Follower(t, setup, lock)
	deliver := func() {
		if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, 2, block, justify, 2)); err != nil {
			t.Fatalf("proposal: %v", err)
		}
	}
	if !proposalLast {
		deliver()
	}
	e.noteProfile1HeaderView(block, 2)
	p1Event(t, e, EventBlockHeaderKnown, block, parent)
	p1Event(t, e, EventBlockImported, justify.BlockHash, types.Hash{})
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	p1Executed(t, e, block, parent)
	p1Event(t, e, EventBlockChecked, block, parent)
	if proposalLast {
		deliver()
	}
	efcStanding(t, e, 2)
	return efcVotedOrSent(e, ch, 2)
}

// Profile 1, case (a): parent != justify block, every other gate met.
func TestExtendsFailClosedP1CaseA(t *testing.T) {
	setup := newTestSetup(t, 4)
	j, p, b := types.Hash{0x1A}, types.Hash{0x2A}, types.Hash{0x3A}
	justify := p1VoteQC(t, setup, p1TestIdentity, 1, j)
	for _, last := range []bool{false, true} {
		if n, jv := efcP1Run(t, setup, justify, b, p, last, nil); n != 0 || jv {
			t.Fatalf("proposalLast=%v: non-extending block voted: sent=%d journalled=%v", last, n, jv)
		}
		// Control: the same flow on the justify block votes once.
		if n, jv := efcP1Run(t, setup, justify, b, j, last, nil); n != 1 || !jv {
			t.Fatalf("proposalLast=%v control: sent=%d journalled=%v, want 1/true", last, n, jv)
		}
	}
}

// Profile 1, case (b): the parent B carries a valid QC at view 1 (and is
// the node's lock); the JustifyQC certifies a different block B' at view 1.
func TestExtendsFailClosedP1CaseB(t *testing.T) {
	setup := newTestSetup(t, 4)
	bParent, bPrime, blk := types.Hash{0x1B}, types.Hash{0x2B}, types.Hash{0x3B}
	qcB := p1VoteQC(t, setup, p1TestIdentity, 1, bParent)
	qcBPrime := p1VoteQC(t, setup, p1TestIdentity, 1, bPrime)
	for _, last := range []bool{false, true} {
		for _, lock := range []*QuorumCertificate{nil, &qcB} {
			if n, jv := efcP1Run(t, setup, qcBPrime, blk, bParent, last, lock); n != 0 || jv {
				t.Fatalf("proposalLast=%v lock=%v: voted for a B-child under QC(B'): sent=%d journalled=%v", last, lock != nil, n, jv)
			}
		}
	}
}

// efcP1NoParent delivers a profile-1 proposal and every notice for its
// block with a zero parent, then runs the standing vote and a timeout.
func efcP1NoParent(t *testing.T, setup *testSetup, justify QuorumCertificate, b types.Hash, caughtUp bool) (*ConsensusEngine, chan EngineOutput) {
	t.Helper()
	e, ch := efcP1Follower(t, setup, nil)
	if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, 2, b, justify, 2)); err != nil {
		t.Fatal(err)
	}
	e.noteProfile1HeaderView(b, 2)
	p1Event(t, e, EventBlockHeaderKnown, b, types.Hash{})
	p1Event(t, e, EventBlockImported, justify.BlockHash, types.Hash{})
	p1Executed(t, e, b, types.Hash{})
	p1Event(t, e, EventBlockChecked, b, types.Hash{})
	if caughtUp {
		efcStanding(t, e, 2)
	} else {
		efcStandingVote(t, e, 2)
	}
	return e, ch
}

// Profile 1: the block's parent is never reported. No vote is ever cast.
func TestExtendsFailClosedP1ParentNeverReported(t *testing.T) {
	setup := newTestSetup(t, 4)
	j, b := types.Hash{0x1C}, types.Hash{0x3C}
	justify := p1VoteQC(t, setup, p1TestIdentity, 1, j)
	e, ch := efcP1NoParent(t, setup, justify, b, true)
	if err := e.TimeoutViewNow(2); err != nil {
		t.Logf("TimeoutViewNow: %v", err)
	}
	if n, jv := efcVotedOrSent(e, ch, 2); n != 0 || jv {
		t.Fatalf("profile 1 voted with the parent never reported: sent=%d journalled=%v", n, jv)
	}
}

// Profile 1: the vote waits for the parent and is cast once the check
// reports a parent that extends the justify block.
func TestExtendsFailClosedP1ParentArrivesLater(t *testing.T) {
	setup := newTestSetup(t, 4)
	j, b := types.Hash{0x1C}, types.Hash{0x3C}
	justify := p1VoteQC(t, setup, p1TestIdentity, 1, j)
	e, ch := efcP1NoParent(t, setup, justify, b, false)
	if n, jv := efcVotedOrSent(e, ch, 2); n != 0 || jv {
		t.Fatalf("voted before the parent was known: sent=%d journalled=%v", n, jv)
	}
	p1Event(t, e, EventBlockChecked, b, j)
	if n, jv := efcVotedOrSent(e, ch, 2); n != 1 || !jv {
		t.Fatalf("no vote once the parent arrived: sent=%d journalled=%v, want 1/true", n, jv)
	}
}

// The leader's own proposal on profile 1 (a Round-1 commitment, with its
// self-vote): a block whose parent is unknown or not the LockedQC block is
// dropped -- no proposal, no journalled vote. The control proposes.
func TestExtendsFailClosedP1LeaderOwnBlock(t *testing.T) {
	setup := newTestSetup(t, 4)
	j, p, b := types.Hash{0x1D}, types.Hash{0x2D}, types.Hash{0x3D}
	for _, tc := range []struct {
		name    string
		prep    func(e *ConsensusEngine)
		propose bool
	}{
		{"import notice, parent not the lock", func(e *ConsensusEngine) {
			e.noteProfile1HeaderView(b, 2)
			p1Event(t, e, EventBlockImported, b, p)
		}, false},
		{"parent unknown", func(e *ConsensusEngine) {
			e.noteProfile1HeaderView(b, 2)
		}, false},
		{"sealed parent not the lock", func(e *ConsensusEngine) {
			e.noteProfile1Header(b, 2, p)
		}, false},
		{"control: sealed on the lock", func(e *ConsensusEngine) {
			e.noteProfile1Header(b, 2, j)
		}, true},
	} {
		e, ch := newP1Engine(t, setup, 2) // leader of view 2
		e.mu.Lock()
		if err := e.advanceToView(2); err != nil {
			t.Fatal(err)
		}
		qc := p1VoteQC(t, setup, p1TestIdentity, 1, j)
		e.roundState.UpdateLockedQC(&qc)
		e.mu.Unlock()
		drainOutputs(ch)
		tc.prep(e)
		if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: b}); err != nil {
			t.Logf("block ready: %v", err)
		}
		props := countOutputs(drainOutputs(ch), OutputBroadcast, MsgProposal)
		e.mu.Lock()
		jv := e.roundState.HasVotedInView(2)
		selfVoted := e.voteCollector != nil && e.voteCollector.BlockHash() == b && e.voteCollector.VoteCount() > 0
		e.mu.Unlock()
		if tc.propose {
			if props != 1 || !jv || !selfVoted {
				t.Fatalf("%s: proposals=%d journalled=%v selfVote=%v, want 1/true/true", tc.name, props, jv, selfVoted)
			}
			continue
		}
		if props != 0 || jv || selfVoted {
			t.Fatalf("%s: proposals=%d journalled=%v selfVote=%v, want none", tc.name, props, jv, selfVoted)
		}
	}
}

// efcLegacy is a non-profile-1 follower (index 0) in view 1 with the
// justify block j imported; the proposal for b justifies j.
func efcLegacy(t *testing.T, twoPhase bool, j types.Hash) (*ConsensusEngine, chan EngineOutput, *testSetup, QuorumCertificate) {
	t.Helper()
	setup := newTestSetup(t, 4)
	e, ch := newTestEngine(t, setup, 0)
	e.SetTwoPhaseVote(twoPhase)
	justify := GenesisQC()
	justify.BlockHash = j
	efcEvent(t, e, EventBlockImported, j, types.Hash{})
	return e, ch, setup, justify
}

// Non-profile-1 engines (two-phase and import-gated), case (a) with the
// parent known, over each path: imported fast path, import notice, header
// vote, deferred check, standing vote. The control (parent = justify block)
// votes.
func TestExtendsFailClosedLegacyCaseA(t *testing.T) {
	for _, twoPhase := range []bool{true, false} {
		for path := 0; path < 4; path++ {
			for _, control := range []bool{false, true} {
				j, p, b := types.Hash{0x1E}, types.Hash{0x2E}, types.Hash{0x3E}
				if control {
					p = j
				}
				e, ch, setup, justify := efcLegacy(t, twoPhase, j)
				prop := func() {
					if err := p1Deliver(e, MsgProposal, signedProposal(setup, 1, b, justify)); err != nil {
						t.Fatal(err)
					}
				}
				switch path {
				case 0: // imported before the proposal: fast path
					efcEvent(t, e, EventBlockImported, b, p)
					prop()
				case 1: // import notice after the proposal
					prop()
					efcEvent(t, e, EventBlockImported, b, p)
				case 2: // header vote
					prop()
					efcEvent(t, e, EventBlockHeaderKnown, b, p)
				case 3: // deferred check
					prop()
					efcEvent(t, e, EventBlockImported, p, types.Hash{})
					efcEvent(t, e, EventBlockChecked, b, p)
				}
				efcStanding(t, e, 1)
				n, jv := efcVotedOrSent(e, ch, 1)
				if control {
					// The import-gated engine does not vote on a header alone.
					if want := twoPhase || path != 2; (n == 1 && jv) != want {
						t.Fatalf("twoPhase=%v path=%d control: sent=%d journalled=%v, want vote=%v", twoPhase, path, n, jv, want)
					}
					continue
				}
				if n != 0 || jv {
					t.Fatalf("twoPhase=%v path=%d: non-extending block voted: sent=%d journalled=%v", twoPhase, path, n, jv)
				}
			}
		}
	}
}

// efcLegacyNoParent delivers the proposal and an import or check notice
// for b without its parent (path 0: import, 1: check, 2: header known).
func efcLegacyNoParent(t *testing.T, twoPhase bool, path int, j, b types.Hash, caughtUp bool) (*ConsensusEngine, chan EngineOutput) {
	t.Helper()
	e, ch, setup, justify := efcLegacy(t, twoPhase, j)
	if err := p1Deliver(e, MsgProposal, signedProposal(setup, 1, b, justify)); err != nil {
		t.Fatal(err)
	}
	switch path {
	case 0:
		efcEvent(t, e, EventBlockImported, b, types.Hash{})
	case 1:
		efcEvent(t, e, EventBlockChecked, b, types.Hash{})
	case 2:
		efcEvent(t, e, EventBlockImported, b, types.Hash{})
		efcEvent(t, e, EventBlockChecked, b, types.Hash{})
		efcEvent(t, e, EventBlockHeaderKnown, b, types.Hash{})
	}
	if caughtUp {
		efcStanding(t, e, 1)
	} else {
		efcStandingVote(t, e, 1)
	}
	return e, ch
}

// Non-profile-1: the block's parent is never reported. No vote.
func TestExtendsFailClosedLegacyParentNeverReported(t *testing.T) {
	for _, twoPhase := range []bool{true, false} {
		for path := 0; path < 3; path++ {
			e, ch := efcLegacyNoParent(t, twoPhase, path, types.Hash{0x1F}, types.Hash{0x3F}, true)
			if n, jv := efcVotedOrSent(e, ch, 1); n != 0 || jv {
				t.Fatalf("twoPhase=%v path=%d: voted with the parent never reported: sent=%d journalled=%v", twoPhase, path, n, jv)
			}
		}
	}
}

// Non-profile-1: the vote held for an unknown parent is cast once a later
// notice reports a parent that extends: a re-sent import notice, the
// deferred check, or the header (two-phase at once; import-gated through
// the standing vote).
func TestExtendsFailClosedLegacyParentArrivesLater(t *testing.T) {
	j, b := types.Hash{0x1F}, types.Hash{0x3F}
	for _, twoPhase := range []bool{true, false} {
		for _, route := range []string{"import", "checked", "header"} {
			e, ch := efcLegacyNoParent(t, twoPhase, 2, j, b, false)
			if n, jv := efcVotedOrSent(e, ch, 1); n != 0 || jv {
				t.Fatalf("twoPhase=%v %s: voted before the parent was known: sent=%d journalled=%v", twoPhase, route, n, jv)
			}
			switch route {
			case "import":
				efcEvent(t, e, EventBlockImported, b, j)
			case "checked":
				efcEvent(t, e, EventBlockChecked, b, j)
			case "header":
				efcEvent(t, e, EventBlockHeaderKnown, b, j)
				if !twoPhase {
					efcStandingVote(t, e, 1)
				}
			}
			if n, jv := efcVotedOrSent(e, ch, 1); n != 1 || !jv {
				t.Fatalf("twoPhase=%v %s: no vote once the parent arrived: sent=%d journalled=%v, want 1/true", twoPhase, route, n, jv)
			}
		}
	}
}
