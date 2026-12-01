// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"github.com/holiman/uint256"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// chainAnchor builds an anchor with headers top..low (highest first).
func chainAnchor(top, low uint64) *Anchor {
	a := &Anchor{}
	for n := top; ; n-- {
		a.Headers = append(a.Headers, &block.Header{Number: uint256.NewInt(n), ParentHash: types.Hash{byte(n)}})
		if n == low {
			break
		}
	}
	return a
}

func TestAnchorLow(t *testing.T) {
	for pivot, want := range map[uint64]uint64{1: 1, 5: 1, 255: 1, 256: 1, 257: 2, 1000: 745} {
		if got := AnchorLow(pivot); got != want {
			t.Fatalf("AnchorLow(%d) = %d, want %d", pivot, got, want)
		}
	}
}

func TestCheckAnchorShape(t *testing.T) {
	cases := []struct {
		name       string
		pivot      uint64
		top, low   uint64
		wantErrSub string
	}{
		{"small-pivot-ok", 6, 7, 1, ""},
		{"pivot-256-ok", 256, 257, 1, ""},
		{"pivot-257-ok", 257, 258, 2, ""},
		{"large-pivot-ok", 1000, 1001, 745, ""},
		{"top-is-P+256-ok", 1000, 1256, 745, ""},
		{"qc-names-P", 6, 6, 1, "must name a block in 7..262"},
		{"qc-names-P+257", 6, 263, 1, "must name a block in 7..262"},
		{"qc-names-P+257-large", 1000, 1257, 745, "must name a block in 1001..1256"},
		{"short-chain", 1000, 1001, 746, "exactly max(P-255, 1) = 745"},
		{"long-chain", 1000, 1001, 744, "exactly max(P-255, 1) = 745"},
		{"short-chain-small-pivot", 6, 7, 2, "exactly max(P-255, 1) = 1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := checkAnchorShape(chainAnchor(c.top, c.low), c.pivot, 1)
			if c.wantErrSub == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErrSub) {
				t.Fatalf("got %v, want an error containing %q", err, c.wantErrSub)
			}
		})
	}
}
