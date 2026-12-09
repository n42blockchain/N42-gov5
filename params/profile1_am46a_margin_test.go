package params

import (
	"math"
	"math/big"
	"math/rand"
	"testing"
)

// am46aMarginRef is m(c) = min(T, ceil(T*I/(2*base))) in big integers
// (base > 0).
func am46aMarginRef(t, i, b uint64) uint64 {
	if i == 0 {
		return 0
	}
	x := new(big.Int).Mul(new(big.Int).SetUint64(t), new(big.Int).SetUint64(i))
	d := new(big.Int).Mul(new(big.Int).SetUint64(b), big.NewInt(2))
	x.Add(x, d).Sub(x, big.NewInt(1))
	q := x.Quo(x, d)
	if !q.IsUint64() || q.Uint64() > t {
		return t
	}
	return q.Uint64()
}

// TestProfile1AM46aMargin covers m(c): ceil rounding, the cap at
// timeout(c), I = 0 and extreme values (no overflow).
func TestProfile1AM46aMargin(t *testing.T) {
	const max = math.MaxUint64
	cases := []struct {
		name          string
		tMs, iv, base uint64
		want          uint64
	}{
		{"G6 c=0: 6000*8000/12000", 6000, 8000, 6000, 4000},
		{"G6 timeout 30 s", 30000, 8000, 6000, 20000},
		{"G12 c=0", 12000, 8000, 12000, 4000},
		{"ceil 7001: 6000*7001/12000 = 3500.5", 6000, 7001, 6000, 3501},
		{"ceil, remainder 1", 1, 1, 6000, 1},
		{"exact, no rounding", 3, 4000, 6000, 1},
		{"base below I/2: capped at T", 3000, 8000, 3000, 3000},
		{"base = I/2: capped at T", 4000, 8000, 4000, 4000},
		{"base = I/2 + 1: just below T", 4001, 8000, 4001, 4000},
		{"I = 0", 6000, 0, 6000, 0},
		{"T = 0", 0, 8000, 6000, 0},
		{"base = 0: capped at T", 6000, 8000, 0, 6000},
		{"T max, I 8000, base 6000 (exact 2/3)", max, 8000, 6000, max / 3 * 2},
		{"T max, I max, base max (product 2^128 range)", max, max, max, 1 << 63},
		{"T max, I max-1, base max", max, max - 1, max, am46aMarginRef(max, max-1, max)},
		{"base above 2^63", 1 << 62, 1 << 63, 1<<63 + 1, am46aMarginRef(1<<62, 1<<63, 1<<63+1)},
		{"base exactly 2^63", max, 1<<63 + 5, 1 << 63, am46aMarginRef(max, 1<<63+5, 1<<63)},
		{"base max, I 1", max, 1, max, 1},
	}
	for _, c := range cases {
		if got := Profile1MarginMs(c.tMs, c.iv, c.base); got != c.want {
			t.Errorf("%s: m = %d, want %d", c.name, got, c.want)
		}
		if c.base > 0 {
			if ref := am46aMarginRef(c.tMs, c.iv, c.base); ref != c.want {
				t.Errorf("%s: case want %d disagrees with the reference %d", c.name, c.want, ref)
			}
		}
	}
}

// TestProfile1AM46aMarginRandom compares m(c) with the big-integer
// reference over random inputs of every magnitude.
func TestProfile1AM46aMarginRandom(t *testing.T) {
	rng := rand.New(rand.NewSource(46))
	pick := func() uint64 {
		switch rng.Intn(4) {
		case 0:
			return uint64(rng.Intn(100000))
		case 1:
			return rng.Uint64() >> uint(rng.Intn(64))
		case 2:
			return math.MaxUint64 - uint64(rng.Intn(3))
		default:
			return rng.Uint64()
		}
	}
	for i := 0; i < 200000; i++ {
		tMs, iv, base := pick(), pick(), pick()
		if base == 0 {
			base = 1
		}
		if got, want := Profile1MarginMs(tMs, iv, base), am46aMarginRef(tMs, iv, base); got != want {
			t.Fatalf("m(T=%d, I=%d, base=%d) = %d, want %d", tMs, iv, base, got, want)
		}
	}
}

// TestProfile1AM46aDeadlineProperties checks AM46a item 2 over random
// profile-1 timers and entries, through the real anchor and back-off:
// P1 entry + timeout(c) <= deadline <= anchor + timeout(c) (the AM46
// deadline), and P2 base >= ceil(3I/2) implies deadline = entry + timeout(c).
func TestProfile1AM46aDeadlineProperties(t *testing.T) {
	rng := rand.New(rand.NewSource(4646))
	const g = uint64(1700000000)
	p2 := 0
	for i := 0; i < 200000; i++ {
		iv := uint64(rng.Intn(20001))
		if rng.Intn(10) == 0 {
			iv = 0
		}
		base := uint64(1 + rng.Intn(30000))
		maxT := uint64(rng.Intn(200000))
		baseEff, maxEff := Profile1EffectiveTimeoutsMs(base, maxT, iv)
		c := uint(rng.Intn(20))
		tMs := min(baseEff<<min(c/uint(1+rng.Intn(3)), 40), maxEff)
		entry := g*1000 + uint64(rng.Int63n(int64(1)<<40))
		if rng.Intn(20) == 0 {
			entry = uint64(rng.Int63n(int64(g * 1000))) // before genesis
		}
		var parent uint64
		switch rng.Intn(3) {
		case 0: // header not held
		case 1:
			parent = g + uint64(rng.Int63n(int64(entry/1000-min(entry/1000, g)+1)))
		default:
			parent = entry/1000 + uint64(rng.Intn(100)) // stamped in the local future
		}
		anchor := Profile1ViewAnchorMs(g, iv, parent, entry)
		if anchor < entry || anchor > entry+iv {
			t.Fatalf("anchor %d outside [entry %d, entry + I %d]", anchor, entry, entry+iv)
		}
		d, m, term := Profile1AM46aDeadlineMs(entry, anchor, tMs, iv, baseEff)
		if m > tMs {
			t.Fatalf("m %d > T %d", m, tMs)
		}
		if d < entry+tMs || d > anchor+tMs {
			t.Fatalf("P1: deadline %d outside [entry + T %d, anchor + T %d] (I %d base %d T %d)", d, entry+tMs, anchor+tMs, iv, baseEff, tMs)
		}
		if d != max(entry+tMs, anchor+m) {
			t.Fatalf("deadline %d != max(entry + T, anchor + m)", d)
		}
		switch term {
		case Profile1TermEntryTimeout:
			if entry+tMs <= anchor+m {
				t.Fatalf("term %s but entry + T <= anchor + m", term)
			}
		case Profile1TermAnchorMargin:
			if anchor+m <= entry+tMs {
				t.Fatalf("term %s but anchor + m <= entry + T", term)
			}
		case Profile1TermTie:
			if anchor+m != entry+tMs {
				t.Fatalf("term tie but %d != %d", anchor+m, entry+tMs)
			}
		default:
			t.Fatalf("unknown term %q", term)
		}
		if baseEff >= (3*iv+1)/2 {
			p2++
			if d != entry+tMs {
				t.Fatalf("P2: base %d >= ceil(3I/2) (I %d) but deadline %d != entry + T %d", baseEff, iv, d, entry+tMs)
			}
		}
	}
	if p2 < 10000 {
		t.Fatalf("only %d samples exercised P2", p2)
	}
}

// TestProfile1AM46aDeadlineSaturates: the sums saturate instead of
// wrapping.
func TestProfile1AM46aDeadlineSaturates(t *testing.T) {
	const max = math.MaxUint64
	if d, m, term := Profile1AM46aDeadlineMs(max-5, max-1, 1000, 8000, 6000); d != max || m != 667 || term != Profile1TermTie {
		t.Fatalf("got (%d, %d, %s), want (max, 667, tie)", d, m, term)
	}
	if d, _, term := Profile1AM46aDeadlineMs(max-5000, max-1000, 6000, 8000, 6000); d != max || term != Profile1TermTie {
		t.Fatalf("got (%d, %s), want (max, tie)", d, term)
	}
}
