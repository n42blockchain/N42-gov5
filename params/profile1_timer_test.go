package params

import (
	"math"
	"testing"
)

func TestProfile1EffectiveTimeoutsMs(t *testing.T) {
	cases := []struct {
		name                string
		base, max, interval uint64
		wantBase, wantMax   uint64
	}{
		{"chain94", 6000, 30000, 8000, 12000, 60000},
		{"base above floor", 20000, 30000, 8000, 20000, 100000},
		{"max above 5x", 12000, 90000, 8000, 12000, 90000},
		{"odd interval rounds up", 1, 1, 7, 11, 55},
		{"interval 1", 1, 1, 1, 2, 10},
		{"interval 0 keeps genesis", 6000, 30000, 0, 6000, 30000},
		{"base equals floor", 12000, 60000, 8000, 12000, 60000},
		{"interval saturates", 1, 1, math.MaxUint64, math.MaxUint64, math.MaxUint64},
		{"5x saturates", math.MaxUint64 / 4, 1, 0, math.MaxUint64 / 4, math.MaxUint64},
	}
	for _, c := range cases {
		gb, gm := Profile1EffectiveTimeoutsMs(c.base, c.max, c.interval)
		if gb != c.wantBase || gm != c.wantMax {
			t.Errorf("%s: (%d,%d,%d) = (%d,%d), want (%d,%d)", c.name, c.base, c.max, c.interval, gb, gm, c.wantBase, c.wantMax)
		}
	}
}

func TestHotStuffTimeoutsMsProfile1UsesEffectiveValues(t *testing.T) {
	c := &ChainConfig{N42Profile: N42Profile1, HotStuff: &HotStuffConfig{BaseTimeoutMs: 6000, MaxTimeoutMs: 30000, BlockIntervalMs: 8000,
		BaseTimeout: 1, MaxTimeout: 2}}
	if b, m := c.HotStuffTimeoutsMs(); b != 12000 || m != 60000 {
		t.Fatalf("Profile 1 timeouts = (%d,%d), want (12000,60000)", b, m)
	}
	legacy := &ChainConfig{HotStuff: &HotStuffConfig{BaseTimeout: 60000, MaxTimeout: 120000, BaseTimeoutMs: 6000, MaxTimeoutMs: 30000, BlockIntervalMs: 8000}}
	if b, m := legacy.HotStuffTimeoutsMs(); b != 60000 || m != 120000 {
		t.Fatalf("legacy timeouts = (%d,%d), want (60000,120000)", b, m)
	}
}
