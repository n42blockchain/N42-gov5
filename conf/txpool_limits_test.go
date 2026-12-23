// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package conf

import "testing"

func TestTxPoolLimitDefaults(t *testing.T) {
	limits := func(c TxPoolConfig) [4]uint64 {
		return [4]uint64{c.AccountSlots, c.GlobalSlots, c.AccountQueue, c.GlobalQueue}
	}
	fill := func(profile1 bool, given [4]uint64) [4]uint64 {
		c := DefaultTxPoolConfig()
		c.ClearLimits()
		c.AccountSlots, c.GlobalSlots, c.AccountQueue, c.GlobalQueue = given[0], given[1], given[2], given[3]
		c.FillLimits(profile1)
		return limits(c)
	}
	d := limits(DefaultTxPoolConfig())
	for name, c := range map[string]struct {
		profile1    bool
		given, want [4]uint64
	}{
		"other chains":         {false, [4]uint64{}, d},
		"profile 1":            {true, [4]uint64{}, [4]uint64{16, 8192, 1024, 8192}},
		"given wins":           {true, [4]uint64{1, 2, 3, 4}, [4]uint64{1, 2, 3, 4}},
		"given partly":         {true, [4]uint64{0, 9, 0, 0}, [4]uint64{16, 9, 1024, 8192}},
		"old numbers as given": {true, d, d},
	} {
		if got := fill(c.profile1, c.given); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}
