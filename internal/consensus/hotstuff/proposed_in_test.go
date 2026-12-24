// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// The view of a proposal is known for the block it names, and for no other.
func TestProposedIn(t *testing.T) {
	n := newNameNode(t, nameView, 8)
	first, second := types.Hash{1}, types.Hash{2}
	n.gossip(MsgProposal, n.propose(nameView, first))
	n.gossip(MsgProposal, n.propose(nameView, second))
	if view, ok := n.s.ProposedIn(first); !ok || view != uint64(nameView) {
		t.Fatalf("view %d, %v; want %d", view, ok, nameView)
	}
	if _, ok := n.s.ProposedIn(second); ok {
		t.Fatal("a later proposal of the view named its block")
	}
}
