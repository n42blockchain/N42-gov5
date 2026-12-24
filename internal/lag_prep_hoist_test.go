// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/state"
)

// TestLagWriterPrepFromHoistSameRows runs the chain of
// TestLagWriterEarlyPrepSameRows (one injected write failure included) with the
// preparation started in the root, packed changes and no plain account rows,
// with and without the preparation from the hoist's look-ups. The new way must
// have been taken beside the root, and every table must have the same rows.
func TestLagWriterPrepFromHoistSameRows(t *testing.T) {
	defer r68aWideFlags()()
	defer state.SetHistoryIndexDeferredForTest(true)()
	defer state.SetPrepDeferLoadsForTest(true)()
	defer changeset.SetPackedForTest(true)()
	skipped := modules.PlainAccountWriteSkipped()
	modules.SetPlainAccountWriteSkipped(true)
	defer modules.SetPlainAccountWriteSkipped(skipped)
	defer SetLagWriteAsyncForTest(true)()
	defer SetLagWritePrepareForTest(true)()
	defer SetLagWriteEarlyPrepForTest(true)()
	defer SetLagWriteEarlyPrepDelayForTest(false, 0)()
	lagWriteBeforeCommitForTest = func(uint64) error {
		time.Sleep(30 * time.Millisecond)
		return nil
	}
	defer func() { lagWriteBeforeCommitForTest = nil }()

	var mu sync.Mutex
	early := 0
	blockWritePhasesHook = func(_ uint64, ph blockWritePhases) {
		mu.Lock()
		defer mu.Unlock()
		if ph.PrepEarly && ph.PrepSharded {
			early++
		}
	}
	defer func() { blockWritePhasesHook = nil }()

	run := func(on bool) map[string]string {
		defer state.SetPrepMarkLiveForTest(on)()
		defer state.SetPrepFromHoistForTest(on)()
		mu.Lock()
		early = 0
		mu.Unlock()
		used0, old0 := state.PrepFromHoistStats()
		tables := r68aRunTables(t)
		used, old := state.PrepFromHoistStats()
		mu.Lock()
		defer mu.Unlock()
		t.Logf("from the hoist=%v: %d preparations from it, %d the old way, %d early and sharded", on, used-used0, old-old0, early)
		require.GreaterOrEqual(t, early, 8, "sharded preparations started in the root")
		if on {
			require.GreaterOrEqual(t, used-used0, uint64(8), "preparations from the hoist's look-ups")
		} else {
			require.Equal(t, used0, used)
		}
		require.NotEmpty(t, tables)
		return tables
	}
	want := run(false)
	got := run(true)
	requireSameDumps(t, want, got, "preparation from the hoist")
}
