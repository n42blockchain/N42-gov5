// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"os"
	"sort"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

// The cost of the includability check in the fill loop: a full 480M block
// of 21k-gas transfers (22,857 of 24,000 pending from 2,000 senders), the
// fill timed with and without the check. Opt-in (N42_TEST_FILL_TIMING=1).
func TestFillProfile1IncludabilityTiming(t *testing.T) {
	if os.Getenv("N42_TEST_FILL_TIMING") != "1" {
		t.Skip("set N42_TEST_FILL_TIMING=1")
	}
	const senders, perSender, rounds = 2_000, 12, 5
	balances := make([]string, senders)
	for i := range balances {
		balances[i] = "0xd3c21bcecceda1000000"
	}
	d := newTwoDimFixtureBalances(t, balances)
	// Lift the byte bound so gas, not wire size, fills the block.
	d.f.Config.HotStuff = &params.HotStuffConfig{MaxBlockBytes: 64 << 20}
	w := mnTNewIdleWorker(t, d.f, &mnTStubTxsPool{})
	w.setCoinbase(d.f.Coinbase)
	poolSigner := transaction.LatestSignerForChainID(d.f.Config.ChainID)
	pending := map[types.Address][]*transaction.Transaction{}
	for i := 0; i < senders; i++ {
		to := types.Address{0xbe, 0xef, byte(i), byte(i >> 8)}
		for n := 0; n < perSender; n++ {
			tx := d.signTx(t, i, uint64(n), 1+uint64(i%7), 21_000, &to, uint256.NewInt(1), 1_000, nil)
			// As the pool does on admission.
			if _, err := transaction.Sender(poolSigner, tx); err != nil {
				t.Fatal(err)
			}
			pending[d.addr[i]] = append(pending[d.addr[i]], tx)
		}
	}
	measure := func(off bool) (time.Duration, int) {
		fillIncludabilityOff = off
		defer func() { fillIncludabilityOff = false }()
		var ds []time.Duration
		var n int
		for r := 0; r < rounds; r++ {
			cp := make(map[types.Address][]*transaction.Transaction, len(pending))
			for a, l := range pending {
				cp[a] = l
			}
			built, soundErr, _, _, dur := d.propFillTimed(t, w, cp)
			ds = append(ds, dur)
			n = len(built)
			if !off && soundErr != nil {
				t.Fatalf("vote check: %v", soundErr)
			}
		}
		sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
		return ds[len(ds)/2], n
	}
	measure(false) // warm caches
	offD, offN := measure(true)
	onD, onN := measure(false)
	t.Logf("fill of %d txs: without check %v (%d txs), with check %v; +%v (%.1f%%)",
		onN, offD, offN, onD, onD-offD, 100*float64(onD-offD)/float64(offD))
}
