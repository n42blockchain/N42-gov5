// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"slices"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

func nothingHeld(types.Hash) (types.Hash, bool) { return types.Hash{}, false }

// whMember is member 0 of seven, restored in view 30 with its Timeouts given up
// to view timeout and a withheld entry QC of view 29.
func whMember(t *testing.T, setup *testSetup, timeout ViewNumber) (*ConsensusEngine, chan EngineOutput, types.Hash) {
	t.Helper()
	e, out := newP1Engine(t, setup, 0)
	e.RestoreState(30, GenesisQC(), GenesisQC(), 0)
	e.RestoreHighestTimeoutView(timeout)
	block := types.Hash{0x29}
	qc := p1QC(t, setup.keys, setup.vs, 29, block, H2V4VoteSigningMessage(p1TestIdentity, 29, block), p1Quorum(setup)...)
	e.RestoreEntryQC(&qc)
	e.WithholdRestoredCertificates(nothingHeld)
	e.SetVoteJournal(&dbVoteJournal{db: memdb.NewTestDB(t)})
	return e, out, block
}

// lateAnswers gives e the Timeout of member 1 for view and returns the answers.
func lateAnswers(t *testing.T, setup *testSetup, e *ConsensusEngine, out chan EngineOutput, view ViewNumber) (answers []EngineOutput) {
	t.Helper()
	drainOutputs(out)
	_ = am38Deliver(t, e, am38Timeout(setup, e, view, 1, GenesisQC()))
	for _, o := range drainOutputs(out) {
		if o.Message != nil && o.Message.Type == MsgTimeout {
			answers = append(answers, o)
		}
	}
	return answers
}

// A late Timeout is answered only for a view that the durable record gives up,
// and the answer goes to every peer directly.
func TestLateTimeoutAnswerRestsOnTheRecord(t *testing.T) {
	setup := newTestSetup(t, 7)
	e, out, _ := whMember(t, setup, 27)
	if got := lateAnswers(t, setup, e, out, 28); len(got) != 0 {
		t.Fatal("answered for view 28, the record gives up 27 only")
	}
	if got := lateAnswers(t, setup, e, out, 27); len(got) != 1 || !got[0].Direct {
		t.Fatalf("view 27: %d answers, want one sent directly", len(got))
	}

	// A Timeout that could not be written gives up nothing.
	e, out, _ = whMember(t, setup, 27)
	e.SetVoteJournal(&dbVoteJournal{db: memdb.NewTestDB(t), fail: errors.New("disk full")})
	if err := timeoutNow(e); err == nil {
		t.Fatal("the failed write is not reported")
	}
	if got := lateAnswers(t, setup, e, out, 28); len(got) != 0 {
		t.Fatal("answered for view 28 after a failed write")
	}

	// A member that left the set answers nothing.
	e, out, _ = whMember(t, setup, 27)
	e.mu.Lock()
	e.removed = true
	e.mu.Unlock()
	if got := lateAnswers(t, setup, e, out, 27); len(got) != 0 {
		t.Fatal("a removed member answered")
	}
}

// An answer that could not be sent does not count as given.
func TestUnsentLateTimeoutAnswerIsRepeated(t *testing.T) {
	setup := newTestSetup(t, 7)
	e, out, _ := whMember(t, setup, 30)
	for len(out) < cap(out) {
		out <- EngineOutput{}
	}
	if err := am38Deliver(t, e, am38Timeout(setup, e, 27, 1, GenesisQC())); err == nil {
		t.Fatal("the full channel is not reported")
	}
	if got := lateAnswers(t, setup, e, out, 27); len(got) != 1 {
		t.Fatalf("%d answers after a failed one, want 1", len(got))
	}
}

// Only the durable block releases a certificate, not the notice before its write.
func TestWithheldCertificateNeedsTheDurableBlock(t *testing.T) {
	e, _, block := whMember(t, newTestSetup(t, 7), 30)
	withheld := func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.withheldQCLocked() != nil
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: block, PrePersist: true}); err != nil {
		t.Fatal(err)
	}
	if !withheld() {
		t.Fatal("released before the block is durable")
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: block}); err != nil {
		t.Fatal(err)
	}
	if withheld() {
		t.Fatal("still withheld with the block durable")
	}
}

// A certificate for the block of the lock or of the committed QC is sent.
func TestCertificateOfTheLockIsNotWithheld(t *testing.T) {
	setup, block := newTestSetup(t, 4), types.Hash{0x09}
	qc := p1VoteQC(t, setup, p1TestIdentity, 9, block)
	for name, st := range map[string][2]QuorumCertificate{"lock": {qc, GenesisQC()}, "committed": {GenesisQC(), qc}} {
		e, _ := newP1Engine(t, setup, 0)
		e.RestoreState(12, st[0], st[1], 0)
		e.RestoreEntryQC(&qc)
		e.WithholdRestoredCertificates(nothingHeld)
		if e.withheld.qcView != 0 {
			t.Errorf("%s: QC(%d) withheld", name, e.withheld.qcView)
		}
	}
	// Other profiles withhold nothing.
	e, _ := newTestEngine(t, setup, 0)
	e.entryQC = &qc
	e.WithholdRestoredCertificates(nothingHeld)
	if e.withheld.qcView != 0 {
		t.Error("withheld outside profile 1")
	}
}

// Ruling 49 (b): a restored CommitQC is sent, becomes the lock when it lies
// below the own view, and its block is asked for until it is here.
func TestRestoredCommitQCIsNotWithheld(t *testing.T) {
	setup, block := newTestSetup(t, 4), types.Hash{0x24}
	commit := p1CommitQC(t, setup, p1TestIdentity, 24, block)
	tc := p1TC(t, setup, 26, commit)
	for _, c := range []struct {
		name string
		view ViewNumber
		qc   *QuorumCertificate
		tc   *TimeoutCertificate
		lock ViewNumber
	}{
		{"in the TC", 32, nil, &tc, 24},
		{"entry QC", 25, &commit, nil, 24},
		{"entry QC of the own view", 24, &commit, nil, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, out := newP1Engine(t, setup, 0)
			e.SetVoteJournal(&dbVoteJournal{db: memdb.NewTestDB(t)})
			e.RestoreState(c.view, GenesisQC(), GenesisQC(), 0)
			if dropped, _ := e.RestoreEntryCertificates(c.tc, nil); dropped {
				t.Fatal("the TC does not verify")
			}
			e.RestoreEntryQC(c.qc)
			e.restoreUndecidedCommit(nil)
			e.WithholdRestoredCertificates(nothingHeld)
			if e.withheld.qcView != 0 || e.withheld.tcView != 0 || (e.sendableTC() != nil) != (c.tc != nil) {
				t.Fatalf("withheld: %+v", e.withheld)
			}
			if got := e.LockedQC().View; got != c.lock {
				t.Fatalf("lock %d, want %d", got, c.lock)
			}
			asked := func() int {
				t.Helper()
				drainOutputs(out)
				if err := timeoutNow(e); err != nil {
					t.Fatal(err)
				}
				return countBlockRequests(drainOutputs(out), block)
			}
			if first, again := asked(), asked(); first == 0 || again == 0 {
				t.Fatalf("the block was asked for %d and %d times", first, again)
			}
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: block, PrePersist: true}); err != nil {
				t.Fatal(err)
			}
			if asked() == 0 {
				t.Fatal("not asked for any more before the block is durable")
			}
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: block}); err != nil {
				t.Fatal(err)
			}
			if n := asked(); n != 0 {
				t.Fatalf("asked %d times for a block that is here", n)
			}
		})
	}
}

func countBlockRequests(outs []EngineOutput, block types.Hash) (n int) {
	for _, o := range outs {
		if o.Type == OutputExecuteBlock && o.View == 0 && o.Hash == block {
			n++
		}
	}
	return n
}

// A withheld TC is in no message: not in a vote, a CommitVote, the first and a
// repeated Timeout, nor in the Timeout of a join. Each Timeout asks for the
// block. The control is the same member with the block here.
func TestWithheldTCIsInNoMessage(t *testing.T) {
	for _, held := range []bool{false, true} {
		n := newLostNet(t)
		missing := types.Hash{0x58, 7}
		tc := p1TC(t, n.setup, 9, p1VoteQC(t, n.setup, p1TestIdentity, 7, missing))
		var asked, joinAsked int
		seen := map[ConsensusMsgType][]*TimeoutCertificate{}
		collect := func() (requests int) {
			outs := drainOutputs(n.outs[1])
			for _, o := range outs {
				if o.Message == nil {
					continue
				}
				switch m := o.Message.Payload.(type) {
				case *Vote:
					seen[MsgVote] = append(seen[MsgVote], m.HighTC)
				case *CommitVote:
					seen[MsgCommitVote] = append(seen[MsgCommitVote], m.HighTC)
				case *TimeoutMessage:
					seen[MsgTimeout] = append(seen[MsgTimeout], m.HighTC)
				}
			}
			return countBlockRequests(outs, missing)
		}
		restore := func() *ConsensusEngine {
			e := n.fresh(1)
			e.RestoreState(16, GenesisQC(), GenesisQC(), 0)
			if dropped, _ := e.RestoreEntryCertificates(&tc, nil); dropped {
				t.Fatal("the TC does not verify")
			}
			e.WithholdRestoredCertificates(func(types.Hash) (types.Hash, bool) { return types.Hash{}, held })
			return e
		}
		e, a, p := restore(), n.blocks["A"], n.blocks["P"]
		_ = p1Deliver(e, MsgProposal, p1Proposal(n.setup, p1TestIdentity, 16, a, n.qc8, 2))
		e.noteProfile1HeaderView(a, 16)
		p1Event(t, e, EventBlockImported, p, types.Hash{})
		p1Executed(t, e, a, p)
		p1Event(t, e, EventBlockChecked, a, p)
		_ = p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: 16, BlockHash: a, QC: p1VoteQC(t, n.setup, p1TestIdentity, 16, a)})
		collect()

		e = restore()
		for range 2 {
			if err := timeoutNow(e); err != nil {
				t.Fatal(err)
			}
			if collect() > 0 {
				asked++
			}
		}
		e = restore()
		for i, from := range []int{2, 3} {
			if err := am38Deliver(t, e, am38Timeout(n.setup, e, ViewNumber(40+i), from, GenesisQC())); err != nil {
				t.Fatal(err)
			}
		}
		if e.roundState.HighestTimeoutView() != 40 {
			t.Fatalf("no join: Timeout(%d)", e.roundState.HighestTimeoutView())
		}
		joinAsked = collect()

		if len(seen[MsgVote]) != 1 || len(seen[MsgCommitVote]) != 1 || len(seen[MsgTimeout]) != 3 {
			t.Fatalf("held %v: %d votes, %d CommitVotes, %d Timeouts, want 1, 1 and 3", held, len(seen[MsgVote]), len(seen[MsgCommitVote]), len(seen[MsgTimeout]))
		}
		for kind, tcs := range seen {
			if slices.ContainsFunc(tcs, func(x *TimeoutCertificate) bool { return (x != nil) != held }) {
				t.Errorf("held %v: messages of type %v carry the TC: %v", held, kind, tcs)
			}
		}
		if want := !held; (asked == 2) != want || (joinAsked > 0) != want {
			t.Errorf("held %v: the block was asked for with %d of 2 Timeouts and %d times at the join", held, asked, joinAsked)
		}
	}
}

// The service finds the block of a restored certificate by the applied marker:
// a block above it is missing, one on its lineage is here, and so is a committed
// one far below. Without a marker a stored header proves nothing.
func TestRecoveryWithholdsByTheAppliedMarker(t *testing.T) {
	setup := newTestSetup(t, 4)
	const head = 400
	for _, c := range []struct {
		name     string
		of       uint64
		applied  uint64 // 0: no marker
		withheld bool
	}{
		{"far below the committed head", 100, head, false},
		{"near the committed head", 399, head, false},
		{"applied, above the committed head", head + 1, head + 1, false},
		{"above the applied head", head + 1, head, true},
		{"sibling far below", 0, head, true},
		{"no marker", 399, 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			base, _ := newTestServiceWithDB(t, setup)
			hashes, parent := map[uint64]types.Hash{}, types.Hash{}
			for i := uint64(1); i <= head+1; i++ {
				parent = recWriteHeader(t, base.db, i, parent, byte(i), i <= head)
				hashes[i] = parent
			}
			hashes[0] = recWriteHeader(t, base.db, 100, hashes[99], 0xff, false)
			if c.applied > 0 {
				recSetApplied(t, base.db, c.applied, hashes[c.applied])
			}
			tc := p1TC(t, setup, 495, p1VoteQC(t, setup, p1TestIdentity, 90, hashes[c.of]))
			committed := p1CommitQC(t, setup, p1TestIdentity, 499, hashes[head])
			recSaveState(t, base, &ConsensusState{View: 500, LockedQC: committed, LastCommittedQC: committed, EntryTC: &tc, HighestTimeoutView: 1})
			s, e, _ := e7aService(t, setup, base)
			e.EnableH2V4(p1TestIdentity)
			e.SetProfile1(setup.vs)
			if err := s.recoverState(); err != nil {
				t.Fatal(err)
			}
			if tc := e.roundState.HighestTC(); tc == nil || tc.View != 495 {
				t.Fatalf("restored TC %+v", tc)
			}
			if got := e.withheld.tcView != 0; got != c.withheld {
				t.Fatalf("withheld %v, want %v", got, c.withheld)
			}
			if got := recImported(e, hashes[c.of]); got == c.withheld {
				t.Fatalf("known as imported: %v", got)
			}
		})
	}
}
