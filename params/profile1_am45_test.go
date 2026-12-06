package params

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	for i, c := range append(v.GovCases, v.Cases...) {
		b, m := Profile1EffectiveTimeoutsMs(c.BaseTimeoutMs, c.MaxTimeoutMs, c.BlockIntervalMs)
		if b != c.EffectiveBaseMs || m != c.EffectiveMaxMs {
			t.Errorf("case %d %q (%d,%d,%d): got (%d,%d), want (%d,%d)", i, c.Name,
				c.BaseTimeoutMs, c.MaxTimeoutMs, c.BlockIntervalMs, b, m, c.EffectiveBaseMs, c.EffectiveMaxMs)
		}
	}
}
