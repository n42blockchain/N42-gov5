// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM36 item 5 on profile 1: a proposal's justify QC view is below the
// proposal's view. A proposal for view v from v's leader, correctly signed,
// whose justify is a VALID QC for view v or later, is refused before
// anything in it is used: no vote on any vote path, no vote journalled, the
// view and the recorded proposal left exactly as they were (its QC is not
// used for a view jump, the proposal is not buffered for a later view).
// What its QC does to the lock is the held policy, asserted only by
// TestProposalJustifyViewRejectedQCPolicy.
//
// The receiver is built as node start builds it (InitEngineFromConfig,
// EnableH2V4, NewService, ConfigureVoteStore with a separate MDBX vote
// store, recoverState, seedVoteStore, SetVoteJournal); the header view the
// AM38 item 6 range check reads comes from the real VoteGateHeaderCheck over
// sealed profile-1 headers, and the restart states close the vote store and
// reopen it under a fresh engine and service.

package hotstuff

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// pjNode is one profile-1 validator behind its Service and vote store.
type pjNode struct {
	h   *HotStuff
	e   *ConsensusEngine
	s   *Service
	out chan EngineOutput
}

func pjIdentity(f *p1Fixture) H2V4ChainIdentity {
	return H2V4ChainIdentity{ChainID: 1144, GenesisHash: f.genesis.Hash()}
}

// pjStart starts validator idx of f over db and the vote store at dir,
// in Service.Start's order (vote store, recovery, seed, journal). Not run:
// the profile-1 view timer, the libp2p handlers and the event loops.
func pjStart(t *testing.T, f *p1Fixture, db kv.RwDB, dir string, idx int) *pjNode {
	t.Helper()
	h := New(f.cfg.HotStuff, f.cfg)
	h.Authorize(f.addrs[idx], f.sks[idx])
	if err := h.InitEngineFromConfig(); err != nil {
		t.Fatalf("InitEngineFromConfig: %v", err)
	}
	t.Cleanup(h.cancel)
	id := pjIdentity(f)
	if err := h.EnableH2V4(id); err != nil {
		t.Fatal(err)
	}
	s := NewService(h, nil, db, "/n42/test/hotstuff_consensus", "/n42/test/hotstuff_rpc")
	s.SetH2V4Identity(id)
	if err := s.ConfigureVoteStore(dir, id.GenesisHash, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOperatorVoteFloor(0); err != nil { // fresh test keys never signed
		t.Fatal(err)
	}
	if err := s.openVoteStore(); err != nil {
		t.Fatal(err)
	}
	if err := s.recoverState(); err != nil {
		t.Fatalf("recoverState: %v", err)
	}
	if err := s.seedVoteStore(); err != nil {
		t.Fatal(err)
	}
	e := h.Engine()
	e.SetVoteJournal(s)
	t.Cleanup(func() { s.cancel(); s.closeVoteStore() })
	if !e.profile1() {
		t.Fatal("engine not in profile-1 mode")
	}
	return &pjNode{h: h, e: e, s: s, out: h.outputCh}
}

// crash stops the node with nothing written beyond what is already durable:
// the service context is cancelled and the vote store closed.
func (n *pjNode) crash() {
	n.s.cancel()
	n.s.closeVoteStore()
}

// journal reads the durable consensus record from the vote store.
func (n *pjNode) journal(t *testing.T) ConsensusState {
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

func (n *pjNode) enter(t *testing.T, view ViewNumber) {
	t.Helper()
	n.e.mu.Lock()
	defer n.e.mu.Unlock()
	if err := n.e.advanceToView(view); err != nil {
		t.Fatalf("advanceToView(%d): %v", view, err)
	}
}

func (n *pjNode) event(t *testing.T, ev ConsensusEvent) {
	t.Helper()
	if err := n.e.ProcessEvent(ev); err != nil {
		t.Fatalf("event %d %x: %v", ev.Type, ev.Hash[:4], err)
	}
}

// executed is the executed hook's early notice, then the durable import.
func (n *pjNode) executed(t *testing.T, hash, parent types.Hash) {
	t.Helper()
	n.event(t, ConsensusEvent{Type: EventBlockImported, Hash: hash, ParentHash: parent, PrePersist: true, Executed: true})
	n.event(t, ConsensusEvent{Type: EventBlockImported, Hash: hash, ParentHash: parent})
}

// headerChecked runs the real vote-time header check on hdr (which records
// its header view, AM38 item 6), then reports the block checked.
func (n *pjNode) headerChecked(t *testing.T, f *p1Fixture, hdr *block.Header) {
	t.Helper()
	if err := n.h.VoteGateHeaderCheck(f.chain, hdr, time.Unix(int64(hdr.Time), 0)); err != nil {
		t.Fatalf("VoteGateHeaderCheck: %v", err)
	}
	want, err := ExtractViewFromExtra(hdr.Extra)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := n.e.profile1HeaderView(hdr.Hash()); !ok || got != want {
		t.Fatalf("header view recorded %d (%v), want %d", got, ok, want)
	}
	n.event(t, ConsensusEvent{Type: EventBlockChecked, Hash: hdr.Hash(), ParentHash: hdr.ParentHash})
}

// pjVotes returns the Round-1 votes among outs.
func pjVotes(outs []EngineOutput) []*Vote {
	var votes []*Vote
	for _, o := range outs {
		if o.Message != nil && o.Message.Type == MsgVote {
			if v, ok := o.Message.Payload.(*Vote); ok {
				votes = append(votes, v)
			}
		}
	}
	return votes
}

// pjSnap is the consensus state a refused proposal must not touch.
type pjSnap struct {
	view          ViewNumber
	lockView      ViewNumber
	lockHash      types.Hash
	committedView ViewNumber
	highTCView    ViewNumber
	entryQCView   ViewNumber
	pending       bool
	justifyView   bool
	futureLen     int
	votedInV      bool
	votedHash     types.Hash
	journalVoted  ViewNumber
	journalHash   types.Hash
	journalLock   ViewNumber
	journalView   ViewNumber
}

// pjNoLock drops the lock fields: what a refused proposal's justify QC
// does to the lock is the held policy (adoptRejectedProposalQC), asserted
// only by TestProposalJustifyViewRejectedQCPolicy.
func pjNoLock(s pjSnap) pjSnap {
	s.lockView, s.lockHash, s.journalLock = 0, types.Hash{}, 0
	return s
}

func (n *pjNode) snap(t *testing.T, v ViewNumber) pjSnap {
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

// pjCase is one scenario. qcOff is the justify QC view minus v (0 or 2 for a
// malformed proposal; -1 for the well-formed control). hv is the header
// view of the voted block (the QC block's own view for "self").
type pjCase struct {
	state   string
	qcOff   int
	variant string
	hv      ViewNumber
}

func (c pjCase) String() string {
	return fmt.Sprintf("%s/qc%+d/%s/hv%d", c.state, c.qcOff, c.variant, c.hv)
}

var pjStates = []string{
	"inview-locked", // in v, lock already = the QC
	"inview-fresh",  // in v, the QC never seen
	"behind-window", // in v-1: the proposal would be buffered, then v is entered
	"behind-jump",   // in 1, v beyond the future window: a QC view jump
	"after-view",    // in v+3: the late proposal's certificates would be adopted
	"restart",       // entered v, crashed, restarted from the vote store
	"restart-voted", // voted in v, crashed, restarted from the vote store
}

func pjView(state string) ViewNumber {
	if state == "behind-jump" {
		return 1 + FutureViewWindow + 10
	}
	return 5
}

// pjCases lists every malformed scenario: QC view v and v+2, the block
// extending the QC block, the QC block itself, and a sibling of it, each
// at the honest header view v and at views around it.
func pjCases() []pjCase {
	var cs []pjCase
	for _, state := range pjStates {
		v := pjView(state)
		for _, off := range []int{0, 2} {
			qcView := v + ViewNumber(off)
			for _, variant := range []string{"extends", "self", "sibling"} {
				hvs := []ViewNumber{v - 1, v, v + 1, qcView + 1}
				if variant == "self" {
					hvs = []ViewNumber{qcView}
				}
				seen := map[ViewNumber]bool{}
				for _, hv := range hvs {
					if seen[hv] {
						continue
					}
					seen[hv] = true
					cs = append(cs, pjCase{state: state, qcOff: off, variant: variant, hv: hv})
				}
			}
		}
	}
	return cs
}

// pjResult is what a scenario observed.
type pjResult struct {
	deliverErr error
	votes      int // Round-1 votes for (v, block) over all vote paths
	before     pjSnap
	after      pjSnap
}

// pjRun plays c on a fresh node. For a malformed proposal it fails the test
// on any vote, journal change or state change the proposal caused; for the
// control it only reports what happened.
func pjRun(t *testing.T, c pjCase) pjResult {
	t.Helper()
	f := newP1Fixture(t)
	id := pjIdentity(f)
	v := pjView(c.state)
	malformed := c.qcOff >= 0
	leader := f.leader(v)
	recv := 0
	if recv == leader {
		recv = 1
	}
	var signers []int
	for i := range f.sks {
		if i != recv {
			signers = append(signers, i)
		}
	}

	db := memdb.NewTestDB(t)
	dir := filepath.Join(t.TempDir(), "hotstuff-votes")
	n := pjStart(t, f, db, dir, recv)
	if got := int(n.e.LeaderForView(v, n.e.validatorSet())); got != leader {
		t.Fatalf("engine leader of view %d is %d, fixture %d", v, got, leader)
	}

	qcView := ViewNumber(int64(v) + int64(c.qcOff))
	qcBlock := f.seal(f.child(f.genesis, qcView, nil))
	f.chain.headers[1] = qcBlock
	qc := *f.commitQC(qcView, qcBlock.Hash(), signers, false)

	var hdr *block.Header
	switch c.variant {
	case "extends":
		hdr = f.seal(f.child(qcBlock, c.hv, nil))
	case "self":
		hdr = qcBlock
	case "sibling":
		hdr = f.seal(f.child(f.genesis, c.hv, nil))
	default:
		t.Fatalf("variant %q", c.variant)
	}
	blk, parent := hdr.Hash(), hdr.ParentHash
	prop := &Proposal{
		View: v, BlockHash: blk, JustifyQC: qc, Proposer: ValidatorIndex(leader),
		Signature: f.sks[leader].Sign(H2V4ProposalSigningMessage(id, v, blk, types.Hash{})).Marshal(),
	}

	var honest types.Hash // restart-voted: the block voted for before the crash
	switch c.state {
	case "inview-locked":
		n.enter(t, v)
		n.e.mu.Lock()
		n.e.roundState.UpdateLockedQC(&qc)
		n.e.mu.Unlock()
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
			d := f.seal(f.child(f.genesis, v, nil))
			honest = d.Hash()
			drainOutputs(n.out)
			if err := p1Deliver(n.e, MsgProposal, &Proposal{
				View: v, BlockHash: honest, JustifyQC: GenesisQC(), Proposer: ValidatorIndex(leader),
				Signature: f.sks[leader].Sign(H2V4ProposalSigningMessage(id, v, honest, types.Hash{})).Marshal(),
			}); err != nil {
				t.Fatalf("honest proposal: %v", err)
			}
			n.event(t, ConsensusEvent{Type: EventBlockHeaderKnown, Hash: honest, ParentHash: d.ParentHash})
			n.headerChecked(t, f, d)
			n.executed(t, honest, d.ParentHash)
			votes := pjVotes(drainOutputs(n.out))
			if len(votes) != 1 || votes[0].View != v || votes[0].BlockHash != honest {
				t.Fatalf("restart-voted setup: votes %v, want one for the honest block in %d", votes, v)
			}
		}
		n.crash()
		n = pjStart(t, f, db, dir, recv)
		if n.e.CurrentView() != v {
			t.Fatalf("restarted in view %d, want %d", n.e.CurrentView(), v)
		}
		if voted := n.e.roundState.HasVotedInView(v); voted != (c.state == "restart-voted") {
			t.Fatalf("restart: HasVotedInView(%d) = %v", v, voted)
		}
	default:
		t.Fatalf("state %q", c.state)
	}
	// The QC block is imported and executed before the proposal arrives.
	n.executed(t, qcBlock.Hash(), f.genesis.Hash())
	if c.state == "inview-locked" {
		// The lock held before the proposal is durable as any later
		// journal write would make it (its block is now durably imported).
		n.e.mu.Lock()
		err := n.e.voteJournal.JournalVote(n.e.snapshotState())
		n.e.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if j := n.journal(t); j.LockedQC.View != qcView {
			t.Fatalf("inview-locked: journalled lock %d, want %d", j.LockedQC.View, qcView)
		}
	}
	drainOutputs(n.out)

	res := pjResult{before: n.snap(t, v)}
	res.deliverErr = p1Deliver(n.e, MsgProposal, prop)
	// noVote checks one step of a malformed scenario: no Round-1 vote, the
	// journal and the vote record unchanged, no proposal recorded. The lock
	// is the held QC policy's (TestProposalJustifyViewRejectedQCPolicy).
	noVote := func(step string, outs []EngineOutput) {
		t.Helper()
		for _, vt := range pjVotes(outs) {
			if vt.View == v && vt.BlockHash == blk {
				res.votes++
			}
			if malformed {
				t.Errorf("%s: %s: Round-1 vote emitted (view %d, block %x)", c, step, vt.View, vt.BlockHash[:4])
			}
		}
		if !malformed {
			return
		}
		now := n.snap(t, v)
		if now.votedInV != res.before.votedInV || now.votedHash != res.before.votedHash {
			t.Errorf("%s: %s: vote record in %d changed: %v %x -> %v %x", c, step, v,
				res.before.votedInV, res.before.votedHash[:4], now.votedInV, now.votedHash[:4])
		}
		if now.journalVoted != res.before.journalVoted || now.journalHash != res.before.journalHash {
			t.Errorf("%s: %s: journal LastVotedView %d %x -> %d %x", c, step,
				res.before.journalVoted, res.before.journalHash[:4], now.journalVoted, now.journalHash[:4])
		}
		if now.pending || now.justifyView {
			t.Errorf("%s: %s: proposal recorded for view %d", c, step, v)
		}
	}

	if malformed {
		// Nothing at all moved on the delivery itself.
		if _, ok := res.deliverErr.(*InvalidQCError); !ok {
			t.Errorf("%s: delivery error %v, want *InvalidQCError", c, res.deliverErr)
		}
		if after := n.snap(t, v); pjNoLock(after) != pjNoLock(res.before) {
			t.Errorf("%s: the refused proposal changed the state:\n before %+v\n after  %+v", c, res.before, after)
		}
	}
	noVote("delivery", drainOutputs(n.out))

	if c.state == "behind-window" {
		// v is reached some other way (the TC path calls advanceToView);
		// a buffered proposal would be replayed here.
		n.enter(t, v)
		noVote("view advance", drainOutputs(n.out))
	}

	n.event(t, ConsensusEvent{Type: EventBlockHeaderKnown, Hash: blk, ParentHash: parent})
	noVote("header known", drainOutputs(n.out))
	n.headerChecked(t, f, hdr)
	noVote("checked", drainOutputs(n.out))
	n.executed(t, blk, parent)
	noVote("executed + durable import", drainOutputs(n.out))
	if err := n.e.OnCaughtUp(); err != nil {
		t.Fatalf("OnCaughtUp: %v", err)
	}
	noVote("OnCaughtUp", drainOutputs(n.out))

	res.after = n.snap(t, v)
	if malformed {
		wantView := res.before.view
		if c.state == "behind-window" {
			wantView = v
		}
		if res.after.view != wantView {
			t.Errorf("%s: view %d after the scenario, want %d", c, res.after.view, wantView)
		}
		if c.state == "restart-voted" && (res.after.journalHash != honest || res.after.votedHash != honest) {
			t.Errorf("%s: pre-crash vote for %x lost", c, honest[:4])
		}
	}
	return res
}

// Every malformed scenario: refused on delivery, no vote on any vote path,
// journal, vote record, view and recorded proposal unchanged.
func TestProfile1ProposalJustifyBelowViewRefused(t *testing.T) {
	cases := pjCases()
	for _, c := range cases {
		t.Run(c.String(), func(t *testing.T) {
			res := pjRun(t, c)
			if res.votes != 0 {
				t.Fatalf("%d votes", res.votes)
			}
		})
	}
	t.Logf("%d malformed scenarios", len(cases))
}

// The control: the same receivers, vote paths and harness vote on a
// well-formed proposal (justify QC v-1, header view v), so the refusals
// above are the rule's and not the harness's. A node that voted in v before
// its crash, and one that has left v, do not vote.
func TestProfile1ProposalJustifyBelowViewControlVotes(t *testing.T) {
	for _, state := range pjStates {
		c := pjCase{state: state, qcOff: -1, variant: "extends", hv: pjView(state)}
		t.Run(c.String(), func(t *testing.T) {
			res := pjRun(t, c)
			want := 1
			if state == "restart-voted" || state == "after-view" {
				want = 0
			}
			if res.votes != want {
				t.Fatalf("%d votes for the well-formed proposal, want %d (delivery err %v)", res.votes, want, res.deliverErr)
			}
		})
	}
}
