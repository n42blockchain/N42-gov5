// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile 1: a leader's kept block gives way to a fresh one once it is too old
// (ReproposalExpired). Validator 1 leads views 1, 5, 9 and 13 here (tenure 1).

package hotstuff

import (
	"errors"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

const (
	keptView  ViewNumber = 5
	laterView ViewNumber = 9
)

// ageNet is four profile-1 engines on one certified parent, with a clock that
// the test sets. Blocks carry real headers, stamped by Prepare.
type ageNet struct {
	t      *testing.T
	f      *p1Fixture
	setup  *testSetup
	es     []*ConsensusEngine
	outs   []chan EngineOutput
	parent *block.Header
	clock  time.Time
	j      *dbVoteJournal // the leader's
}

func newAgeNet(t *testing.T) *ageNet {
	t.Helper()
	x := &ageNet{t: t, f: newP1Fixture(t), setup: newTestSetup(t, 4), j: &dbVoteJournal{db: memdb.NewTestDB(t)}}
	x.parent = x.f.chainOf(1)[1]
	x.clock = time.Unix(int64(x.parent.Time)+1, 0)
	x.f.hs.now = func() time.Time { return x.clock }
	x.f.hs.Authorize(x.f.addrs[1], x.f.sks[1])
	for i := range 4 {
		e, out := newP1Engine(t, x.setup, i)
		x.es, x.outs = append(x.es, e), append(x.outs, out)
		p1LockOnParent(t, x.setup, e, x.parent.Hash())
		e.roundState.RecordVote(1, x.parent.Hash()) // the lock has the votes of most of them
		p1Executed(t, e, x.parent.Hash(), x.parent.ParentHash)
	}
	x.es[1].voteJournal = x.j
	x.enter(keptView)
	return x
}

func (x *ageNet) enter(v ViewNumber) {
	x.t.Helper()
	for i, e := range x.es {
		e.mu.Lock()
		err := e.advanceToView(v)
		e.mu.Unlock()
		if err != nil {
			x.t.Fatal(err)
		}
		drainOutputs(x.outs[i])
	}
}

// at makes engine i the one behind the adapter.
func (x *ageNet) at(i int) *HotStuff {
	x.f.hs.lock.Lock()
	x.f.hs.engine = x.es[i]
	x.f.hs.lock.Unlock()
	return x.f.hs
}

// sealed is the leader's block for view, stamped by the clock.
func (x *ageNet) sealed(view ViewNumber) block.IBlock {
	x.t.Helper()
	h := x.f.child(x.parent, view, nil)
	stamp := &block.Header{ParentHash: h.ParentHash, Number: new(uint256.Int).Set(h.Number)}
	if err := x.at(1).Prepare(x.f.chain, stamp); err != nil {
		x.t.Fatal(err)
	}
	h.Time = stamp.Time
	b, err := sealFor(x.t, x.f, h)
	if err != nil {
		x.t.Fatal(err)
	}
	return b
}

func (x *ageNet) propose(b block.IBlock) *Proposal {
	x.t.Helper()
	if err := x.es[1].ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: b.Hash()}); err != nil {
		x.t.Fatal(err)
	}
	return am38RecertProposal(drainOutputs(x.outs[1]))
}

// vote brings b and its proposal to voter i and returns its Round-1 votes.
func (x *ageNet) vote(i int, b block.IBlock, p *Proposal) int {
	x.t.Helper()
	if err := x.at(i).VoteGateHeaderCheck(x.f.chain, b.Header().(*block.Header), x.clock); err != nil {
		x.t.Fatal(err)
	}
	if err := p1Deliver(x.es[i], MsgProposal, p); err != nil {
		x.t.Fatal(err)
	}
	p1Executed(x.t, x.es[i], b.Hash(), b.ParentHash())
	p1Event(x.t, x.es[i], EventBlockChecked, b.Hash(), b.ParentHash())
	return p1Votes(x.outs[i], MsgVote)
}

// The chain stands for minutes after a block that got votes but no quorum. The
// leader's next block on the same parent has a fresh time and takes the place
// of the kept one; the members that voted for the kept block and executed it
// vote for the new one. The view gets one proposal, and nothing brings the
// dropped block back.
func TestP1KeptBlockTooOldGivesWay(t *testing.T) {
	x := newAgeNet(t)
	kept := x.sealed(keptView)
	if x.at(1).SealedPushRefused(kept.Header()) {
		t.Fatal("kept block refused")
	}
	p := x.propose(kept)
	if p == nil || p.BlockHash != kept.Hash() {
		t.Fatalf("proposal %+v", p)
	}
	x.clock = time.Unix(int64(kept.Time()), 0)
	for _, i := range []int{0, 2, 3} {
		if n := x.vote(i, kept, p); n != 1 {
			t.Fatalf("voter %d: %d votes for the first block", i, n)
		}
	}

	x.clock = x.clock.Add(5 * time.Minute)
	x.enter(laterView)
	fresh := x.sealed(laterView)
	if age := x.clock.Unix() - int64(fresh.Time()); age > 0 || age < -p1TestSlot {
		t.Fatalf("the new block is %d s old", age)
	}
	hs := x.at(1)
	if hs.SealedBlockRefused(fresh.Header()) || hs.ReproposalSuperseded(kept.Header()) {
		t.Fatal("test premise: the miner chooses between the two")
	}
	if !hs.ReproposalExpired(kept.Header(), fresh.Header()) {
		t.Fatal("a block of five minutes ago is still kept")
	}
	if hs.SealedPushRefused(fresh.Header()) {
		t.Fatal("the new block may not leave")
	}
	if st := x.j.load(t); st.SealReservedView != laterView || st.SealReservedHash != fresh.Hash() {
		t.Fatalf("journal: view %d reserved for %x", st.SealReservedView, st.SealReservedHash)
	}
	if hs.ReproposalExpired(fresh.Header(), kept.Header()) || !hs.ReproposalPushRefused(fresh.Header(), kept.Hash()) {
		t.Fatal("the old block may still take the view")
	}
	p = x.propose(fresh)
	if p == nil || p.BlockHash != fresh.Hash() || p.View != laterView {
		t.Fatalf("proposal %+v, want the new block", p)
	}
	if again := x.propose(kept); again != nil {
		t.Fatalf("a second proposal in the view: %+v", again)
	}
	x.clock = time.Unix(int64(fresh.Time()), 0)
	for _, i := range []int{0, 2, 3} {
		x.es[i].DropUnwoundImports([]types.Hash{kept.Hash()}) // the import of the new block reverts it
		if n := x.vote(i, fresh, p); n != 1 {
			t.Fatalf("voter %d: %d votes for the new block", i, n)
		}
	}
}

// The kept block stays when it is not older than the limit, and whatever its
// age when the leader is bound in the view or the lock is not on the parent.
func TestP1KeptBlockStays(t *testing.T) {
	old := 5 * time.Minute
	for _, c := range []struct {
		name string
		age  time.Duration
		view ViewNumber // of the fresh block; the net is in it
		do   func(x *ageNet, kept block.IBlock)
		want bool
	}{
		{"just past the limit", maxKeptBlockAge + time.Millisecond, laterView, nil, true},
		{"at the limit", maxKeptBlockAge, laterView, nil, false},
		{"young", 10 * time.Second, laterView, nil, false},
		{"clock behind", -time.Hour, laterView, nil, false},
		{"the view it was sealed for", old, keptView, nil, false},
		{"proposed again in the view", old, laterView, func(x *ageNet, kept block.IBlock) {
			if p := x.propose(kept); p == nil {
				x.t.Fatal("not proposed")
			}
		}, false},
		{"reserved again in the view", old, laterView, func(x *ageNet, kept block.IBlock) {
			if r := x.es[1].ReserveSealedBlock(laterView, kept.Hash()); r != "" {
				x.t.Fatal(r)
			}
		}, false},
		{"restored vote in the view", old, laterView, func(x *ageNet, kept block.IBlock) {
			x.es[1].RestoreVoteCommitments(laterView, kept.Hash(), 0, types.Hash{})
		}, false},
		{"restored reservation in the view", old, laterView, func(x *ageNet, kept block.IBlock) {
			x.es[1].RestoreSealReservation(laterView, kept.Hash())
		}, false},
		{"the view is over", old, laterView, func(x *ageNet, _ block.IBlock) { x.enter(laterView + 1) }, false},
		{"certified", old, laterView, func(x *ageNet, kept block.IBlock) {
			qc := p1VoteQC(x.t, x.setup, p1TestIdentity, keptView, kept.Hash())
			x.es[1].mu.Lock()
			x.es[1].roundState.UpdateLockedQC(&qc)
			x.es[1].mu.Unlock()
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newAgeNet(t)
			kept := x.sealed(keptView)
			if c.view != keptView {
				if x.at(1).SealedPushRefused(kept.Header()) || x.propose(kept) == nil {
					t.Fatal("kept block refused")
				}
				x.enter(c.view)
			}
			h := x.f.child(x.parent, c.view, nil)
			h.Time = kept.Time() + 10*p1TestSlot
			fresh, err := sealFor(t, x.f, h)
			if err != nil {
				t.Fatal(err)
			}
			if c.do != nil {
				c.do(x, kept)
			}
			x.clock = time.Unix(int64(kept.Time()), 0).Add(c.age)
			if got := x.at(1).ReproposalExpired(kept.Header(), fresh.Header()); got != c.want {
				t.Fatalf("expired = %v, want %v", got, c.want)
			}
		})
	}
}

// A leader that restarts in a view it is bound in proposes exactly that block
// there, however old it is, and no other.
func TestP1BoundBlockIsProposedWhateverItsAge(t *testing.T) {
	x := newAgeNet(t)
	kept := x.sealed(keptView)
	e := x.es[1]
	e.RestoreSealReservation(keptView, kept.Hash())
	x.clock = time.Unix(int64(kept.Time()), 0).Add(24 * time.Hour)
	h := x.f.child(x.parent, keptView, nil)
	h.Time = kept.Time() + 10*p1TestSlot
	if _, err := sealFor(t, x.f, h); err == nil {
		t.Fatal("another block sealed for the view")
	}
	h = x.f.seal(h)
	if x.at(1).ReproposalExpired(kept.Header(), h) {
		t.Fatal("the bound block gave way")
	}
	held := &StartViewBlock{Hash: kept.Hash(), ParentHash: kept.ParentHash(), HeaderView: keptView}
	if _, repropose, err := e.AnnounceStartViewWith(keptView, held); err != nil || !repropose {
		t.Fatalf("repropose %v, err %v", repropose, err)
	}
	if acted, err := e.ProposeStartViewBlock(keptView, held, types.Hash{}); err != nil || !acted {
		t.Fatalf("acted %v, err %v", acted, err)
	}
	ps := reproposeProposals(drainOutputs(x.outs[1]))
	if len(ps) != 1 || ps[0].BlockHash != kept.Hash() || ps[0].View != keptView {
		t.Fatalf("proposals %+v, want the bound block", ps)
	}
}

// A member that holds a certificate for the kept block votes in a later view
// neither for it nor for a new block on the same parent: keeping the old block
// would win no vote there. Its certificate reaches the leader with its Timeout.
func TestP1MemberLockedOnTheKeptBlockVotesForNeither(t *testing.T) {
	x := newAgeNet(t)
	kept := x.sealed(keptView)
	x.enter(laterView)
	fresh := x.sealed(laterView)
	qc := p1VoteQC(t, x.setup, p1TestIdentity, keptView, kept.Hash())
	for i, b := range map[int]block.IBlock{2: kept, 3: fresh} {
		x.es[i].mu.Lock()
		x.es[i].roundState.UpdateLockedQC(&qc)
		x.es[i].mu.Unlock()
		p := p1Proposal(x.setup, p1TestIdentity, laterView, b.Hash(), p1VoteQC(t, x.setup, p1TestIdentity, 1, x.parent.Hash()), 1)
		var unsafe *SafetyViolationError
		if err := p1Deliver(x.es[i], MsgProposal, p); !errors.As(err, &unsafe) {
			t.Fatalf("member %d: %v, want a safety refusal", i, err)
		}
	}
}
