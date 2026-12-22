// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
)

// waitPrepStartedForTest holds an ahead run before its claim while its
// block's preparation is still waiting to start.
func waitPrepStartedForTest(bc *BlockChain, child *block.Block) {
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Microsecond) {
		bc.aheadPreps.mu.Lock()
		pr := bc.aheadPreps.m[child.Hash()]
		bc.aheadPreps.mu.Unlock()
		if pr == nil || pr.state.Load() != prepPending {
			return
		}
	}
}

// TestOwnBlockPrep (N42_OWN_BLOCK_PREP): the harness queues every block as a
// leader queues its own sealed blocks. Off, no block is prepared before its
// run; on, every block's preparation starts at the seal and the ahead runs
// adopt it. Each block must equal the serial chain's (the harness), and both
// chains must end with the same rows in every table; with early snapshots
// and the base prefill's cut claims as on the fleet too.
func TestOwnBlockPrep(t *testing.T) {
	for _, fleet := range []bool{false, true} {
		name := "plain"
		if fleet {
			name = "earlySnapshot"
		}
		t.Run(name, func(t *testing.T) {
			defer SetAheadPrepForTest(true)()
			defer SetLagWriteAsyncForTest(true)()
			defer SetLagWritePrepareForTest(true)()
			if fleet {
				defer SetLagEarlySnapshotForTest(true)()
				defer SetLagEarlyPrefillForTest(true)()
				defer SetAheadPreEarlyForTest(true)()
				defer SetAheadKeysCutForTest(true)()
				defer SetAheadPrepScanForTest(true)()
				lagPipeAheadClaimedForTest = waitOwnChildForTest
				defer func() { lagPipeAheadClaimedForTest = nil }()
			}
			// The claim drops a preparation that has not started. With sealed
			// arrivals the run is claimed right after the seal, so without
			// this wait the scheduler decides whether one is ever adopted.
			lagPipeBeforeClaimForTest = waitPrepStartedForTest
			defer func() { lagPipeBeforeClaimForTest = nil }()
			run := func(on bool) map[string]string {
				defer SetOwnBlockPrepForTest(on)()
				o0, h0 := ownBlockPreps.Load(), aheadPrepHits.Load()
				tables := r69aRunTables(t, arrivalSealed, nil)
				preps, hits := ownBlockPreps.Load()-o0, aheadPrepHits.Load()-h0
				t.Logf("ownPrep=%v: prepared at the seal %d, runs that adopted a preparation %d", on, preps, hits)
				if on {
					require.NotZero(t, preps, "no block prepared at its seal")
					require.NotZero(t, hits, "no ahead run adopted a preparation")
				} else {
					require.Zero(t, preps)
					require.Zero(t, hits, "a sealed block was prepared with the switch off")
				}
				return tables
			}
			want := run(false)
			got := run(true)
			requireSameDumps(t, want, got, "own block prep")
		})
	}
}
