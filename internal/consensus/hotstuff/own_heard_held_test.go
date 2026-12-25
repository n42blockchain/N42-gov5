// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// What ends the wait of a signing member after its own key was heard at a view below the
// view it had entered.

package hotstuff

import (
	"fmt"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// heldCommitNode is a member with signatures up to view signed, in view, with the commit of
// view held on record. The own key is not in that commit.
func heldCommitNode(t *testing.T, separate bool, signed, view, held ViewNumber) *opNode {
	t.Helper()
	n := newOpNode(t, separate)
	block := types.Hash{0x33, byte(held)}
	commit := p1QC(t, n.setup.keys, n.setup.vs, held, block, H2V4CommitSigningMessage(p1TestIdentity, held, block, types.Hash{}), 0, 2, 3)
	n.setRecord(&ConsensusState{View: view, LockedQC: commit, LastCommittedQC: commit,
		LastVotedView: signed, LastVotedHash: ownVoted, LastCommitVotedView: signed, LastCommitVotedHash: ownVoted, VoteFloorZero: true})
	n.mustStart(nil)
	if v := n.e.CurrentView(); v != view {
		t.Fatalf("view %d, want %d", v, view)
	}
	return n
}

// A commit that the member had when it heard its own key does not end the wait, nor does
// one up to the view that it had entered.
func TestHeldCommitDoesNotEndTheWait(t *testing.T) {
	heard := map[string]func(*opNode){"own vote": func(n *opNode) { n.hears(MsgVote, 5, types.Hash{0x90}) }}
	for name, kind := range ownCertRounds {
		heard[name+" certificate"] = func(n *opNode) { n.takesCert(kind, 5, true, true) }
	}
	for name, hear := range heard {
		for _, separate := range []bool{false, true} {
			for _, restart := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/separate=%v/restart=%v", name, separate, restart), func(t *testing.T) {
					n := heldCommitNode(t, separate, 2, 11, 10)
					defer n.stop()
					hear(n)
					n.mustAbstain("at once")
					if o := n.note(); o == nil || o.View != 5 || o.Above != 11 || !o.Counts {
						t.Fatalf("note %+v", o)
					}
					for _, view := range []ViewNumber{10, 11} {
						if restart {
							n.mustStart(nil)
							n.mustAbstain("after a restart")
						}
						n.commit(view)
						n.mustAbstain(fmt.Sprintf("with the commit of view %d", view))
					}
					n.comesBack(11)
				})
			}
		}
	}
}
