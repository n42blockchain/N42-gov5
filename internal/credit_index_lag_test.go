// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/internal/parallel"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// TestLagCreditIndexSameRows runs the ordered-writer pipeline harness (every
// block ahead of its parent's write, one injected write failure, each result
// compared with the serial chain's) on blocks of 8,500 transfers to as many
// accounts, under the switches of the benchmark legs, with the credits in the
// root's map and in the index. The children run on their parent's complete
// post-state (hook), or begin on its early snapshot and change over to the
// complete one (early). Every table must end with the same rows, receipts, undo
// records and tree included, and the children must have read through the index.
func TestLagCreditIndexSameRows(t *testing.T) {
	if testing.Short() {
		t.Skip("big blocks")
	}
	for _, es := range []bool{false, true} {
		name := "hook"
		if es {
			name = "early"
		}
		t.Run(name, func(t *testing.T) {
			defer r68aWideFlags()()
			defer state.SetHistoryIndexDeferredForTest(true)()
			defer state.SetPrepDeferLoadsForTest(true)()
			defer state.SetPrepMarkLiveForTest(true)()
			defer state.SetPrepFromHoistForTest(true)()
			defer changeset.SetPackedForTest(true)()
			skipped := modules.PlainAccountWriteSkipped()
			modules.SetPlainAccountWriteSkipped(true)
			defer modules.SetPlainAccountWriteSkipped(skipped)
			defer commitment.SetRootOpsUnlockedForTest("on")()
			defer commitment.SetRootOpsWorkersForTest(16)()
			defer parallel.SetExecLeanForTest(true)()
			defer SetLagWriteAsyncForTest(true)()
			defer SetLagWritePrepareForTest(true)()
			defer SetLagWriteEarlyPrepForTest(true)()
			defer SetLagWriteEarlyPrepDelayForTest(false, 0)()
			defer SetLagHandoffLeanForTest(true)()
			defer SetLagEarlyPublishForTest(true)()
			defer SetLagResultEarlyForTest(true)()
			defer SetAheadPrepForTest(true)()
			lagWriteBeforeCommitForTest = func(uint64) error {
				time.Sleep(30 * time.Millisecond)
				return nil
			}
			defer func() { lagWriteBeforeCommitForTest = nil }()
			arrival := arrivalBeforeSnapshot
			if es {
				arrival = arrivalAny
				defer SetLagEarlySnapshotForTest(true)()
				defer SetLagEarlyRetryForTest(true)()
				lagPipeDeferDepthForTest = 3
				defer func() { lagPipeDeferDepthForTest = 0 }()
				lagPipeAheadClaimedForTest = waitOwnChildForTest
				defer func() { lagPipeAheadClaimedForTest = nil }()
			}
			run := func(on bool) map[string]string {
				defer state.SetPrehookCreditIndexForTest(on)()
				var tables map[string]string
				lagPipeTablesSinkForTest = func(piped *lagChain) { tables = dumpTables(t, piped.db) }
				defer func() { lagPipeTablesSinkForTest = nil }()
				var early uint64
				lagPipeEngineDoneForTest = func(lc *lagChain) { early = lc.bc.lagPipe.earlyStats.used.Load() }
				defer func() { lagPipeEngineDoneForTest = nil }()
				taken0, refused0 := state.CreditIndexStats()
				_, idx0, _ := state.CreditIndexReads()
				testLagPipelineAheadEngine(t, false, arrival, true)
				taken, refused := state.CreditIndexStats()
				live, idx, base := state.CreditIndexReads()
				t.Logf("index=%v: %d roots on the index, %d reads answered by it (since start: map %d, neither %d), %d children began early",
					on, taken-taken0, idx-idx0, live, base, early)
				require.Zero(t, refused-refused0)
				if es {
					require.NotZero(t, early, "no child began on an early snapshot")
				}
				if on {
					// The serial chain does not detach its credits.
					require.GreaterOrEqual(t, taken-taken0, uint64(11), "roots on the index")
					require.NotZero(t, idx-idx0, "no child read through the index")
				} else {
					require.Equal(t, taken0, taken)
				}
				require.NotEmpty(t, tables)
				return tables
			}
			want := run(false)
			got := run(true)
			requireSameDumps(t, want, got, "credit index")
		})
	}
}
