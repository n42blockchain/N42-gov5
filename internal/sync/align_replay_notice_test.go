// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"errors"
	"slices"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	comtypes "github.com/n42blockchain/N42/common/types"
)

type replayNotices struct {
	*fakeAnchorVerifier
	got []comtypes.Hash
}

func (r *replayNotices) NotifyBlockImported(h, _ comtypes.Hash) {
	r.got = append(r.got, h)
}

// strictHarnessChain takes a block only on an applied parent, like the chain.
type strictHarnessChain struct{ *harnessChain }

func (c strictHarnessChain) InsertChainAuthorized(blocks []block.IBlock) (int, error) {
	for i, b := range blocks {
		if !c.HasAppliedBlock(b.ParentHash(), 0) && !c.HasAppliedBlock(b.Hash(), 0) {
			return i, errors.New("parent not applied")
		}
		if _, err := c.harnessChain.InsertChainAuthorized([]block.IBlock{b}); err != nil {
			return i, err
		}
	}
	return len(blocks), nil
}

// A chain-align replay that stops short of its target has moved the applied
// head all the same: the engine is told of the last block it applied, and of
// none that it did not.
func TestAlignReplayStoppedShortNotifiesItsLastBlock(t *testing.T) {
	base := harnessBlock(comtypes.Hash{0x01}, 1, 1)
	loser := harnessExtend(base, 2, 2)
	win := harnessExtend(base, 4, 3)
	for stop, want := range map[int][]comtypes.Hash{
		0: {base.Hash()}, // the first of the branch does not execute
		1: {win[0].Hash()},
		2: {win[1].Hash()},
		3: {win[2].Hash()}, // all of them execute
	} {
		c := newHarnessChain(base, loser[0])
		for _, b := range win {
			c.store(b)
		}
		if stop < len(win) {
			c.refuse = win[stop].Hash()
		}
		n := newHarnessNet(t, c)
		n.svc.cfg.chain = strictHarnessChain{c}
		got := &replayNotices{fakeAnchorVerifier: &fakeAnchorVerifier{}}
		n.svc.cfg.blockImportNotifier = got
		n.svc.alignAndImport(win[2], 0)
		if !slices.Equal(got.got, want) {
			t.Fatalf("stop %d: notified %x, want %x", stop, got.got, want)
		}
	}
}
