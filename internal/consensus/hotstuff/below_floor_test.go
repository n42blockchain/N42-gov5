// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// What a member signs in the views at or below its floor, and what it signs while it
// abstains.

package hotstuff

import (
	"fmt"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// signed is what a member sent of its own in one view.
type signed struct{ Vote, Timeout, NewView bool }

// tried brings the member to the first view above from whose successor after a TC the
// member leads. There it gets a proposal on parent, its timer ends, and the Timeouts of
// the other members complete a TC.
func (n *opNode) tried(from ViewNumber, justify QuorumCertificate) (got signed) {
	n.t.Helper()
	leader := func(v ViewNumber) ValidatorIndex { return n.e.LeaderForView(v, n.setup.vs) }
	after := func(v ViewNumber) ViewNumber {
		n.e.mu.Lock()
		defer n.e.mu.Unlock()
		return n.e.viewAfterTC(v)
	}
	tcView := from
	for view := after(tcView); leader(view) == 1 || leader(after(view)) != 1; view = after(tcView) {
		tcView++
	}
	n.follow(tcView)
	view := n.e.CurrentView()
	if view != after(tcView) {
		n.t.Fatalf("in view %d, want %d", view, after(tcView))
	}
	has := func(outs []EngineOutput, mt ConsensusMsgType) bool {
		for _, o := range outs {
			if o.Message != nil && o.Message.Type == mt {
				return true
			}
		}
		return false
	}
	drainOutputs(n.out)
	block, parent := types.Hash{0xb1, byte(view)}, justify.BlockHash
	_ = p1Deliver(n.e, MsgProposal, p1Proposal(n.setup, p1TestIdentity, view, block, justify, int(leader(view)))) // may be refused
	n.e.noteProfile1HeaderView(block, view)
	p1Event(n.t, n.e, EventBlockImported, parent, types.Hash{})
	p1Executed(n.t, n.e, block, parent)
	p1Event(n.t, n.e, EventBlockChecked, block, parent)
	got.Vote = has(drainOutputs(n.out), MsgVote)
	if err := timeoutNow(n.e); err != nil {
		n.t.Fatal(err)
	}
	outs := drainOutputs(n.out)
	for _, i := range []int{0, 2, 3} {
		_ = p1Deliver(n.e, MsgTimeout, signedTimeout(n.e, n.setup, view, i, i)) // late after the TC
	}
	outs = append(outs, drainOutputs(n.out)...)
	if n.e.CurrentView() != after(view) {
		n.t.Fatalf("no TC of view %d: in view %d", view, n.e.CurrentView())
	}
	got.Timeout, got.NewView = has(outs, MsgTimeout), has(outs, MsgNewView)
	return got
}

// A floor in force bars votes and proposals at or below it, and neither Timeouts nor
// NewViews. A member that abstains signs nothing at all, also when it holds a commit
// above its floor and waits for the block.
func TestSignaturesBelowTheFloor(t *testing.T) {
	const F = 200
	all, noVote, nothing := signed{true, true, true}, signed{Timeout: true, NewView: true}, signed{}
	replayed := func(n *opNode) (QuorumCertificate, types.Hash) {
		head := rsOutput(t, n.setup, n.db)[rsHead]
		return p1VoteQC(t, n.setup, p1TestIdentity, rsHead, head), head
	}
	// A signature that is older than the floor makes the record a complete one too.
	votedBefore := func(starts ...*uint64) func(*opNode) QuorumCertificate {
		return func(n *opNode) QuorumCertificate {
			qc := p1VoteQC(t, n.setup, p1TestIdentity, 99, types.Hash{0x99})
			n.setRecord(&ConsensusState{View: 100, LockedQC: qc, LastCommittedQC: GenesisQC(), LastVotedView: 100, LastVotedHash: types.Hash{0xa0}})
			for _, floor := range append([]*uint64{opFloor(F)}, starts...) {
				n.mustStart(floor)
				if floor, pending := n.e.VoteFloor(); pending || floor != F {
					t.Fatalf("floor %d pending %v", floor, pending)
				}
			}
			return qc
		}
	}
	for _, c := range []struct {
		name  string
		start func(*opNode) QuorumCertificate
		from  ViewNumber
		want  signed
	}{
		{"started from a replayed head", func(n *opNode) QuorumCertificate {
			qc, head := replayed(n)
			if err := n.startFrom(opFloor(F), head); err != nil {
				t.Fatal(err)
			}
			return qc
		}, rsHead + 1, noVote},
		{"the same above the floor", func(n *opNode) QuorumCertificate {
			qc, head := replayed(n)
			if err := n.startFrom(opFloor(F), head); err != nil {
				t.Fatal(err)
			}
			return qc
		}, F + 1, all},
		{"the same record, with the floor alone", func(n *opNode) QuorumCertificate {
			qc, _ := replayed(n)
			n.mustStart(opFloor(F))
			return qc
		}, rsHead + 1, nothing},
		{"the same record, with nothing", func(n *opNode) QuorumCertificate {
			qc, _ := replayed(n)
			n.mustStart(nil)
			return qc
		}, rsHead + 1, nothing},
		{"holds a commit above the floor, waits for its block", func(n *opNode) QuorumCertificate {
			qc, _ := replayed(n)
			n.mustStart(opFloor(F))
			c := p1CommitQC(t, n.setup, p1TestIdentity, F+1, types.Hash{0xc1})
			if err := p1Deliver(n.e, MsgDecide, &Decide{View: c.View, BlockHash: c.BlockHash, CommitQC: c}); err != nil {
				t.Fatal(err)
			}
			if n.e.LastCommittedQC().View != F+1 && n.e.LockedQC().View != F+1 {
				t.Fatal("does not hold the commit")
			}
			return qc
		}, F + 2, nothing},
		{"voted in view 100 before it got the floor", votedBefore(), 101, noVote},
		{"the same, started again without the floor", votedBefore(nil, nil), 101, noVote},
		{"the same, started again with the floor", votedBefore(opFloor(F)), 101, noVote},
		{"the same above the floor, without a commit above it", votedBefore(nil), F + 1, all},
		{"ended its abstention", func(n *opNode) QuorumCertificate {
			n.mustStart(opFloor(20))
			n.follow(F)
			n.commit(21) // the floor covers the view it is in
			if floor, pending := n.e.VoteFloor(); pending || floor <= F {
				t.Fatalf("floor %d pending %v", floor, pending)
			}
			// Its floor is raised again at a restart, so that the views below are free.
			n.mustStart(opFloor(2 * F))
			return p1VoteQC(t, n.setup, p1TestIdentity, 21, types.Hash{0x33, 21})
		}, F + 1, noVote},
	} {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/separate=%v", c.name, separate), func(t *testing.T) {
				n := newOpNode(t, separate)
				defer n.stop()
				justify := c.start(n)
				if got := n.tried(c.from, justify); got != c.want {
					t.Fatalf("signed %+v, want %+v", got, c.want)
				}
				if c.want == nothing {
					if st := storedState(t, n.db); st.showsSignature() || !st.VoteFloorPending {
						t.Fatalf("record %+v", st)
					}
				}
			})
		}
	}
}
