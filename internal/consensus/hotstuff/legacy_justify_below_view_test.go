// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM36 item 5 on the legacy engine (import-gated and two-phase): a proposal
// whose justify QC is for its own view or a later one is refused before
// anything in it is used. Before the rule a replica that had not voted in v
// voted for a child C justified by QC(B, v), and a lagging replica's lock
// (and view) jumped to a QC above its view; neither happens now.
//
// Every receiver journals through a Service with a separate MDBX vote store
// (prepareVoteStore); the restart states close that store and reopen it
// under a fresh engine and service.

package hotstuff

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

var (
	ljParent  = types.Hash{0xAA, 0x00}
	ljQCBlock = types.Hash{0xC0, 0x01}
	ljChild   = types.Hash{0xC0, 0x02}
	ljSibling = types.Hash{0xC0, 0x03}
	ljHonest  = types.Hash{0xDD}
)

var ljModes = []string{"legacy", "legacy2p"}

// ljNode is validator 0 of setup behind a Service and its vote store.
type ljNode struct {
	s   *Service
	e   *ConsensusEngine
	out chan EngineOutput
}

func ljStart(t *testing.T, setup *testSetup, mode string, db kv.RwDB, dir string) *ljNode {
	t.Helper()
	s, e, out := prepareVoteStore(t, setup, db, dir, true)
	if mode == "legacy2p" {
		e.SetTwoPhaseVote(true)
	}
	if e.profile1() {
		t.Fatal("legacy engine in profile-1 mode")
	}
	return &ljNode{s: s, e: e, out: out}
}

func (n *ljNode) crash() {
	n.s.cancel()
	n.s.closeVoteStore()
}

func (n *ljNode) journal(t *testing.T) ConsensusState {
	t.Helper()
	var st *ConsensusState
	if err := n.s.voteDB.View(context.Background(), func(tx kv.Tx) error {
		var err error
		st, err = LoadConsensusState(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if st == nil {
		t.Fatal("no journal record")
	}
	return *st
}

func (n *ljNode) enter(t *testing.T, view ViewNumber) {
	t.Helper()
	n.e.mu.Lock()
	defer n.e.mu.Unlock()
	if err := n.e.advanceToView(view); err != nil {
		t.Fatalf("advanceToView(%d): %v", view, err)
	}
}

func (n *ljNode) snap(t *testing.T, v ViewNumber) pjSnap {
	t.Helper()
	j := n.journal(t)
	e := n.e
	e.mu.Lock()
	defer e.mu.Unlock()
	s := pjSnap{
		view:          e.roundState.CurrentView(),
		lockView:      e.roundState.LockedQC().View,
		lockHash:      e.roundState.LockedQC().BlockHash,
		committedView: e.roundState.LastCommittedQC().View,
		futureLen:     len(e.futureMsgBuffer),
		votedInV:      e.roundState.HasVotedInView(v),
		journalVoted:  j.LastVotedView,
		journalHash:   j.LastVotedHash,
		journalLock:   j.LockedQC.View,
		journalView:   j.View,
	}
	s.votedHash, _ = e.roundState.VotedHashInView(v)
	if tc := e.roundState.HighestTC(); tc != nil {
		s.highTCView = tc.View
	}
	if e.entryQC != nil {
		s.entryQCView = e.entryQC.View
	}
	_, s.pending = e.pendingProposals[v]
	_, s.justifyView = e.pendingJustifyViews[v]
	return s
}

// ljCase is one legacy scenario; qcOff as in pjCase (-1: well-formed control).
type ljCase struct {
	mode, state string
	qcOff       int
	variant     string
}

func (c ljCase) String() string {
	return fmt.Sprintf("%s/%s/qc%+d/%s", c.mode, c.state, c.qcOff, c.variant)
}

// ljRun plays c; for a malformed proposal it fails on any vote, journal
// write of a vote, view or recorded-proposal change (the lock is the held
// QC policy's, TestProposalJustifyViewRejectedQCPolicy). It returns the
// number of Round-1 votes for (v, block).
func ljRun(t *testing.T, c ljCase) (votes int, deliverErr error) {
	t.Helper()
	setup := newTestSetup(t, 4)
	v := pjView(c.state)
	malformed := c.qcOff >= 0
	db := memdb.NewTestDB(t)
	dir := filepath.Join(t.TempDir(), "hotstuff-votes")
	n := ljStart(t, setup, c.mode, db, dir)
	leader := int(n.e.LeaderForView(v, setup.vs))
	if leader == 0 {
		t.Fatalf("receiver 0 leads view %d", v)
	}
	qcView := ViewNumber(int64(v) + int64(c.qcOff))
	qc := p1QC(t, setup.keys, setup.vs, qcView, ljQCBlock, SigningMessage(qcView, ljQCBlock), 1, 2, 3)
	var blk, parent types.Hash
	switch c.variant {
	case "extends":
		blk, parent = ljChild, ljQCBlock
	case "self":
		blk, parent = ljQCBlock, ljParent
	case "sibling":
		blk, parent = ljSibling, ljParent
	}
	prop := &Proposal{View: v, BlockHash: blk, JustifyQC: qc, Proposer: ValidatorIndex(leader),
		Signature: setup.keys[leader].Sign(SigningMessage(v, blk)).Marshal()}

	switch c.state {
	case "inview-locked":
		n.enter(t, v)
		n.e.mu.Lock()
		n.e.roundState.UpdateLockedQC(&qc)
		err := n.e.voteJournal.JournalVote(n.e.snapshotState())
		n.e.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case "inview-fresh":
		n.enter(t, v)
	case "behind-window":
		n.enter(t, v-1)
	case "behind-jump":
	case "after-view":
		n.enter(t, v+3)
	case "restart", "restart-voted":
		n.enter(t, v)
		if c.state == "restart-voted" {
			drainOutputs(n.out)
			if err := p1Deliver(n.e, MsgProposal, &Proposal{View: v, BlockHash: ljHonest, JustifyQC: GenesisQC(),
				Proposer: ValidatorIndex(leader), Signature: setup.keys[leader].Sign(SigningMessage(v, ljHonest)).Marshal()}); err != nil {
				t.Fatalf("honest proposal: %v", err)
			}
			for _, typ := range []ConsensusEventType{EventBlockHeaderKnown, EventBlockChecked, EventBlockImported} {
				_ = n.e.ProcessEvent(ConsensusEvent{Type: typ, Hash: ljHonest, ParentHash: ljParent})
			}
			if hv := pjVotes(drainOutputs(n.out)); len(hv) != 1 || hv[0].BlockHash != ljHonest {
				t.Fatalf("restart-voted setup: votes %v", hv)
			}
		} else {
			// The view must be durable for the restart to come back in it.
			n.e.mu.Lock()
			err := n.e.voteJournal.JournalVote(n.e.snapshotState())
			n.e.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
		}
		n.crash()
		n = ljStart(t, setup, c.mode, db, dir)
		if n.e.CurrentView() != v {
			t.Fatalf("restarted in view %d, want %d", n.e.CurrentView(), v)
		}
	default:
		t.Fatalf("state %q", c.state)
	}
	if err := n.e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: ljQCBlock, ParentHash: ljParent}); err != nil {
		t.Fatal(err)
	}
	drainOutputs(n.out)

	before := n.snap(t, v)
	deliverErr = p1Deliver(n.e, MsgProposal, prop)
	check := func(step string) {
		t.Helper()
		for _, vt := range pjVotes(drainOutputs(n.out)) {
			if vt.View == v && vt.BlockHash == blk {
				votes++
			}
			if malformed {
				t.Errorf("%s: %s: Round-1 vote emitted (view %d, block %x)", c, step, vt.View, vt.BlockHash[:2])
			}
		}
		if !malformed {
			return
		}
		now := n.snap(t, v)
		if now.votedInV != before.votedInV || now.votedHash != before.votedHash ||
			now.journalVoted != before.journalVoted || now.journalHash != before.journalHash {
			t.Errorf("%s: %s: vote record changed: %+v -> %+v", c, step, before, now)
		}
		if now.pending || now.justifyView {
			t.Errorf("%s: %s: proposal recorded for view %d", c, step, v)
		}
	}
	if malformed {
		if _, ok := deliverErr.(*InvalidQCError); !ok {
			t.Errorf("%s: delivery error %v, want *InvalidQCError", c, deliverErr)
		}
		if after := n.snap(t, v); pjNoLock(after) != pjNoLock(before) {
			t.Errorf("%s: the refused proposal changed the state:\n before %+v\n after  %+v", c, before, after)
		}
	}
	check("delivery")
	if c.state == "behind-window" {
		n.enter(t, v)
		check("view advance")
	}
	for _, step := range []struct {
		name string
		typ  ConsensusEventType
	}{{"header known", EventBlockHeaderKnown}, {"checked", EventBlockChecked}, {"imported", EventBlockImported}} {
		_ = n.e.ProcessEvent(ConsensusEvent{Type: step.typ, Hash: blk, ParentHash: parent})
		check(step.name)
	}
	if err := n.e.OnCaughtUp(); err != nil {
		t.Fatalf("OnCaughtUp: %v", err)
	}
	check("OnCaughtUp")
	if malformed {
		want := before.view
		if c.state == "behind-window" {
			want = v
		}
		if got := n.e.CurrentView(); got != want {
			t.Errorf("%s: view %d, want %d", c, got, want)
		}
	}
	return votes, deliverErr
}

func ljTable(t *testing.T, mode string) {
	t.Helper()
	n := 0
	for _, state := range pjStates {
		for _, off := range []int{0, 2} {
			for _, variant := range []string{"extends", "self", "sibling"} {
				c := ljCase{mode: mode, state: state, qcOff: off, variant: variant}
				n++
				t.Run(c.String(), func(t *testing.T) {
					if votes, _ := ljRun(t, c); votes != 0 {
						t.Fatalf("%d votes", votes)
					}
				})
			}
		}
	}
	t.Logf("%d malformed %s scenarios", n, mode)
}

// Legacy import-gated: every malformed scenario refused (before the rule the
// extends variant was voted in inview-locked, inview-fresh, behind-window
// and restart, for QC view v and v+2).
func TestLegacyProposalJustifyBelowViewRefused(t *testing.T) { ljTable(t, "legacy") }

// Legacy two-phase: the same.
func TestLegacy2PProposalJustifyBelowViewRefused(t *testing.T) { ljTable(t, "legacy2p") }

// The control: the same harness votes on a well-formed proposal (justify
// QC v-1) in each mode, except after a vote in v and after leaving v.
func TestLegacyProposalJustifyBelowViewControlVotes(t *testing.T) {
	for _, mode := range ljModes {
		for _, state := range pjStates {
			c := ljCase{mode: mode, state: state, qcOff: -1, variant: "extends"}
			t.Run(c.String(), func(t *testing.T) {
				votes, err := ljRun(t, c)
				want := 1
				if state == "restart-voted" || state == "after-view" {
					want = 0
				}
				if votes != want {
					t.Fatalf("%d votes for the well-formed proposal, want %d (delivery err %v)", votes, want, err)
				}
			})
		}
	}
}

// ljDrive feeds the header/check/import events of blk and returns the
// Round-1 votes the engine emitted.
func ljDrive(e *ConsensusEngine, ch chan EngineOutput, blk, parent types.Hash) []*Vote {
	for _, typ := range []ConsensusEventType{EventBlockHeaderKnown, EventBlockChecked, EventBlockImported} {
		_ = e.ProcessEvent(ConsensusEvent{Type: typ, Hash: blk, ParentHash: parent})
	}
	return pjVotes(drainOutputs(ch))
}

func ljVoted(votes []*Vote, v ViewNumber, blk types.Hash) bool {
	for _, vt := range votes {
		if vt.View == v && vt.BlockHash == blk {
			return true
		}
	}
	return false
}

// The same-view child attack, n=4 f=1, Byzantine leader L of view v: B is
// certified at v by L and two honest nodes; L then proposes C, a child of
// B, "for view v" justified by QC(B, v). Before the rule the honest node
// that had not voted in v (h3), and a restarted h1 whose journal was lost,
// voted for C. Now no honest node votes C and no view moves; B's ordinary
// PrepareQC still gets B its CommitVotes in two-phase mode.
func TestLegacyProposalJustifySameViewChildRefused(t *testing.T) {
	var (
		zlB = types.Hash{0xAA, 0x0B}
		zlC = types.Hash{0xAA, 0x0C}
	)
	for _, mode := range ljModes {
		t.Run(mode, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			const v ViewNumber = 5
			probe, _ := newTestEngine(t, setup, 0)
			L := int(probe.LeaderForView(v, setup.vs))
			var honest []int
			for i := 0; i < 4; i++ {
				if i != L {
					honest = append(honest, i)
				}
			}
			h1, h2, h3 := honest[0], honest[1], honest[2]
			mk := func(idx int) (*ConsensusEngine, chan EngineOutput, *pjRecorder) {
				e, ch := newTestEngine(t, setup, idx)
				if mode == "legacy2p" {
					e.SetTwoPhaseVote(true)
				}
				j := &pjRecorder{}
				e.SetVoteJournal(j)
				e.mu.Lock()
				if err := e.advanceToView(v); err != nil {
					t.Fatal(err)
				}
				e.mu.Unlock()
				_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: ljParent, ParentHash: types.Hash{0x01}})
				drainOutputs(ch)
				return e, ch, j
			}
			eng := map[int]*ConsensusEngine{}
			chs := map[int]chan EngineOutput{}
			js := map[int]*pjRecorder{}
			for _, i := range honest {
				eng[i], chs[i], js[i] = mk(i)
			}

			// Step 1: B to h1 and h2, who vote for it.
			propB := &Proposal{View: v, BlockHash: zlB, JustifyQC: GenesisQC(), Proposer: ValidatorIndex(L),
				Signature: setup.keys[L].Sign(SigningMessage(v, zlB)).Marshal()}
			bVoters := []int{L}
			for _, i := range []int{h1, h2} {
				if err := p1Deliver(eng[i], MsgProposal, propB); err != nil {
					t.Fatalf("proposal B to %d: %v", i, err)
				}
				if ljVoted(ljDrive(eng[i], chs[i], zlB, ljParent), v, zlB) {
					bVoters = append(bVoters, i)
				}
			}
			if len(bVoters) < setup.vs.QuorumSize() {
				t.Fatalf("B not certified: voters %v", bVoters)
			}
			qcB := p1QC(t, setup.keys, setup.vs, v, zlB, SigningMessage(v, zlB), bVoters...)

			// Step 2: C for the same view v, justified by QC(B, v).
			propC := &Proposal{View: v, BlockHash: zlC, JustifyQC: qcB, Proposer: ValidatorIndex(L),
				Signature: setup.keys[L].Sign(SigningMessage(v, zlC)).Marshal()}
			for _, i := range []int{h1, h2, h3} {
				if i == h3 {
					_ = eng[i].ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: zlB, ParentHash: ljParent})
					drainOutputs(chs[i])
				}
				eng[i].mu.Lock()
				viewBefore := eng[i].roundState.CurrentView()
				eng[i].mu.Unlock()
				journalled := len(js[i].states)
				err := p1Deliver(eng[i], MsgProposal, propC)
				if _, ok := err.(*InvalidQCError); !ok {
					t.Errorf("node %d: proposal C err %v, want *InvalidQCError", i, err)
				}
				if ljVoted(ljDrive(eng[i], chs[i], zlC, zlB), v, zlC) {
					t.Errorf("node %d voted for C at view %d", i, v)
				}
				eng[i].mu.Lock()
				cur := eng[i].roundState.CurrentView()
				eng[i].mu.Unlock()
				if cur != viewBefore {
					t.Errorf("node %d: view %d -> %d", i, viewBefore, cur)
				}
				for _, st := range js[i].states[journalled:] {
					if st.LastVotedHash == zlC {
						t.Errorf("node %d journalled a vote for C", i)
					}
				}
			}
			// A restarted h1, journal kept or lost.
			for _, lost := range []bool{false, true} {
				e, ch := newTestEngine(t, setup, h1)
				if mode == "legacy2p" {
					e.SetTwoPhaseVote(true)
				}
				e.SetVoteJournal(&pjRecorder{})
				e.RestoreState(v, GenesisQC(), GenesisQC(), 0)
				if !lost {
					e.RestoreVoteCommitments(v, zlB, 0, types.Hash{})
				}
				_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: zlB, ParentHash: ljParent})
				drainOutputs(ch)
				_ = p1Deliver(e, MsgProposal, propC)
				if ljVoted(ljDrive(e, ch, zlC, zlB), v, zlC) {
					t.Errorf("restarted node %d (journal lost %v) voted for C", h1, lost)
				}
			}

			// Step 3: B's own PrepareQC is unaffected by the refused C.
			pqc := &PrepareQCMsg{View: v, BlockHash: zlB, QC: qcB}
			for _, i := range honest {
				if err := p1Deliver(eng[i], MsgPrepareQC, pqc); err != nil {
					t.Logf("node %d PrepareQC(B): %v", i, err)
				}
				_ = eng[i].ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: zlB, ParentHash: ljParent})
				drainOutputs(chs[i])
				if lock := eng[i].LockedQC().View; lock != v {
					t.Errorf("node %d: PrepareQC(B, %d) did not lock (lock %d)", i, v, lock)
				}
			}
		})
	}
}

// The higher-justify attack: a view-v proposal justified by a valid QC(D,
// v+2). Before the rule a node still in v voted and every receiver's lock
// jumped to v+2 (a node below it also its view). Now none votes and the
// view stays; the lock is the held QC policy's.
func TestLegacyProposalJustifyHigherRefused(t *testing.T) {
	zlD := types.Hash{0xAA, 0x0D}
	for _, mode := range ljModes {
		t.Run(mode, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			const v ViewNumber = 5
			probe, _ := newTestEngine(t, setup, 0)
			L := int(probe.LeaderForView(v, setup.vs))
			qcD := p1QC(t, setup.keys, setup.vs, v+2, zlD, SigningMessage(v+2, zlD), 0, 1, 2)
			prop := &Proposal{View: v, BlockHash: ljChild, JustifyQC: qcD, Proposer: ValidatorIndex(L),
				Signature: setup.keys[L].Sign(SigningMessage(v, ljChild)).Marshal()}
			for _, at := range []ViewNumber{v, v + 2, v + 3} {
				e, ch := newTestEngine(t, setup, (L+1)%4)
				if mode == "legacy2p" {
					e.SetTwoPhaseVote(true)
				}
				j := &pjRecorder{}
				e.SetVoteJournal(j)
				e.mu.Lock()
				_ = e.advanceToView(at)
				e.mu.Unlock()
				_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: zlD, ParentHash: ljParent})
				drainOutputs(ch)
				err := p1Deliver(e, MsgProposal, prop)
				if _, ok := err.(*InvalidQCError); !ok {
					t.Errorf("at %d: err %v, want *InvalidQCError", at, err)
				}
				if ljVoted(ljDrive(e, ch, ljChild, zlD), v, ljChild) {
					t.Errorf("node at view %d voted for the view-%d proposal", at, v)
				}
				if cur := e.CurrentView(); cur != at {
					t.Errorf("node at view %d: view -> %d", at, cur)
				}
				for _, st := range j.states {
					if st.LastVotedHash == ljChild {
						t.Errorf("node at view %d journalled a vote for the proposal", at)
					}
				}
			}
		})
	}
}

// pjRecorder records every journal write.
type pjRecorder struct{ states []ConsensusState }

func (j *pjRecorder) JournalVote(st *ConsensusState) error {
	j.states = append(j.states, *st)
	return nil
}
