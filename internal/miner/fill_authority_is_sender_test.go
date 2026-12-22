// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
)

// Cross-tx authority rule: tx A (type-4, sender S1, authority S2) and tx B
// (sender S2) cannot share a block. The builder takes the better-paying one
// and refuses the other (no block the vote check refuses), and the refused
// one is not starved: it is includable in the next build once the other is
// out of the pending set. Both orders of priority are covered.
func TestFillProfile1AuthorityIsSenderNoStarvation(t *testing.T) {
	to := types.Address{0xbe, 0xef}
	for _, tc := range []struct {
		name         string
		aTip, bTip   uint64
		first, other int // sender indices: tx A is S0's, tx B is S1's
	}{
		{"setcode pays more", 9, 1, 0, 1},
		{"authority sender pays more", 1, 9, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTwoDimFixture(t, 2)
			a := d.signSetCode(t, 0, 0, tc.aTip, 1_000_000, to, uint256.NewInt(0), 1_000, transaction.AuthorizationList{d.signAuth(t, d.keys[1], 0)})
			b := d.sign(t, 1, 0, tc.bTip, 21_000, &to, nil)
			both := map[types.Address][]*transaction.Transaction{
				d.addr[0]: {a},
				d.addr[1]: {b},
			}
			env := d.fill(t, both)
			if d.voteErr != nil {
				t.Fatalf("built block fails the vote check: %v", d.voteErr)
			}
			// candidatesScanned is what the pool handed the build (both
			// transactions), however many the build included.
			if d.tl.PendingTxCount != 2 || d.tl.BundleTxCount != 0 {
				t.Fatalf("timeline: scanned %d bundle %d, want 2 and 0", d.tl.PendingTxCount, d.tl.BundleTxCount)
			}
			if len(env.txs) != 1 {
				t.Fatalf("build 1 included %d txs, want exactly 1", len(env.txs))
			}
			got := *env.txs[0].From()
			if got != d.addr[tc.first] {
				t.Fatalf("build 1 included sender %x, want %x", got[:4], d.addr[tc.first][:4])
			}
			// Next build: the first is out of the pending set; the other
			// must be includable on its own.
			rest := map[types.Address][]*transaction.Transaction{}
			if tc.other == 0 {
				rest[d.addr[0]] = []*transaction.Transaction{a}
			} else {
				rest[d.addr[1]] = []*transaction.Transaction{b}
			}
			env2 := d.fill(t, rest)
			if d.voteErr != nil {
				t.Fatalf("build 2 fails the vote check: %v", d.voteErr)
			}
			if len(env2.txs) != 1 || *env2.txs[0].From() != d.addr[tc.other] {
				t.Fatalf("build 2 included %d txs, want the refused one (sender %x)", len(env2.txs), d.addr[tc.other][:4])
			}
		})
	}
}
