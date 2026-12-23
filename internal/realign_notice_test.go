// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// A realign to the tree reverts applied blocks like a branch switch does, and
// reports them to the unwind hook.
func TestRealignReportsTheRevertedBlocks(t *testing.T) {
	c := buildCupChain(t, 8)
	behind := *c
	behind.blocks = c.blocks[:5]
	low := cupOpen(t, filepath.Join(t.TempDir(), "low"), c)
	cupSerial(t, low, &behind, 0)
	ahead := *c
	ahead.blocks = c.blocks[:7]
	n := cupOpen(t, filepath.Join(t.TempDir(), "n"), c)
	cupSerial(t, n, &ahead, 0)

	var got []types.Hash
	n.bc.SetUnwoundHook(func(h []types.Hash) {
		if num, _ := cupApplied(t, n); num != 5 {
			t.Errorf("reported with the marker at %d", num)
		}
		got = append(got, h...)
	})
	n.bc.SetQMDBRootComputer(low.bc.qmdbRootComputer) // the tree is at 5, the marker at 7
	if err := n.bc.ensureQMDBTreeAtParent(c.blocks[7]); err == nil {
		t.Fatal("no realign")
	}
	if want := []types.Hash{c.blocks[6].Hash(), c.blocks[5].Hash()}; !slices.Equal(got, want) {
		t.Fatalf("reported %x, want %x", got, want)
	}
}
