// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM42 item 1, the restarted leader of its start view on profile 1: a
// leader bound to a block in the view re-proposes it when it may, and
// otherwise announces the view with a Timeout at once.

package hotstuff

import (
	"bytes"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

const reproposeView ViewNumber = 5

// reproposeProposals returns the Proposals in outs.
func reproposeProposals(outs []EngineOutput) []*Proposal {
	var ps []*Proposal
	for _, o := range outs {
		if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgProposal {
			ps = append(ps, o.Message.Payload.(*Proposal))
		}
	}
	return ps
}

// The leader proposed h in v, then restarted in v with the proposal
// journalled: it re-proposes h (same signature), and sends no Timeout.
func TestRestartLeaderReproposesOwnProposal(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := reproposeView
	h := types.Hash{0xA1}

	pre, preOut := p1LeaderAt(t, setup, v, 1)
	p1NoteOwnSeal(pre, h, v)
	if err := pre.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h}); err != nil {
		t.Fatal(err)
	}
	before := reproposeProposals(drainOutputs(preOut))
	if len(before) != 1 || before[0].BlockHash != h {
		t.Fatalf("pre-restart proposal: %+v", before)
	}

	// Restart: same key, the journal restores the proposal's commitment;
	// the in-memory header view is gone.
	e, out := p1LeaderAt(t, setup, v, 1)
	e.RestoreVoteCommitments(v, h, 0, types.Hash{})
	if _, known := e.profile1HeaderView(h); known {
		t.Fatal("test premise: the header view must not survive the restart")
	}
	if got, ok := e.StartViewBinding(v); !ok || got != h {
		t.Fatalf("StartViewBinding = %x, %v; want %x", got[:2], ok, h[:2])
	}
	sent, repropose, err := e.AnnounceStartViewWith(v, &StartViewBlock{Hash: h, ParentHash: p1OwnParent(e), HeaderView: v})
	if err != nil || sent || !repropose {
		t.Fatalf("AnnounceStartViewWith = %v, %v, %v; want a re-proposal", sent, repropose, err)
	}
	// The service hands the re-pushed block to the propose path.
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h}); err != nil {
		t.Fatal(err)
	}
	outs := drainOutputs(out)
	if n := countOutputs(outs, OutputBroadcast, MsgTimeout); n != 0 {
		t.Fatalf("%d Timeouts from a re-proposing leader", n)
	}
	after := reproposeProposals(outs)
	if len(after) != 1 || after[0].View != v || after[0].BlockHash != h {
		t.Fatalf("re-proposal: %+v", after)
	}
	if !bytes.Equal(after[0].Signature, before[0].Signature) {
		t.Fatal("the re-sent proposal is signed differently from the pre-restart one")
	}
	if voted, _ := e.roundState.VotedHashInView(v); voted != h {
		t.Fatalf("Round-1 commitment moved to %x", voted[:2])
	}
}

// Bound to h in v (a seal reservation, or a journalled proposal) but h is
// not held: Timeout(v) at once, and no block is proposed in v afterwards.
func TestRestartLeaderBoundBlockNotHeldTimesOut(t *testing.T) {
	for _, tc := range []struct {
		name string
		bind func(e *ConsensusEngine, h types.Hash)
	}{
		{"reserved", func(e *ConsensusEngine, h types.Hash) { e.RestoreSealReservation(reproposeView, h) }},
		{"proposed", func(e *ConsensusEngine, h types.Hash) { e.RestoreVoteCommitments(reproposeView, h, 0, types.Hash{}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			v := reproposeView
			h, fresh := types.Hash{0xA2}, types.Hash{0xA3}
			e, out := p1LeaderAt(t, setup, v, 1)
			tc.bind(e, h)
			sent, repropose, err := e.AnnounceStartViewWith(v, nil)
			if err != nil || !sent || repropose {
				t.Fatalf("AnnounceStartViewWith = %v, %v, %v; want a Timeout", sent, repropose, err)
			}
			// The view is announced once.
			if sent, _, _ := e.AnnounceStartViewWith(v, &StartViewBlock{Hash: h, ParentHash: p1OwnParent(e), HeaderView: v}); sent {
				t.Fatal("announced the view twice")
			}
			p1NoteOwnSeal(e, h, v)
			p1NoteOwnSeal(e, fresh, v)
			for _, b := range []types.Hash{h, fresh} {
				if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: b}); err != nil {
					t.Fatal(err)
				}
			}
			outs := drainOutputs(out)
			if n := countOutputs(outs, OutputBroadcast, MsgTimeout); n != 1 {
				t.Fatalf("%d Timeouts, want 1", n)
			}
			if ps := reproposeProposals(outs); len(ps) != 0 {
				t.Fatalf("proposed after announcing the view with a Timeout: %+v", ps)
			}
			if !e.roundState.TimedOutInView(v) {
				t.Fatal("Timeout not recorded")
			}
		})
	}
}

// The held block does not match the binding: Timeout, no re-proposal.
func TestRestartLeaderHeldOtherBlockTimesOut(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := reproposeView
	e, out := p1LeaderAt(t, setup, v, 1)
	e.RestoreSealReservation(v, types.Hash{0xA4})
	sent, repropose, err := e.AnnounceStartViewWith(v, &StartViewBlock{Hash: types.Hash{0xA5}, HeaderView: v})
	if err != nil || !sent || repropose {
		t.Fatalf("AnnounceStartViewWith = %v, %v, %v; want a Timeout", sent, repropose, err)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 1 {
		t.Fatalf("%d Timeouts, want 1", n)
	}
}

// The lock moved to or past the header view (the QC on h itself formed
// before the restart, or another QC at the header view): Timeout, not the
// re-proposal. So does a block that does not extend the lock's block.
func TestRestartLeaderLockPastHeaderViewTimesOut(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := reproposeView
	h, parent := types.Hash{0xA6}, types.Hash{0xA7}
	for _, tc := range []struct {
		name   string
		lock   QuorumCertificate
		parent types.Hash
	}{
		{"QC on h", p1VoteQC(t, setup, p1TestIdentity, v, h), parent},
		{"QC at the header view", p1VoteQC(t, setup, p1TestIdentity, v, parent), parent},
		{"other parent", p1VoteQC(t, setup, p1TestIdentity, v-1, parent), types.Hash{0xA8}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, out := p1LeaderAt(t, setup, v, 1)
			e.RestoreState(v, tc.lock, GenesisQC(), 0)
			e.RestoreVoteCommitments(v, h, 0, types.Hash{})
			drainOutputs(out)
			held := &StartViewBlock{Hash: h, ParentHash: tc.parent, HeaderView: v}
			sent, repropose, err := e.AnnounceStartViewWith(v, held)
			if err != nil || !sent || repropose {
				t.Fatalf("AnnounceStartViewWith = %v, %v, %v; want a Timeout", sent, repropose, err)
			}
			outs := drainOutputs(out)
			if n := countOutputs(outs, OutputBroadcast, MsgTimeout); n != 1 {
				t.Fatalf("%d Timeouts, want 1", n)
			}
			if ps := reproposeProposals(outs); len(ps) != 0 {
				t.Fatalf("proposed: %+v", ps)
			}
		})
	}
}

// A block sealed in an earlier view of the same tenure is re-proposed while
// the lock is below its header view, and not once the lock reaches it.
func TestRestartLeaderReproposesEarlierTenureView(t *testing.T) {
	setup := newTestSetup(t, 4)
	const tenure uint64 = 4
	const v ViewNumber = 7 // views 4-7 share a leader
	h, parent := types.Hash{0xA9}, types.Hash{0xAA}
	for _, tc := range []struct {
		lockView  ViewNumber
		repropose bool
	}{{4, true}, {5, false}} {
		e, out := p1LeaderAt(t, setup, v, tenure)
		e.RestoreState(v, p1VoteQC(t, setup, p1TestIdentity, tc.lockView, parent), GenesisQC(), 0)
		e.RestoreSealReservation(v, h)
		drainOutputs(out)
		sent, repropose, err := e.AnnounceStartViewWith(v, &StartViewBlock{Hash: h, ParentHash: parent, HeaderView: 5})
		if err != nil || repropose != tc.repropose || sent == tc.repropose {
			t.Fatalf("lock view %d: %v, %v, %v; want re-proposal %v", tc.lockView, sent, repropose, err, tc.repropose)
		}
	}
}

// A restarted leader bound to nothing in v proposes as before: no Timeout,
// no re-proposal, and its fresh block is proposed.
func TestRestartLeaderNotBoundProposesNormally(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := reproposeView
	e, out := p1LeaderAt(t, setup, v, 1)
	e.RestoreVoteCommitments(v-1, types.Hash{0xB1}, 0, types.Hash{}) // an earlier view
	e.RestoreSealReservation(v-1, types.Hash{0xB1})
	if _, ok := e.StartViewBinding(v); ok {
		t.Fatal("bound in a view it never committed to")
	}
	sent, repropose, err := e.AnnounceStartViewWith(v, nil)
	if err != nil || sent || repropose {
		t.Fatalf("AnnounceStartViewWith = %v, %v, %v; want nothing", sent, repropose, err)
	}
	fresh := types.Hash{0xB2}
	p1NoteOwnSeal(e, fresh, v)
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: fresh}); err != nil {
		t.Fatal(err)
	}
	outs := drainOutputs(out)
	if n := countOutputs(outs, OutputBroadcast, MsgTimeout); n != 0 {
		t.Fatalf("%d Timeouts", n)
	}
	if ps := reproposeProposals(outs); len(ps) != 1 || ps[0].BlockHash != fresh {
		t.Fatalf("fresh block not proposed: %+v", ps)
	}
}

// heldProducer is a block producer that holds blocks and records re-pushes.
type heldProducer struct {
	blocks   map[types.Hash]block.IBlock
	repushed []types.Hash
}

func (p *heldProducer) TriggerBlockProduction(types.Hash)  {}
func (p *heldProducer) CommitToCanonical(types.Hash) error { return nil }
func (p *heldProducer) HeldBlock(h types.Hash) block.IBlock {
	if b, ok := p.blocks[h]; ok {
		return b
	}
	return nil
}
func (p *heldProducer) RepushBlock(b block.IBlock) error {
	p.repushed = append(p.repushed, b.Hash())
	return nil
}

// Service wiring: a leader whose push gate reserved a real sealed block for
// v restarts in v; the service reads the block through the producer,
// re-pushes it and the engine proposes it. Without the block held, the
// service gets a Timeout and pushes nothing.
func TestRestartLeaderServiceRepushesAndProposes(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	f := newP1Fixture(t)
	pre, _ := p1LeaderAt(t, setup, view, 1)
	f.hs.lock.Lock()
	f.hs.engine = pre
	f.hs.lock.Unlock()
	f.hs.Authorize(f.addrs[f.leader(view)], f.sks[f.leader(view)])
	sealed, err := sealFor(t, f, f.child(f.chainOf(1)[1], view, nil))
	if err != nil {
		t.Fatal(err)
	}
	if f.hs.SealedPushRefused(sealed.Header()) {
		t.Fatal("push refused")
	}

	for _, held := range []bool{true, false} {
		e, out := p1LeaderAt(t, setup, view, 1)
		e.RestoreSealReservation(view, sealed.Hash())
		p1LockOnParent(t, setup, e, sealed.ParentHash())
		f.hs.lock.Lock()
		f.hs.engine = e
		f.hs.lock.Unlock()
		p := &heldProducer{blocks: map[types.Hash]block.IBlock{}}
		if held {
			p.blocks[sealed.Hash()] = sealed
		}
		s := &Service{engine: f.hs, blockProducer: p}
		sent, _, err := s.announceStartView(e, view)
		if err != nil || sent == held {
			t.Fatalf("held=%v: announceStartView = %v, %v", held, sent, err)
		}
		outs := drainOutputs(out)
		ps := reproposeProposals(outs)
		timeouts := countOutputs(outs, OutputBroadcast, MsgTimeout)
		if held {
			if len(p.repushed) != 1 || p.repushed[0] != sealed.Hash() {
				t.Fatalf("re-pushed %v, want the sealed block", p.repushed)
			}
			if len(ps) != 1 || ps[0].BlockHash != sealed.Hash() || ps[0].View != view || timeouts != 0 {
				t.Fatalf("want the sealed block proposed and no Timeout: %+v, %d Timeouts", ps, timeouts)
			}
			continue
		}
		if len(p.repushed) != 0 || len(ps) != 0 || timeouts != 1 {
			t.Fatalf("block not held: re-pushed %v, proposals %+v, %d Timeouts", p.repushed, ps, timeouts)
		}
	}
}

// Refusals of a held, bound block: each gives Timeout(v) at once, and no
// proposal follows when the block is handed to the propose path.
func TestRestartLeaderRefusedBlockTimesOut(t *testing.T) {
	setup := newTestSetup(t, 4)
	for _, tc := range []struct {
		name       string
		tenure     uint64
		view       ViewNumber
		headerView ViewNumber
		prep       func(e *ConsensusEngine, v ViewNumber)
	}{
		// tenure 1: view 4 has another leader than view 5.
		{"header view of another leader", 1, 5, 4, nil},
		// tenure 4: views 4-7 share a leader; 6 is after the start view.
		{"header view after the view", 4, 5, 6, nil},
		{"vote floor at the view", 1, 5, 5, func(e *ConsensusEngine, v ViewNumber) { e.RestoreVoteFloor(v, false) }},
		{"view entry not journalled", 1, 5, 5, func(e *ConsensusEngine, v ViewNumber) {
			e.mu.Lock()
			e.entryJournalFailedView = v
			e.mu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := types.Hash{0xC1}
			e, out := p1LeaderAt(t, setup, tc.view, tc.tenure)
			e.RestoreSealReservation(tc.view, h)
			if tc.prep != nil {
				tc.prep(e, tc.view)
			}
			sent, repropose, err := e.AnnounceStartViewWith(tc.view, &StartViewBlock{Hash: h, HeaderView: tc.headerView})
			if err != nil || !sent || repropose {
				t.Fatalf("AnnounceStartViewWith = %v, %v, %v; want a Timeout", sent, repropose, err)
			}
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h}); err != nil {
				t.Fatal(err)
			}
			outs := drainOutputs(out)
			if n := countOutputs(outs, OutputBroadcast, MsgTimeout); n != 1 {
				t.Fatalf("%d Timeouts, want 1", n)
			}
			if ps := reproposeProposals(outs); len(ps) != 0 {
				t.Fatalf("proposed: %+v", ps)
			}
		})
	}
}

// A restored seal reservation for a later view: no block may be proposed
// in the start view, so it is announced with a Timeout at once.
func TestRestartLeaderLaterReservationTimesOut(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := reproposeView
	e, out := p1LeaderAt(t, setup, v, 1)
	e.RestoreSealReservation(v+1, types.Hash{0xC2})
	if _, ok := e.StartViewBinding(v); ok {
		t.Fatal("bound in the start view by a later reservation")
	}
	sent, repropose, err := e.AnnounceStartViewWith(v, nil)
	if err != nil || !sent || repropose {
		t.Fatalf("AnnounceStartViewWith = %v, %v, %v; want a Timeout", sent, repropose, err)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 1 {
		t.Fatalf("%d Timeouts, want 1", n)
	}
}

// A proposal made by this process after the start is live work: the start
// announcement that runs after it neither times the view out nor
// re-proposes. Unbound (a fresh block) and bound (the miner re-proposed the
// reserved block itself) alike.
func TestRestartLeaderProposalBeforeAnnounceKept(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := reproposeView
	for _, reserved := range []bool{false, true} {
		h := types.Hash{0xC3}
		e, out := p1LeaderAt(t, setup, v, 1)
		if reserved {
			e.RestoreSealReservation(v, h)
		}
		p1NoteOwnSeal(e, h, v)
		if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h}); err != nil {
			t.Fatal(err)
		}
		if ps := reproposeProposals(drainOutputs(out)); len(ps) != 1 {
			t.Fatalf("reserved=%v: block not proposed: %+v", reserved, ps)
		}
		for _, held := range []*StartViewBlock{nil, {Hash: h, ParentHash: p1OwnParent(e), HeaderView: v}} {
			sent, repropose, err := e.AnnounceStartViewWith(v, held)
			if err != nil || sent || repropose {
				t.Fatalf("reserved=%v: AnnounceStartViewWith = %v, %v, %v; want nothing", reserved, sent, repropose, err)
			}
		}
		if got := drainOutputs(out); countOutputs(got, OutputBroadcast, MsgTimeout) != 0 || len(reproposeProposals(got)) != 0 {
			t.Fatalf("reserved=%v: acted on a live proposal: %+v", reserved, got)
		}
		if e.roundState.TimedOutInView(v) {
			t.Fatalf("reserved=%v: timed out its live proposal's view", reserved)
		}
	}
}

// The caught-up report and the start announcement race: whichever runs
// first re-proposes the bound block, and the other does nothing (no
// Timeout, no second re-push), for a restored proposal and for a restored
// seal reservation.
func TestRestartLeaderCaughtUpAndAnnounceOrderings(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	f := newP1Fixture(t)
	pre, _ := p1LeaderAt(t, setup, view, 1)
	f.hs.lock.Lock()
	f.hs.engine = pre
	f.hs.lock.Unlock()
	f.hs.Authorize(f.addrs[f.leader(view)], f.sks[f.leader(view)])
	sealed, err := sealFor(t, f, f.child(f.chainOf(1)[1], view, nil))
	if err != nil {
		t.Fatal(err)
	}
	for _, proposed := range []bool{false, true} {
		for _, caughtUpFirst := range []bool{false, true} {
			e, out := p1LeaderAt(t, setup, view, 1)
			e.RestoreSealReservation(view, sealed.Hash())
			p1LockOnParent(t, setup, e, sealed.ParentHash())
			if proposed {
				e.RestoreVoteCommitments(view, sealed.Hash(), 0, types.Hash{})
			}
			f.hs.lock.Lock()
			f.hs.engine = e
			f.hs.lock.Unlock()
			p := &heldProducer{blocks: map[types.Hash]block.IBlock{sealed.Hash(): sealed}}
			s := &Service{engine: f.hs, blockProducer: p}
			announce := func() {
				if _, _, err := s.announceStartView(e, view); err != nil {
					t.Fatal(err)
				}
			}
			if caughtUpFirst {
				s.NotifyCaughtUp()
				announce()
			} else {
				announce()
				s.NotifyCaughtUp()
			}
			outs := drainOutputs(out)
			ps := reproposeProposals(outs)
			if n := countOutputs(outs, OutputBroadcast, MsgTimeout); n != 0 || len(ps) != 1 ||
				ps[0].BlockHash != sealed.Hash() || len(p.repushed) != 1 {
				t.Fatalf("proposed=%v caughtUpFirst=%v: %d Timeouts, proposals %+v, re-pushes %d",
					proposed, caughtUpFirst, n, ps, len(p.repushed))
			}
		}
	}
}

// The block is not re-pushed once production in the view is refused after
// the engine allowed the re-proposal (here: the member timed the view out
// in between).
func TestRestartLeaderNoRepushAfterGivingUp(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	f := newP1Fixture(t)
	e, out := p1LeaderAt(t, setup, view, 1)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	f.hs.Authorize(f.addrs[f.leader(view)], f.sks[f.leader(view)])
	sealed, err := sealFor(t, f, f.child(f.chainOf(1)[1], view, nil))
	if err != nil {
		t.Fatal(err)
	}
	e.RestoreSealReservation(view, sealed.Hash())
	p1LockOnParent(t, setup, e, sealed.ParentHash())
	p := &heldProducer{blocks: map[types.Hash]block.IBlock{sealed.Hash(): sealed}}
	s := &Service{engine: f.hs, blockProducer: p}
	if err := e.TimeoutViewNow(view); err != nil {
		t.Fatal(err)
	}
	drainOutputs(out)
	_, held := s.heldStartViewBlock(sealed.Hash())
	s.repushStartViewBlock(e, view, sealed, held)
	if len(p.repushed) != 0 {
		t.Fatal("re-pushed a block for a view this member gave up")
	}
	if ps := reproposeProposals(drainOutputs(out)); len(ps) != 0 {
		t.Fatalf("proposed: %+v", ps)
	}
}

// A block this process reserved at the push gate after the start, not yet
// proposed: the start announcement leaves it to the propose path (no
// Timeout), and the proposal still goes out.
func TestRestartLeaderLiveReservationNotTimedOut(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := reproposeView
	h := types.Hash{0xC4}
	e, out := p1LeaderAt(t, setup, v, 1)
	if r := e.ReserveSealedBlock(v, h); r != "" {
		t.Fatalf("push gate refused: %q", r)
	}
	sent, repropose, err := e.AnnounceStartViewWith(v, nil)
	if err != nil || sent || repropose {
		t.Fatalf("AnnounceStartViewWith = %v, %v, %v; want nothing", sent, repropose, err)
	}
	p1NoteOwnSeal(e, h, v)
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h}); err != nil {
		t.Fatal(err)
	}
	outs := drainOutputs(out)
	if n := countOutputs(outs, OutputBroadcast, MsgTimeout); n != 0 {
		t.Fatalf("%d Timeouts on a live reservation", n)
	}
	if ps := reproposeProposals(outs); len(ps) != 1 || ps[0].BlockHash != h {
		t.Fatalf("live block not proposed: %+v", ps)
	}
}

// A caught-up report between the re-proposal decision and the proposal
// itself does not time the view out.
func TestRestartLeaderCaughtUpBeforeReproposalLands(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := reproposeView
	h := types.Hash{0xC5}
	e, out := p1LeaderAt(t, setup, v, 1)
	e.RestoreSealReservation(v, h)
	if _, repropose, err := e.AnnounceStartViewWith(v, &StartViewBlock{Hash: h, ParentHash: p1OwnParent(e), HeaderView: v}); err != nil || !repropose {
		t.Fatalf("no re-proposal: %v", err)
	}
	if err := e.OnCaughtUp(); err != nil {
		t.Fatal(err)
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h}); err != nil {
		t.Fatal(err)
	}
	outs := drainOutputs(out)
	if n := countOutputs(outs, OutputBroadcast, MsgTimeout); n != 0 {
		t.Fatalf("%d Timeouts", n)
	}
	if ps := reproposeProposals(outs); len(ps) != 1 || ps[0].BlockHash != h {
		t.Fatalf("re-proposal lost: %+v", ps)
	}
}

// advancingProducer moves the engine to the next view when the service
// reads the held block: a QC or TC landing between the caught-up report's
// view read and the start announcement.
type advancingProducer struct {
	*heldProducer
	t *testing.T
	e *ConsensusEngine
}

func (a *advancingProducer) HeldBlock(h types.Hash) block.IBlock {
	e7aAdvance(a.t, a.e, a.e.CurrentView()+1)
	return a.heldProducer.HeldBlock(h)
}

// The view moves on while a bound leader's caught-up report reads its
// block: the report is handled for the new view (OnCaughtUp), not lost.
func TestRestartLeaderCaughtUpViewMovesOn(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	f := newP1Fixture(t)
	e, out := p1LeaderAt(t, setup, view, 1)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	f.hs.Authorize(f.addrs[f.leader(view)], f.sks[f.leader(view)])
	sealed, err := sealFor(t, f, f.child(f.chainOf(1)[1], view, nil))
	if err != nil {
		t.Fatal(err)
	}
	e.RestoreSealReservation(view, sealed.Hash())
	p1LockOnParent(t, setup, e, sealed.ParentHash())
	p := &heldProducer{blocks: map[types.Hash]block.IBlock{sealed.Hash(): sealed}}
	s := &Service{engine: f.hs, blockProducer: &advancingProducer{heldProducer: p, t: t, e: e}}
	s.NotifyCaughtUp()
	if e.CurrentView() != view+1 {
		t.Fatalf("view %d, want %d", e.CurrentView(), view+1)
	}
	outs := drainOutputs(out)
	if len(p.repushed) != 0 || len(reproposeProposals(outs)) != 0 {
		t.Fatalf("acted on the left view: re-pushes %d, outputs %+v", len(p.repushed), outs)
	}
	var timeouts []ViewNumber
	for _, o := range outs {
		if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgTimeout {
			timeouts = append(timeouts, o.Message.Payload.(*TimeoutMessage).View)
		}
	}
	if len(timeouts) != 1 || timeouts[0] != view+1 {
		t.Fatalf("Timeouts %v, want one for view %d (the caught-up announcement)", timeouts, view+1)
	}
}

// An unbound restarted leader's caught-up report is exactly OnCaughtUp:
// the same outputs as an identical engine that gets OnCaughtUp directly.
func TestRestartLeaderUnboundCaughtUpIsOnCaughtUp(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := reproposeView
	summary := func(outs []EngineOutput) (timeouts, proposals int) {
		return countOutputs(outs, OutputBroadcast, MsgTimeout), len(reproposeProposals(outs))
	}

	direct, dOut := p1LeaderAt(t, setup, v, 1)
	if err := direct.OnCaughtUp(); err != nil {
		t.Fatal(err)
	}
	wantT, wantP := summary(drainOutputs(dOut))

	f := newP1Fixture(t)
	e, out := p1LeaderAt(t, setup, v, 1)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	s := &Service{engine: f.hs, blockProducer: &heldProducer{blocks: map[types.Hash]block.IBlock{}}}
	s.NotifyCaughtUp()
	gotT, gotP := summary(drainOutputs(out))
	if gotT != wantT || gotP != wantP || wantT != 1 {
		t.Fatalf("NotifyCaughtUp: %d Timeouts, %d proposals; OnCaughtUp: %d, %d (want one Timeout)", gotT, gotP, wantT, wantP)
	}
	if e.roundState.TimedOutInView(v) != direct.roundState.TimedOutInView(v) {
		t.Fatal("timed-out state differs from OnCaughtUp")
	}
}

// timeoutViews returns the views of the Timeouts broadcast in outs.
func timeoutViews(outs []EngineOutput) []ViewNumber {
	var views []ViewNumber
	for _, o := range outs {
		if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgTimeout {
			views = append(views, o.Message.Payload.(*TimeoutMessage).View)
		}
	}
	return views
}

// A bound leader whose block is not held announces its start view with a
// Timeout on the caught-up report, and that Timeout completes the TC (the
// peers' Timeouts were already collected, and the f+1 join had not fired):
// the engine moves on inside the announcement. The report is used once:
// exactly one Timeout, for the start view, and none for the next view.
// 3 validators (f = 0): the quorum is 3, so the two peer Timeouts are
// collected without the join, as when it is gated or its verification lags.
func TestRestartLeaderCaughtUpOwnTimeoutFormsTC(t *testing.T) {
	setup := newTestSetup(t, 3)
	v := reproposeView
	f := newP1Fixture(t)
	e, out := p1LeaderAt(t, setup, v, 1)
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	e.RestoreSealReservation(v, types.Hash{0xC6})

	e.mu.Lock()
	vs := e.validatorSet()
	msg := e.timeoutSigningMessage(v)
	if e.timeoutCollector == nil {
		e.timeoutCollector = NewTimeoutCollector(v, vs.Len())
	}
	peers := 0
	for i := 0; i < int(vs.Len()) && peers < vs.QuorumSize()-1; i++ {
		if ValidatorIndex(i) == e.myIndex {
			continue
		}
		sig := setup.keys[i].Sign(msg)
		if err := e.timeoutCollector.AddPendingTimeout(ValidatorIndex(i), sig, sig.Marshal(), GenesisQC(), vs, msg); err != nil {
			e.mu.Unlock()
			t.Fatal(err)
		}
		peers++
	}
	timedOut := e.roundState.TimedOutInView(v)
	e.mu.Unlock()
	if timedOut {
		t.Fatal("test premise: the leader must not have timed out yet")
	}

	s := &Service{engine: f.hs, blockProducer: &heldProducer{blocks: map[types.Hash]block.IBlock{}}}
	s.NotifyCaughtUp()
	if e.CurrentView() != v+1 {
		t.Fatalf("view %d, want %d (the own Timeout completes the TC)", e.CurrentView(), v+1)
	}
	if got := timeoutViews(drainOutputs(out)); len(got) != 1 || got[0] != v {
		t.Fatalf("Timeouts %v, want exactly one, for view %d", got, v)
	}
	if e.roundState.TimedOutInView(v + 1) {
		t.Fatalf("timed out in view %d on the same caught-up report", v+1)
	}
}

// hookProducer runs onRepush when the service re-pushes a block: the
// window between the re-push and the proposal.
type hookProducer struct {
	*heldProducer
	onRepush func()
}

func (h *hookProducer) RepushBlock(b block.IBlock) error {
	if h.onRepush != nil {
		h.onRepush()
	}
	return h.heldProducer.RepushBlock(b)
}

// reproposeServiceAt wires a restarted leader of view (tenure) bound by a
// restored seal reservation to a real sealed block it holds. It returns the
// engine, its outputs, the service and the producer.
func reproposeServiceAt(t *testing.T, setup *testSetup, view ViewNumber, tenure uint64) (*ConsensusEngine, chan EngineOutput, *Service, *hookProducer, block.IBlock) {
	t.Helper()
	f := newP1Fixture(t)
	pre, _ := p1LeaderAt(t, setup, view, tenure)
	f.hs.lock.Lock()
	f.hs.engine = pre
	f.hs.lock.Unlock()
	f.hs.Authorize(f.addrs[f.leader(view)], f.sks[f.leader(view)])
	sealed, err := sealFor(t, f, f.child(f.chainOf(1)[1], view, nil))
	if err != nil {
		t.Fatal(err)
	}
	e, out := p1LeaderAt(t, setup, view, tenure)
	e.RestoreSealReservation(view, sealed.Hash())
	p1LockOnParent(t, setup, e, sealed.ParentHash())
	f.hs.lock.Lock()
	f.hs.engine = e
	f.hs.lock.Unlock()
	p := &hookProducer{heldProducer: &heldProducer{blocks: map[types.Hash]block.IBlock{sealed.Hash(): sealed}}}
	return e, out, &Service{engine: f.hs, blockProducer: p}, p, sealed
}

// The lock moves in the start view after the engine allowed the
// re-proposal: to a QC on a block other than the bound block's parent, or
// to a QC at the block's header view. The own block's parent is not in
// importedParents, so onBlockReady's stale-parent check would let it
// through; the re-proposal is re-decided with the proposal instead, and the
// view is announced with a Timeout. No proposal, no rebuild request. Both
// before the re-push (the block is then not pushed) and between the
// re-push and the proposal.
func TestRestartLeaderLockMovesBeforeReproposal(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	for _, tc := range []struct {
		name      string
		lockView  ViewNumber
		otherLock bool // a QC on another block than the parent
	}{
		{"lock on another parent", view - 1, true},
		{"lock at the header view", view, false},
	} {
		for _, afterPush := range []bool{false, true} {
			e, out, s, p, sealed := reproposeServiceAt(t, setup, view, 1)
			_, held := s.heldStartViewBlock(sealed.Hash())
			lockBlock := held.ParentHash
			if tc.otherLock {
				lockBlock = types.Hash{0xD1}
			}
			moveLock := func() {
				qc := p1VoteQC(t, setup, p1TestIdentity, tc.lockView, lockBlock)
				e.mu.Lock()
				e.roundState.UpdateLockedQC(&qc)
				e.mu.Unlock()
			}
			if _, repropose, err := e.AnnounceStartViewWith(view, held); err != nil || !repropose {
				t.Fatalf("%s: no re-proposal decided: %v", tc.name, err)
			}
			if afterPush {
				p.onRepush = moveLock
			} else {
				moveLock()
			}
			s.repushStartViewBlock(e, view, sealed, held)
			outs := drainOutputs(out)
			if ps := reproposeProposals(outs); len(ps) != 0 {
				t.Fatalf("%s afterPush=%v: proposed after the lock moved: %+v", tc.name, afterPush, ps)
			}
			for _, o := range outs {
				if o.Type == OutputRebuild {
					t.Fatalf("%s afterPush=%v: rebuild requested", tc.name, afterPush)
				}
			}
			if got := timeoutViews(outs); len(got) != 1 || got[0] != view {
				t.Fatalf("%s afterPush=%v: Timeouts %v, want one for view %d", tc.name, afterPush, got, view)
			}
			if pushed := len(p.repushed); pushed != map[bool]int{false: 0, true: 1}[afterPush] {
				t.Fatalf("%s afterPush=%v: %d re-pushes", tc.name, afterPush, pushed)
			}
		}
	}
}

// The view moves on (a QC or TC this member took no part in) between the
// re-push and the proposal, and this member leads the next view too (one
// tenure): the bound block is not proposed in the later view through this
// path, and nothing is signed for the left view either.
func TestRestartLeaderViewMovesBeforeReproposal(t *testing.T) {
	setup := newTestSetup(t, 4)
	const tenure uint64 = 4
	const view ViewNumber = 5 // views 4-7 share a leader
	e, out, s, p, sealed := reproposeServiceAt(t, setup, view, tenure)
	if !e.LeadsView(view + 1) {
		t.Fatal("test premise: the leader must lead the next view too")
	}
	_, held := s.heldStartViewBlock(sealed.Hash())
	if _, repropose, err := e.AnnounceStartViewWith(view, held); err != nil || !repropose {
		t.Fatalf("no re-proposal decided: %v", err)
	}
	p.onRepush = func() { e7aAdvance(t, e, view+1) }
	s.repushStartViewBlock(e, view, sealed, held)
	if e.CurrentView() != view+1 {
		t.Fatalf("view %d, want %d", e.CurrentView(), view+1)
	}
	outs := drainOutputs(out)
	if ps := reproposeProposals(outs); len(ps) != 0 {
		t.Fatalf("proposed after the view moved: %+v", ps)
	}
	if got := timeoutViews(outs); len(got) != 0 {
		t.Fatalf("Timeouts %v after the view moved", got)
	}
	if voted, ok := e.roundState.VotedHashInView(view + 1); ok {
		t.Fatalf("committed to %x in view %d", voted[:2], view+1)
	}
}

// The caught-up report decides a re-proposal, then a QC or TC this member
// took no part in moves the engine to the next view between the re-push and
// the proposal: the settle step sends nothing in the start view, so the
// report was not used there and is applied to the new view (OnCaughtUp:
// here a non-leader's Timeout for it) instead of being dropped.
func TestRestartLeaderCaughtUpReproposalNotSentFallsThrough(t *testing.T) {
	setup := newTestSetup(t, 4)
	const view ViewNumber = 5
	e, out, s, p, _ := reproposeServiceAt(t, setup, view, 1)
	if e.LeadsView(view + 1) {
		t.Fatal("test premise: the leader must not lead the next view")
	}
	p.onRepush = func() { e7aAdvance(t, e, view+1) }
	s.NotifyCaughtUp()
	if e.CurrentView() != view+1 {
		t.Fatalf("view %d, want %d", e.CurrentView(), view+1)
	}
	if len(p.repushed) != 1 {
		t.Fatalf("%d re-pushes, want 1 (the decision was taken)", len(p.repushed))
	}
	outs := drainOutputs(out)
	if ps := reproposeProposals(outs); len(ps) != 0 {
		t.Fatalf("proposed after the view moved: %+v", ps)
	}
	if got := timeoutViews(outs); len(got) != 1 || got[0] != view+1 {
		t.Fatalf("Timeouts %v, want one for view %d (the caught-up report in the new view)", got, view+1)
	}
}

// The re-proposal and "already proposed" routes re-arm the view timer at
// the base timeout, as every other route of the announcement does (AM42
// (a)): a restarted leader with restored consecutive timeouts does not keep
// its back-off timer for the start view.
func TestRestartLeaderAnnounceRearmsBaseTimer(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := reproposeView
	const base = time.Second // newTestEngine's base timeout (1000 ms)
	backOff := func(e *ConsensusEngine) {
		e.mu.Lock()
		e.roundState.consecutiveTimeouts = 5
		e.pacemaker.ResetForView(v, 5)
		e.mu.Unlock()
		if r := e.Pacemaker().Remaining(); r <= base {
			t.Fatalf("test setup: c = 5 must back off above the base timeout, timer %v", r)
		}
	}
	for _, route := range []string{"re-proposal", "already proposed"} {
		h := types.Hash{0xC7}
		e, out := p1LeaderAt(t, setup, v, 1)
		e.RestoreSealReservation(v, h)
		if route == "already proposed" {
			p1NoteOwnSeal(e, h, v)
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: h}); err != nil {
				t.Fatal(err)
			}
			if ps := reproposeProposals(drainOutputs(out)); len(ps) != 1 {
				t.Fatalf("block not proposed: %+v", ps)
			}
		}
		backOff(e)
		sent, repropose, err := e.AnnounceStartViewWith(v, &StartViewBlock{Hash: h, ParentHash: p1OwnParent(e), HeaderView: v})
		if err != nil || sent || repropose != (route == "re-proposal") {
			t.Fatalf("%s: AnnounceStartViewWith = %v, %v, %v", route, sent, repropose, err)
		}
		if r := e.Pacemaker().Remaining(); r > base {
			t.Fatalf("%s: timer %v, want <= base %v", route, r, base)
		}
		if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 0 {
			t.Fatalf("%s: %d Timeouts", route, n)
		}
	}
}

// p1LockOnParent locks e on a view-1 QC for parent, the block the fixture's
// sealed block was built on, so the leader's own block extends its lock.
func p1LockOnParent(t *testing.T, setup *testSetup, e *ConsensusEngine, parent types.Hash) {
	t.Helper()
	qc := p1VoteQC(t, setup, p1TestIdentity, 1, parent)
	e.mu.Lock()
	e.roundState.UpdateLockedQC(&qc)
	e.mu.Unlock()
}
