package params

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"testing"
)

// AM45VectorsSHA256 pins the n42-rs AM45 vectors file this client checks.
const AM45VectorsSHA256 = "8c3c3ed243de7a92814684731cdb658407c38d386619cc47ff7d8ff927b6f825"

type am45Case struct {
	Name            string `json:"name"`
	BaseTimeoutMs   uint64 `json:"baseTimeoutMs"`
	MaxTimeoutMs    uint64 `json:"maxTimeoutMs"`
	BlockIntervalMs uint64 `json:"blockIntervalMs"`
	EffectiveBaseMs uint64 `json:"effectiveBaseMs"`
	EffectiveMaxMs  uint64 `json:"effectiveMaxMs"`
}

func TestProfile1AM45Vectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/profile1/AM45/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != AM45VectorsSHA256 {
		t.Fatalf("AM45 vectors sha256 %s, want %s", got, AM45VectorsSHA256)
	}
	var v struct {
		Vector   string     `json:"vector"`
		GovCases []am45Case `json:"gov5Cases"`
		Cases    []am45Case `json:"cases"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if v.Vector != "AM45" || len(v.GovCases) == 0 || len(v.Cases) == 0 {
		t.Fatalf("unexpected vectors file: %q, %d gov5 cases, %d cases", v.Vector, len(v.GovCases), len(v.Cases))
	}
	// AM46 replaced AM45 item 1's base lift: base_eff = base, max_eff =
	// max(max, sat(5*base)). The vectors file is kept byte for byte (its
	// checksum is pinned above); a row whose AM45 expectation was the lift
	// (base_eff > base) no longer applies and is checked against the AM46
	// value instead, which am46Derivation computes for every row. Rows
	// where AM45 did not lift (base_eff == base) must still match as written.
	lifted := 0
	for i, c := range append(v.GovCases, v.Cases...) {
		wantB, wantM := c.EffectiveBaseMs, c.EffectiveMaxMs
		if c.EffectiveBaseMs != c.BaseTimeoutMs {
			lifted++
			wantB, wantM = am46Derivation(c.BaseTimeoutMs, c.MaxTimeoutMs)
		}
		b, m := Profile1EffectiveTimeoutsMs(c.BaseTimeoutMs, c.MaxTimeoutMs, c.BlockIntervalMs)
		if b != wantB || m != wantM {
			t.Errorf("case %d %q (%d,%d,%d): got (%d,%d), want (%d,%d)", i, c.Name,
				c.BaseTimeoutMs, c.MaxTimeoutMs, c.BlockIntervalMs, b, m, wantB, wantM)
		}
	}
	// 4 gov5 rows (chain 94, I=7, I=1, I=2^64-1) and 7 named rows
	// (chain-94, odd-interval-7001, odd-interval-1, max-above-5x, small-3,
	// small-2, interval-u64-max) carried the AM45 lift.
	if lifted != 11 {
		t.Errorf("%d AM45 rows with a base lift, want 11", lifted)
	}
}

// am46Derivation is AM46 item 3 written out independently of
// Profile1EffectiveTimeoutsMs: base_eff = base, max_eff = max(max,
// sat(5*base)).
func am46Derivation(base, max uint64) (uint64, uint64) {
	five := uint64(math.MaxUint64)
	if base <= math.MaxUint64/5 {
		five = 5 * base
	}
	if max > five {
		five = max
	}
	return base, five
}
