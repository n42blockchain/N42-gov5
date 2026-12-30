// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"testing"

	comtypes "github.com/n42blockchain/N42/common/types"
)

// heldChain holds some blocks without storing them, like the lag pipeline's
// available blocks (received and checked, not written yet).
type heldChain struct {
	*harnessChain
	held map[comtypes.Hash]bool
}

func (c *heldChain) HasAvailableBlock(h comtypes.Hash) bool { return c.held[h] }

// A fetched block whose parent this node already holds (not stored yet) must
// not fetch that parent again from peers; a parent that is not here still is.
func TestAlignHeldParentNotFetched(t *testing.T) {
	base := harnessBase(10)
	head := base[len(base)-1]
	parent := harnessBlock(head.Hash(), 11, 0xaa)
	child := harnessBlock(parent.Hash(), 12, 0xaa)
	for _, held := range []bool{true, false} {
		c := &heldChain{harnessChain: newHarnessChain(base...), held: map[comtypes.Hash]bool{}}
		if held {
			c.held[parent.Hash()] = true
		}
		n := newHarnessNet(t, c.harnessChain)
		n.svc.cfg.chain = c
		n.svc.alignAndImport(child)
		if fetched := n.svc.fetchMissCache.Contains(parent.Hash()); fetched == held {
			t.Fatalf("parent held=%v: fetched=%v", held, fetched)
		}
		if c.HasAppliedBlock(child.Hash(), 12) {
			t.Fatalf("parent held=%v: child applied before its parent", held)
		}
	}
}
