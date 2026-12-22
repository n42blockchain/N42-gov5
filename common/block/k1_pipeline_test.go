// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package block

import "testing"

// TestK1PipelineApplies: the switch acts only at depth 1 with the vote on
// availability, and changes nothing about LagMode or the per-height depth.
func TestK1PipelineApplies(t *testing.T) {
	for _, c := range []struct {
		on, avail bool
		k         int
		want, lag bool
	}{
		{false, true, 1, false, false},
		{true, true, 1, true, true},
		{true, false, 1, false, false},
		{true, true, 2, false, true},
		{true, true, 3, false, true},
		{false, true, 3, false, true},
	} {
		func() {
			defer SetK1PipelineForTest(c.on)()
			defer SetVoteOnAvailabilityForTest(c.avail)()
			defer SetDeferredDepthForTest(c.k, 0)()
			if got := K1Pipeline(); got != c.want {
				t.Errorf("%+v: K1Pipeline %v", c, got)
			}
			if got := LagBuild(); got != c.lag {
				t.Errorf("%+v: LagBuild %v", c, got)
			}
			if LagMode() != (c.k > 1) || DeferredDepthAt(7) != c.k {
				t.Errorf("%+v: the switch moved the depth rule", c)
			}
		}()
	}
}
