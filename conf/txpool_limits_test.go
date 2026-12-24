// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package conf

import "testing"

func TestTxPoolLimitDefaults(t *testing.T) {
	limits := func(c TxPoolConfig) [6]uint64 {
		return [6]uint64{c.AccountSlots, c.GlobalSlots, c.AccountQueue, c.GlobalQueue, c.PendingBytes, c.QueueBytes}
	}
	fill := func(profile1 bool, given [6]uint64) [6]uint64 {
		c := DefaultTxPoolConfig()
		c.ClearLimits()
		c.AccountSlots, c.GlobalSlots, c.AccountQueue, c.GlobalQueue = given[0], given[1], given[2], given[3]
		c.PendingBytes, c.QueueBytes = given[4], given[5]
		c.FillLimits(profile1)
		return limits(c)
	}
	d := limits(DefaultTxPoolConfig())
	for name, c := range map[string]struct {
		profile1    bool
		given, want [6]uint64
	}{
		"other chains":         {false, [6]uint64{}, d},
		"profile 1":            {true, [6]uint64{}, [6]uint64{16, 16384, 1024, 8192, 64 << 20, 64 << 20}},
		"given wins":           {true, [6]uint64{1, 2, 3, 4, 5, 6}, [6]uint64{1, 2, 3, 4, 5, 6}},
		"given partly":         {true, [6]uint64{0, 9, 0, 0, 0, 7}, [6]uint64{16, 9, 1024, 8192, 64 << 20, 7}},
		"old numbers as given": {true, d, [6]uint64{d[0], d[1], d[2], d[3], 64 << 20, 64 << 20}},
	} {
		if got := fill(c.profile1, c.given); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}
