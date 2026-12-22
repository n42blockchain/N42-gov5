// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package u256

import (
	"testing"

	"github.com/holiman/uint256"
)

func TestSatAdd(t *testing.T) {
	max := new(uint256.Int).SetAllOne()
	maxMinus1 := new(uint256.Int).SubUint64(max, 1)
	cases := []struct {
		x, y, want *uint256.Int
	}{
		{uint256.NewInt(1), uint256.NewInt(2), uint256.NewInt(3)},
		{maxMinus1, uint256.NewInt(1), max},
		{maxMinus1, uint256.NewInt(5), max},
		{max, max, max},
		{max, uint256.NewInt(0), max},
	}
	for i, c := range cases {
		// Aliased destination, as the balance call sites use it.
		z := c.x.Clone()
		if got := SatAdd(z, z, c.y); !got.Eq(c.want) {
			t.Fatalf("case %d: got %s want %s", i, got.Hex(), c.want.Hex())
		}
		if got := SatAdd(new(uint256.Int), c.x, c.y); !got.Eq(c.want) {
			t.Fatalf("case %d (fresh z): got %s want %s", i, got.Hex(), c.want.Hex())
		}
	}
}

// The benchmarks accumulate into z (a balance credited b.N times), so the
// add is a loop-carried dependency the compiler cannot hoist.
func BenchmarkAdd(b *testing.B) {
	y := uint256.NewInt(21_000 * 1_000_000_000)
	z := uint256.NewInt(1_000_000_000_000_000_000)
	for i := 0; i < b.N; i++ {
		z.Add(z, y)
	}
	benchSink = z
}

func BenchmarkSatAdd(b *testing.B) {
	y := uint256.NewInt(21_000 * 1_000_000_000)
	z := uint256.NewInt(1_000_000_000_000_000_000)
	for i := 0; i < b.N; i++ {
		SatAdd(z, z, y)
	}
	benchSink = z
}

var benchSink *uint256.Int
