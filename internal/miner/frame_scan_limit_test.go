// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"slices"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/frame/store"
)

// TestPickScanLimitNotHitIdentical: with N42_FRAME_SCAN_FAST and a snapshot
// limit above the uncommitted count, the pick (hashes, gas, tx count, held
// gateways, cap flag) is identical to the unbounded pick; with the limit
// below the frames the pick needs, it is a prefix of it.
func TestPickScanLimitNotHitIdentical(t *testing.T) {
	defer func(prev time.Duration) { frameReadyGrace = prev }(frameReadyGrace)
	frameReadyGrace = time.Hour
	defer func(prev bool) { frameReadyPick = prev }(frameReadyPick)
	frameReadyPick = true
	defer func(prev bool) { frameFillHeld = prev }(frameFillHeld)
	frameFillHeld = false
	defer store.SetScanFastForTest(true)()

	st, rec, arrival, _, _ := heldStore(t, time.Hour)
	_ = rec // the recoverer is never started: nothing recovers behind the test's back
	pick := func() framePick { return pickFrames(st, nil, types.Address{}, 1<<62, 1024) }
	off := pick()
	if len(off.hashes) == 0 {
		t.Fatal("empty pick")
	}
	restore := store.SetScanLimitForTest(len(arrival) + 100)
	on := pick()
	restore()
	if !slices.Equal(on.hashes, off.hashes) || on.gas != off.gas || on.txs != off.txs || on.held != off.held || on.capped != off.capped {
		t.Fatalf("limit not hit changed the pick: %d/%d frames gas %d/%d txs %d/%d held %d/%d",
			len(on.hashes), len(off.hashes), on.gas, off.gas, on.txs, off.txs, on.held, off.held)
	}
	restore = store.SetScanLimitForTest(3)
	short := pick()
	restore()
	if len(short.hashes) > len(off.hashes) || !slices.Equal(short.hashes, off.hashes[:len(short.hashes)]) {
		t.Fatalf("bounded pick %d frames is not a prefix of the full pick %d", len(short.hashes), len(off.hashes))
	}
}
