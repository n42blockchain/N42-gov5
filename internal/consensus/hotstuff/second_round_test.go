// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
)

// ledView returns member l leading view v with block h, whose own Round-1 quorum
// is reached and whose own CommitVote is in: two of the three CommitVotes needed
// are missing.
func ledView(t *testing.T, v ViewNumber) (a *aaEnv, h types.Hash) {
	t.Helper()
	probe := aaNew(t, 0, v, 1)
	a = aaNew(t, probe.leader(v), v, 1)
	h = aaHash(v)
	a.e.mu.Lock()
	a.e.commitCollector = NewVoteCollector(v, h, a.setup.vs.Len())
	a.e.roundState.RecordCommitVoteHash(v, h) // recorded before it is sent
	a.e.mu.Unlock()
	a.commitVote(v, h, int(a.e.myIndex))
	if _, silent := a.e.VoteFloor(); silent {
		t.Fatal("the leader signs nothing")
	}
	a.outs()
	return a, h
}

func (a *aaEnv) commitVote(v ViewNumber, h types.Hash, voter int) {
	a.t.Helper()
	if err := p1Deliver(a.e, MsgCommitVote, &CommitVote{View: v, BlockHash: h, Voter: ValidatorIndex(voter),
		Signature: a.setup.keys[voter].Sign(a.e.commitSigningMessage(v, h)).Marshal()}); err != nil {
		a.t.Logf("commit vote of %d: %v", voter, err)
	}
}

func (a *aaEnv) others() []int {
	var o []int
	for i := range a.setup.keys {
		if ValidatorIndex(i) != a.e.myIndex {
			o = append(o, i)
		}
	}
	return o
}

// report hands the node a verified Round-1 certificate by a view report, reply by
// a view_cert answer.
func (a *aaEnv) report(q QuorumCertificate) {
	a.t.Helper()
	if err := a.e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCVote, CertView: q.View, QC: &q}); err != nil {
		a.t.Fatal(err)
	}
}

func (a *aaEnv) reply(q QuorumCertificate) {
	a.t.Helper()
	_, _ = a.e.AcceptViewCert(vcQCBody(a.t, ViewReportKindQCVote, q), a.e.CurrentView())
}

func committedOnce(t *testing.T, outs []EngineOutput, h types.Hash) {
	t.Helper()
	n := 0
	for _, o := range outs {
		if o.Type == OutputBlockCommitted {
			if n++; o.Hash != h {
				t.Fatalf("committed %x, want %x", o.Hash, h)
			}
		}
	}
	if n != 1 {
		t.Fatalf("%d commits, want 1", n)
	}
}

// The leader's own certificate comes back before its Timeout: it stays, counts
// the CommitVotes and commits.
func TestSecondRoundLeaderStaysForItsVotes(t *testing.T) {
	for _, road := range []func(*aaEnv, QuorumCertificate){(*aaEnv).report, (*aaEnv).reply} {
		a, h := ledView(t, 21)
		road(a, a.prepareQC(21))
		if s := a.state(); s.View != 21 || s.Lock != 21 {
			t.Fatalf("state %+v, want view 21 with lock 21", s)
		}
		a.e.mu.Lock()
		held := a.e.pendingCommitQC
		a.e.mu.Unlock()
		if held != nil {
			t.Fatal("the leader holds a CommitVote as a member would")
		}
		for _, i := range a.others()[:2] {
			a.commitVote(21, h, i)
		}
		committedOnce(t, a.outs(), h)
		if s := a.state(); s.View != 22 || s.Committed != 21 {
			t.Fatalf("state %+v, want view 22, committed 21", s)
		}
		a.e.mu.Lock()
		noted := a.e.ch.aboveMarker
		a.e.mu.Unlock()
		if noted != h {
			t.Fatalf("the vote rule knows %x, want the committed %x", noted, h)
		}
	}
}

// A member that does not lead casts its CommitVote on such a certificate, once,
// and moves only after its own Timeout, also with a certificate it holds.
func TestSecondRoundMemberCastsItsCommitVote(t *testing.T) {
	const v ViewNumber = 21
	a := aaNew(t, 0, v, 1)
	if a.leader(v) == 0 {
		t.Fatal("member 0 leads")
	}
	p := p1Proposal(a.setup, p1TestIdentity, v, aaHash(v), GenesisQC(), a.leader(v))
	_ = p1Deliver(a.e, MsgProposal, p)
	a.e.noteProfile1HeaderView(aaHash(v), v)
	p1Event(t, a.e, EventBlockChecked, aaHash(v), p1TestIdentity.GenesisHash)
	p1Event(t, a.e, EventBlockImported, p1TestIdentity.GenesisHash, types.Hash{})
	p1Executed(t, a.e, aaHash(v), p1TestIdentity.GenesisHash)
	a.outs()
	votes := 0
	for range 2 {
		a.report(a.prepareQC(v))
		for _, o := range a.outs() {
			if o.Message != nil && o.Message.Type == MsgCommitVote {
				votes++
			}
		}
	}
	if s := a.state(); s.View != v || s.Lock != v || votes != 1 {
		t.Fatalf("state %+v, %d commit votes, want view and lock %d and one vote", s, votes, v)
	}
	a.timedOut(v)
	a.report(a.prepareQC(v))
	if s := a.state(); s.View != v+1 {
		t.Fatalf("view %d after the own Timeout, want %d", s.View, v+1)
	}
}

// The leader left its view by a certificate of a higher one, or after its
// Timeout; the CommitVotes come then. It commits and stays where it is.
func TestLateSecondRoundCommits(t *testing.T) {
	a, h := ledView(t, 21)
	a.timedOut(21)
	a.report(a.prepareQC(21))
	before := a.state()
	if before.View != 22 || before.Committed != 0 {
		t.Fatalf("state %+v, want view 22 without a commit", before)
	}
	a.outs()
	o := a.others()
	a.commitVote(21, h, o[0])
	a.commitVote(21, h, o[0])                // a copy counts once
	a.commitVote(21, types.Hash{0xEE}, o[1]) // another block counts for nothing,
	a.commitVote(21, h, o[1])                // nor does the second vote of its sender
	_ = p1Deliver(a.e, MsgCommitVote, &CommitVote{View: 21, BlockHash: h, Voter: ValidatorIndex(o[2]),
		Signature: a.setup.keys[o[0]].Sign(a.e.commitSigningMessage(21, h)).Marshal()}) // not signed by its sender
	if s := a.state(); s.Committed != 0 {
		t.Fatalf("committed %d without a quorum", s.Committed)
	}
	a.outs()
	a.commitVote(21, h, o[2])
	outs := a.outs()
	committedOnce(t, outs, h)
	decides := 0
	for _, o := range outs {
		if o.Message == nil {
			continue
		}
		d, ok := o.Message.Payload.(*Decide)
		if !ok {
			t.Fatalf("message of type %d for a view that was left", o.Message.Type)
		}
		if err := a.e.verifyCommitQCWithSet(&d.CommitQC, a.setup.vs); err != nil || d.View != 21 {
			t.Fatalf("Decide of view %d: %v", d.View, err)
		}
		decides++
	}
	after := a.state()
	before.Committed = 21
	if decides != 1 || after != before {
		t.Fatalf("%d Decides, state %+v, want one and %+v", decides, after, before)
	}
}

// Votes that came before the view was left count with those that come after.
func TestLateSecondRoundKeepsTheVotesItHad(t *testing.T) {
	a, h := ledView(t, 21)
	o := a.others()
	a.commitVote(21, h, o[0])
	a.timedOut(21)
	a.report(a.prepareQC(21))
	a.outs()
	a.commitVote(21, h, o[1])
	committedOnce(t, a.outs(), h)
}

// A member that signs no Timeouts takes the end of its view timer for its own.
func TestSecondRoundOfASilentMemberEndsWithItsTimer(t *testing.T) {
	const v ViewNumber = 21
	a := aaNew(t, 0, v, 1)
	a.e.mu.Lock()
	a.e.floorPending = true
	a.e.mu.Unlock()
	a.report(a.prepareQC(v))
	if s := a.state(); s.View != v || s.Lock != v {
		t.Fatalf("state %+v before the timer ended, want view and lock %d", s, v)
	}
	a.e.mu.Lock()
	err := a.e.sendTimeout(v, timeoutCauseTimer)
	a.e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	a.report(a.prepareQC(v))
	if s := a.state(); s.View != v+1 {
		t.Fatalf("view %d after the timer ended, want %d", s.View, v+1)
	}
	for _, o := range a.outs() {
		if o.Message != nil {
			t.Fatalf("a silent member sent a message of type %d", o.Message.Type)
		}
	}
}

// A commit above the view ends the collecting, and only the last views count.
func TestLateSecondRoundEnds(t *testing.T) {
	a, h := ledView(t, 21)
	a.timedOut(21)
	a.report(a.prepareQC(21))
	q := a.commitQC(23)
	if err := p1Deliver(a.e, MsgDecide, &Decide{View: 23, BlockHash: q.BlockHash, CommitQC: q}); err != nil {
		t.Fatal(err)
	}
	a.outs()
	for _, i := range a.others() {
		a.commitVote(21, h, i)
	}
	outs := a.outs()
	if n := countOutputs(outs, OutputBlockCommitted, 0) + countOutputs(outs, OutputBroadcast, MsgDecide); n != 0 || a.state().Committed != 23 {
		t.Fatalf("%d commits and Decides below the commit of 23, committed %d", n, a.state().Committed)
	}

	b, _ := ledView(t, 21)
	b.e.SetRotateOnTimeout(true, 0)
	b.e.mu.Lock()
	defer b.e.mu.Unlock()
	b.e.leaderTenure = 1000 // one member leads them all
	b.e.myIndex = b.e.LeaderForView(21, b.setup.vs)
	for v := ViewNumber(21); v < 21+openLedViews+2; v++ {
		b.e.roundState.currentView = v
		b.e.commitCollector = NewVoteCollector(v, aaHash(v), 4)
		b.e.closeLedView()
	}
	open := 0
	for _, c := range b.e.closedLedViews {
		if c.open != nil {
			open++
		}
	}
	if open != openLedViews || b.e.closedLedViews[0].open != nil {
		t.Fatalf("%d open views, want the last %d", open, openLedViews)
	}
}

// A CommitQC of a view already left commits by any road; one below the last
// commit is only looked up on the own chain, once.
func TestCommitQCOfAnOlderViewCommits(t *testing.T) {
	roads := map[string]func(*aaEnv, QuorumCertificate) error{
		"decide": func(a *aaEnv, q QuorumCertificate) error {
			return p1Deliver(a.e, MsgDecide, &Decide{View: q.View, BlockHash: q.BlockHash, CommitQC: q})
		},
		"report": func(a *aaEnv, q QuorumCertificate) error {
			return a.e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCCommit, CertView: q.View, QC: &q})
		},
		"timeout": func(a *aaEnv, q QuorumCertificate) error {
			return am38Deliver(a.t, a.e, a.timeout(a.e.CurrentView(), a.other(-1), q))
		},
	}
	for name, road := range roads {
		t.Run(name, func(t *testing.T) {
			a := aaNew(t, 0, 21, 1)
			a.e.mu.Lock()
			lock := a.prepareQC(20) // the lock is above the commit that comes
			a.e.raiseLockInPlace(&lock, adoptSrc{name: "test"})
			a.e.mu.Unlock()
			before := a.state()
			if err := road(a, a.commitQC(19)); err != nil {
				t.Fatal(err)
			}
			committedOnce(t, a.outs(), aaHash(19))
			before.Committed = 19
			if s := a.state(); s != before {
				t.Fatalf("state %+v, want %+v", s, before)
			}
			for range 2 {
				if err := road(a, a.commitQC(19)); err != nil {
					t.Fatal(err)
				}
				if err := road(a, a.commitQC(18)); err != nil {
					t.Fatal(err)
				}
			}
			lookups := 1
			if name == "timeout" { // not looked at: nothing above the last commit
				lookups = 0
			}
			outs := a.outs()
			if c, o := countOutputs(outs, OutputBlockCommitted, 0), countOutputs(outs, OutputOlderCommitQC, 0); c != 0 || o != lookups {
				t.Fatalf("%d commits and %d lookups, want 0 and %d", c, o, lookups)
			}
			if err := road(a, a.prepareQC(20)); err != nil {
				t.Fatal(err)
			}
			if s := a.state(); s.Committed != 19 {
				t.Fatalf("a Round-1 certificate committed view %d", s.Committed)
			}
		})
	}
}

// An older committed block is on the own chain, not placed yet (it is looked up
// again with the next copy), or on another one: the member halts.
func TestOlderCommitIsLookedUpOnTheOwnChain(t *testing.T) {
	s, e, p, own, _ := undecidedService(t)
	older := EngineOutput{Type: OutputOlderCommitQC, View: 1, Hash: types.Hash{0xD7}}
	remembered := func() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.olderCommits[older.Hash] }
	e.olderCommits[older.Hash] = true
	p.onChain = true
	if s.handleOutput(older, time.Now()); !remembered() || s.SafetyHalted() {
		t.Fatalf("on the own chain: remembered %v, halted %v", remembered(), s.SafetyHalted())
	}
	p.onChain = false
	if s.handleOutput(older, time.Now()); remembered() || s.SafetyHalted() {
		t.Fatalf("not placed: remembered %v, halted %v", remembered(), s.SafetyHalted())
	}
	p.err = &consensus.ConflictingCommitError{Target: older.Hash, TargetNumber: 9, Height: 9, Committed: own.BlockHash, Incoming: older.Hash}
	if s.handleOutput(older, time.Now()); !s.SafetyHalted() {
		t.Fatal("a conflicting older commit did not halt the member")
	}
}

// A restart in a view the record says was timed out there: no CommitVote, and the
// certificate moves the view at once.
func TestSecondRoundIsClosedByATimeoutOfTheRecord(t *testing.T) {
	const v ViewNumber = 21
	a := aaNew(t, 0, v, 1)
	a.e.RestoreHighestTimeoutView(v)
	a.report(a.prepareQC(v))
	if s := a.state(); s.View != v+1 {
		t.Fatalf("view %d, want %d", s.View, v+1)
	}
	if n := countOutputs(a.outs(), OutputSendToValidator, MsgCommitVote); n != 0 {
		t.Fatalf("%d CommitVotes after the Timeout", n)
	}
}

// fill leaves no place in the output channel, so the next outputs are dropped.
func (a *aaEnv) fill() {
	for len(a.j.out) < cap(a.j.out) {
		a.j.out <- EngineOutput{}
	}
}

// A commit whose output was dropped is not the last commit, and the next copy of
// the certificate or the next late vote commits.
func TestDroppedCommitIsTakenFromTheNextCopy(t *testing.T) {
	a := aaNew(t, 0, 21, 1)
	q := a.commitQC(20)
	a.fill()
	if err := p1Deliver(a.e, MsgDecide, &Decide{View: 20, BlockHash: q.BlockHash, CommitQC: q}); err != nil {
		t.Fatal(err)
	}
	if s := a.state(); s.Lock != 20 || s.Committed != 0 {
		t.Fatalf("state %+v, want lock 20 without a commit", s)
	}
	a.outs()
	for range 2 {
		if err := am38Deliver(t, a.e, a.timeout(21, a.other(-1), q)); err != nil {
			t.Fatal(err)
		}
	}
	committedOnce(t, a.outs(), q.BlockHash)

	b, h := ledView(t, 21)
	b.timedOut(21)
	b.report(b.prepareQC(21))
	b.outs()
	o := b.others()
	b.commitVote(21, h, o[0])
	b.fill()
	b.commitVote(21, h, o[1])
	if s := b.state(); s.Lock != 21 || s.Committed != 0 {
		t.Fatalf("state %+v, want lock 21 without a commit", s)
	}
	b.outs()
	b.commitVote(21, h, o[2])
	outs := b.outs()
	committedOnce(t, outs, h)
	if n := countOutputs(outs, OutputBroadcast, MsgDecide); n != 1 {
		t.Fatalf("%d Decides, want 1", n)
	}
}

// The usual case: the lock is the Round-1 certificate of the block itself.
func TestCommitQCOfTheLocksViewCommits(t *testing.T) {
	a := aaNew(t, 0, 21, 1)
	for i, q := range []QuorumCertificate{a.prepareQC(20), a.commitQC(20)} {
		if s := a.state(); s.Committed != 0 {
			t.Fatalf("committed %d on the Round-1 certificate", s.Committed)
		}
		if err := am38Deliver(t, a.e, a.timeout(21, a.others()[i], q)); err != nil {
			t.Fatal(err)
		}
	}
	committedOnce(t, a.outs(), aaHash(20))
}

// A CommitQC below the lock commits on every road whose certificate may be one.
func TestCommitQCBelowTheLockCommitsOnEveryRoad(t *testing.T) {
	const v, below ViewNumber = 21, 19
	// These carry a Round-1 certificate by definition; the last is refused whole.
	never := map[string]bool{"proposal_prepareqc": true, "late_proposal_prepareqc": true, "late_prepareqc": true, "timeout_current_bad_sender": true}
	proposal := func(view ViewNumber) func(*aaEnv, QuorumCertificate) error {
		return func(a *aaEnv, q QuorumCertificate) error {
			return p1Deliver(a.e, MsgProposal, p1Proposal(a.setup, p1TestIdentity, view, types.Hash{0xB3}, q, a.leader(view)))
		}
	}
	roads := append([]aaSource{{"proposal_justify", always, proposal(v)}, {"late_proposal_justify", always, proposal(v - 1)},
		{"sync_tc_of_the_held_view", always, func(a *aaEnv, q QuorumCertificate) error {
			held, tc := p1TC(a.t, a.setup, v-1, GenesisQC()), p1TC(a.t, a.setup, v-1, q)
			a.e.mu.Lock()
			a.e.roundState.UpdateHighestTC(&held)
			a.e.mu.Unlock()
			tm := a.timeout(v, a.other(-1), GenesisQC())
			tm.HighTC = &tc
			return am38Deliver(a.t, a.e, tm)
		}}}, aaSources...)
	for _, src := range roads {
		if !src.ok(-2) {
			continue
		}
		t.Run(src.name, func(t *testing.T) {
			a := aaNew(t, 0, v, 1)
			a.e.mu.Lock()
			lock := a.prepareQC(20)
			a.e.raiseLockInPlace(&lock, adoptSrc{name: "test"})
			a.e.mu.Unlock()
			if err := src.deliver(a, a.commitQC(below)); err != nil {
				t.Logf("deliver: %v", err)
			}
			want := below
			if never[src.name] {
				want = 0
			}
			if s := a.state(); s.Committed != want || s.View != v || s.Lock != 20 {
				t.Fatalf("state %+v, want committed %d in view %d with lock 20", s, want, v)
			}
		})
	}
}

// Other chains keep the rules they had.
func TestSecondRoundRulesAreProfile1Only(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, ch := newTestEngine(t, setup, 0)
	e.mu.Lock()
	defer e.mu.Unlock()
	const v ViewNumber = 21
	h := aaHash(v)
	c := NewVoteCollector(v, h, 4)
	msg := e.commitSigningMessage(v, h)
	for i := range 3 {
		if err := c.AddVerifiedVoteFromBytes(ValidatorIndex(i), setup.keys[i].Sign(msg).Marshal()); err != nil {
			t.Fatal(err)
		}
	}
	qc, err := c.BuildQCWithMessage(setup.vs, msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.verifyCommitQCWithSet(qc, setup.vs); err != nil {
		t.Fatalf("precondition: %v", err)
	}
	e.commitByQC(qc, "test")
	if n := len(drainOutputs(ch)); n != 0 || e.roundState.LastCommittedQC().View != 0 {
		t.Fatalf("%d outputs, committed %d", n, e.roundState.LastCommittedQC().View)
	}
	if e.secondRoundOpen(v) {
		t.Fatal("the second round holds the view")
	}
	e.roundState.currentView = v
	e.myIndex = e.LeaderForView(v, setup.vs)
	e.commitCollector = NewVoteCollector(v, h, 4)
	e.closeLedView()
	if n := len(e.closedLedViews); n != 1 || e.closedLedViews[0].open != nil {
		t.Fatalf("%d closed views, or its votes are still collected", n)
	}
}

// A running node's commit holds the votes while its header is missing, then counts as the committed head.
func TestCommitWithoutItsHeaderHoldsOtherVotes(t *testing.T) {
	g, a1, sibling, higher := p1TestIdentity.GenesisHash, types.Hash{0xA1}, types.Hash{0xB1}, aaHash(20)
	c20, child, onLock := aaHash(19), types.Hash{0xC1}, types.Hash{0xC2}
	roads := map[string]func(*aaEnv, QuorumCertificate) error{
		"decide": func(a *aaEnv, q QuorumCertificate) error {
			return p1Deliver(a.e, MsgDecide, &Decide{View: q.View, BlockHash: q.BlockHash, CommitQC: q})
		},
		"timeout": func(a *aaEnv, q QuorumCertificate) error {
			return am38Deliver(a.t, a.e, a.timeout(a.e.CurrentView(), a.other(-1), q))
		},
	}
	for name, road := range roads {
		for _, late := range []bool{true, false} { // the commit of a view left or, by the Decide, of the current one
			if !late && name != "decide" {
				continue
			}
			t.Run(fmt.Sprintf("%s/late=%v", name, late), func(t *testing.T) {
				view := ViewNumber(21)
				if !late {
					view = 19
				}
				a := aaNew(t, 0, view, 1)
				chain := newFakeCommittedChain(g)
				tip := g
				for i := range 20 {
					h := types.Hash{0xD0, byte(i)}
					chain.add(h, tip)
					tip = h
				}
				chain.add(a1, tip)
				chain.add(sibling, a1)
				chain.commit(a1)
				a.e.SetCommittedChain(chain)
				want := func(when string, v headVerdict, blocks ...types.Hash) {
					t.Helper()
					for _, b := range blocks {
						if got := chVerdict(a.e, b); got != v {
							t.Fatalf("%s: verdict of %x is %v, want %v", when, b[:3], got, v)
						}
					}
				}
				want("before the commit", headAllow, sibling)
				if err := road(a, a.commitQC(19)); err != nil {
					t.Fatal(err)
				}
				if s := a.state(); s.Committed != 19 {
					t.Fatalf("precondition: committed %d", s.Committed)
				}
				a.e.mu.Lock()
				lock := a.prepareQC(20)
				a.e.roundState.UpdateLockedQC(&lock)
				a.e.recordCommittedHeadParent(child, c20)
				a.e.recordCommittedHeadParent(onLock, higher)
				a.e.mu.Unlock()
				// Where the commit itself stands is not known, so not even its child gets a vote.
				want("header missing", headWait, c20, child)
				want("header missing", headWait, higher, onLock) // the lock does not show where it stands
				reads := chain.headerReads()
				chain.readOf = map[types.Hash]int{}
				want("header missing", headWait, sibling, a1)
				if chain.readOf[tip] != 0 {
					t.Fatal("the walk went below the marker")
				}
				if n := chain.headerReads() - reads; n > 12 { // only the commit, the lock and the two blocks
					t.Fatalf("%d header reads for two verdicts: %x", n, chain.readOf)
				}
				chain.add(c20, a1)
				want("header here", headAllow, c20, child)
				want("header here", headRefuse, sibling)
				chain.commit(c20)
				want("marker there", headAllow, child)
				a.e.mu.Lock()
				defer a.e.mu.Unlock()
				if a.e.ch.aboveMarker != (types.Hash{}) {
					t.Fatal("kept after the marker reached it")
				}
			})
		}
	}
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.noteCommitted(&QuorumCertificate{View: 1, BlockHash: a1}); e.ch.aboveMarker != (types.Hash{}) {
		t.Fatal("off profile 1 a running commit is noted")
	}
	// Nor does the lock's block help a restarted one.
	e.ch.chain = chGenesisChain()
	e.noteRestartCommitted(&QuorumCertificate{View: 9, BlockHash: c20})
	e.roundState.UpdateLockedQC(&QuorumCertificate{View: 10, BlockHash: higher})
	e.recordCommittedHeadParent(onLock, higher)
	if v, _, _ := e.checkCommittedHead(onLock); v != headWait {
		t.Fatalf("off profile 1, header missing: %v, want wait", v)
	}
}

// A Decide whose commit went out but whose view change was dropped is known to the
// vote rule.
func TestDecideWithADroppedViewChangeIsNoted(t *testing.T) {
	a := aaNew(t, 0, 21, 1)
	q := a.commitQC(21)
	a.e.SetVoteJournal(nil) // it would empty the channel
	for len(a.j.out) < cap(a.j.out)-1 {
		a.j.out <- EngineOutput{}
	}
	_ = p1Deliver(a.e, MsgDecide, &Decide{View: 21, BlockHash: q.BlockHash, CommitQC: q})
	outs := drainOutputs(a.j.out)
	if countOutputs(outs, OutputBlockCommitted, 0) != 1 || countOutputs(outs, OutputViewChanged, 0) != 0 {
		t.Fatal("precondition: the commit goes out, the view change does not")
	}
	a.e.mu.Lock()
	defer a.e.mu.Unlock()
	if a.e.ch.aboveMarker != q.BlockHash {
		t.Fatalf("the vote rule knows %x", a.e.ch.aboveMarker)
	}
}

// A commit that waits for its link is not dropped when the marker moves below it,
// and later only when it is shown to be on the marker's chain.
func TestWaitingCommitIsDroppedOnlyWhenItsLinkIsShown(t *testing.T) {
	g := p1TestIdentity.GenesisHash
	block := func(branch byte, height int) types.Hash { return types.Hash{branch, byte(height), 1} }
	for _, header := range []bool{true, false} {
		t.Run(fmt.Sprintf("its header known=%v", header), func(t *testing.T) {
			a := aaNew(t, 0, 300, 1)
			chain := newFakeCommittedChain(g)
			grow := func(from, to int) {
				for i := from; i <= to; i++ {
					parent := block(0xA0, i-1)
					if i == 1 {
						parent = g
					}
					chain.add(block(0xA0, i), parent)
				}
			}
			grow(1, 1)
			chain.commit(block(0xA0, 1))
			a.e.SetCommittedChain(chain)
			x := aaHash(250) // the block at height 200
			if header {
				chain.mu.Lock()
				chain.headers[x] = fcHeader{num: 200, parent: block(0xA0, 199)}
				chain.mu.Unlock()
			}
			q := a.commitQC(250)
			if err := am38Deliver(t, a.e, a.timeout(300, a.other(-1), q)); err != nil {
				t.Fatal(err)
			}
			grow(2, 3) // a pull that stops at 3
			chain.commit(block(0xA0, 3))
			fork := block(0xB0, 4)
			chain.add(fork, block(0xA0, 3))
			for range 2 {
				if v := chVerdict(a.e, fork); v == headAllow {
					t.Fatal("a fork at 4 gets a vote")
				}
			}
			waiting := func() bool { a.e.mu.Lock(); defer a.e.mu.Unlock(); return a.e.ch.aboveMarker == x }
			if last, undecided := a.e.UndecidedCommit(); !waiting() || !undecided || last.BlockHash != x {
				t.Fatalf("the commit no longer waits: rule %v, undecided %v", waiting(), undecided)
			}
			// Its chain comes.
			grow(4, 199)
			chain.mu.Lock()
			chain.headers[x] = fcHeader{num: 200, parent: block(0xA0, 199)}
			chain.mu.Unlock()
			if v := chVerdict(a.e, fork); v != headRefuse {
				t.Fatalf("the fork below the commit: %v, want refuse", v)
			}
			chain.add(block(0xA0, 201), x)
			chain.commit(block(0xA0, 201))
			next := block(0xA0, 202)
			chain.add(next, block(0xA0, 201))
			if v := chVerdict(a.e, next); v != headAllow || waiting() {
				t.Fatalf("on the marker's chain: %v, still waiting %v", v, waiting())
			}
		})
	}
	// The marker passes its height on another branch.
	a := aaNew(t, 0, 300, 1)
	chain := newFakeCommittedChain(g)
	a.e.SetCommittedChain(chain)
	x, y, next := aaHash(250), types.Hash{0xC1}, types.Hash{0xC2}
	for _, b := range []struct{ h, parent types.Hash }{{x, g}, {types.Hash{0xC0}, g}, {y, types.Hash{0xC0}}, {next, y}} {
		chain.add(b.h, b.parent)
	}
	if err := am38Deliver(t, a.e, a.timeout(300, a.other(-1), a.commitQC(250))); err != nil {
		t.Fatal(err)
	}
	chain.commit(y)
	child := types.Hash{0xC3}
	chain.add(child, x)
	for _, b := range []types.Hash{next, child} {
		if v := chVerdict(a.e, b); v != headWait {
			t.Fatalf("two committed branches: verdict %v, want wait", v)
		}
	}
	a.e.mu.Lock()
	defer a.e.mu.Unlock()
	if a.e.ch.aboveMarker != x || a.e.ch.forked != x {
		t.Fatal("the commit on the other branch was forgotten or not reported")
	}
}
