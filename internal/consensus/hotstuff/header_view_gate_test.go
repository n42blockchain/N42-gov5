// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

func gateHeader(t *testing.T, view ViewNumber, qc *QuorumCertificate) *block.Header {
	t.Helper()
	extra, err := buildHeaderExtra(view, qc)
	if err != nil {
		t.Fatal(err)
	}
	return &block.Header{Number: uint256.NewInt(7), Extra: extra}
}

// Rule 5e (iii): a faulty leader that sends blocks of ever higher views raises
// the floor of an abstaining member by at most the window, not by the window
// each time, and only a valid QC in the header leads further.
func TestUnaskedViewLimit(t *testing.T) {
	n, db := newLostNet(t), memdb.NewTestDB(t)
	if err := n.start(1, db, nil); err != nil {
		t.Fatal(err)
	}
	e := n.engines[1]
	s := &Service{engine: &HotStuff{engine: e}, db: db, ctx: context.Background()}
	own := uint64(e.CurrentView())
	admitted := func(h *block.Header) bool {
		v, ok := s.HeaderView(h)
		if !ok {
			t.Fatal("no view in a profile-1 header")
		}
		return v <= s.UnaskedViewLimit(h)
	}
	highest := uint64(0)
	for v := ViewNumber(1); v < 500; v++ { // each block is stored if admitted
		if h := gateHeader(t, v, nil); admitted(h) {
			highest = uint64(v)
			storeHeader(t, s, uint64(v), v, byte(v))
		}
	}
	if highest != own+unaskedViewWindow {
		t.Fatalf("own view %d: blocks up to view %d admitted, want %d", own, highest, own+unaskedViewWindow)
	}
	good := p1CommitQC(t, n.setup, p1TestIdentity, 300, n.blocks["A"])
	prepare := p1VoteQC(t, n.setup, p1TestIdentity, 300, n.blocks["A"]) // no header carries one
	later := p1CommitQC(t, n.setup, p1TestIdentity, 301, n.blocks["A"])
	bad := good
	bad.BlockHash = types.Hash{0x66}
	for _, c := range []struct {
		view ViewNumber
		qc   *QuorumCertificate
		want bool
	}{{301, &good, true}, {351, &good, true}, {352, &good, false}, {301, &bad, false}, {301, &prepare, false}, {301, &later, false}, {302, &later, true}} {
		if got := admitted(gateHeader(t, c.view, c.qc)); got != c.want {
			t.Fatalf("view %d, QC of block %x: admitted %v, want %v", c.view, c.qc.BlockHash[:2], got, c.want)
		}
	}
	// A header without a readable view, or with view 0, is never admitted.
	short := gateHeader(t, 10, nil)
	short.Extra = short.Extra[:len(short.Extra)-1]
	for name, h := range map[string]*block.Header{
		"view 0": gateHeader(t, 0, nil), "no extra": {Number: uint256.NewInt(7)}, "short": short,
		"number 0": {Number: uint256.NewInt(0)}, "no number": {},
	} {
		if admitted(h) {
			t.Errorf("%s: admitted", name)
		}
	}
	if e.CurrentView() != ViewNumber(own) {
		t.Fatal("a header moved the view")
	}
}

// TestStaleViewLimit: a block is passed on down to 16 views below the last commit.
func TestStaleViewLimit(t *testing.T) {
	for committed, want := range map[ViewNumber]uint64{0: 0, 16: 0, 17: 1, 100: 84, math.MaxUint64: math.MaxUint64 - 16} {
		if got := staleViewLimit(committed); got != want {
			t.Fatalf("commit of view %d: limit %d, want %d", committed, got, want)
		}
	}
}

// The window of the block topic follows the view and the commit of the engine
// and is read while the engine works.
func TestGossipViewWindowTakesNoLock(t *testing.T) {
	n := newRepeatNode(t, newTestSetup(t, 4), 0, "n")
	h := gateHeader(t, 7, nil)
	n.e.mu.Lock()
	defer n.e.mu.Unlock()
	if err := n.e.advanceToView(200); err != nil {
		t.Fatal(err)
	}
	n.e.roundState.Commit(QuorumCertificate{View: 198, BlockHash: types.Hash{1}})
	got := make(chan [4]uint64, 1)
	go func() {
		low, sure, high := n.s.GossipViewWindow(h)
		got <- [4]uint64{low, sure, high, n.s.UnaskedViewLimit(h)}
	}()
	select {
	case w := <-got:
		if w != [4]uint64{198 - staleViewWindow, 200 + unaskedViewWindow, 200 + unaskedViewWindow, 200 + unaskedViewWindow} {
			t.Fatalf("window %v", w)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the window waits for the engine")
	}
}

// Without its certificate a header has the window above this member's view, with
// one, right or not, the window above that.
func TestGossipViewWindowByCertificate(t *testing.T) {
	setup := newTestSetup(t, 4)
	n := newRepeatNode(t, setup, 0, "n")
	view := uint64(n.e.CurrentView())
	qc := p1CommitQC(t, setup, p1TestIdentity, ViewNumber(view)+100, types.Hash{1})
	qc.BlockHash = types.Hash{2}
	h := gateHeader(t, ViewNumber(view)+101, &qc)
	if _, sure, high := n.s.GossipViewWindow(h); sure != view+unaskedViewWindow || high != view+101+unaskedViewWindow {
		t.Fatalf("window up to %d, %d by the certificate", sure, high)
	}
	if l := n.s.UnaskedViewLimit(h); l != view+unaskedViewWindow {
		t.Fatalf("limit %d by a wrong certificate", l)
	}
}

func TestLeaderIndex(t *testing.T) {
	p, f := namesFixture(t, &followerChain{})
	p.hs.config.LeaderTenure = 8
	s := &Service{engine: p.hs}
	for view, want := range map[uint64]int{1: 0, 7: 0, 8: 1, 15: 1, 16: 2, 8 * uint64(len(p.sks)): 0} {
		for _, c := range []interface{ LeaderIndex(uint64) (int, bool) }{s, f} {
			if i, ok := c.LeaderIndex(view); !ok || i != want {
				t.Errorf("%T, view %d: %d, %v", c, view, i, ok)
			}
		}
	}
	p.cfg.N42Profile = 0
	if _, ok := s.LeaderIndex(1); ok {
		t.Error("a leader outside profile 1")
	}
}
