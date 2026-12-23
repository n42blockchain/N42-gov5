// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"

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
