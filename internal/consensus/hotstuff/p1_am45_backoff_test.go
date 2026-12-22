package hotstuff

import (
	"encoding/json"
	"os"
	"testing"
)

// TestProfile1AM45BackoffVectors checks the AM45 back-off rows: the
// pacemaker armed with the effective timer for committee size n times out
// after timeoutMsByC[c] for c consecutive timeouts.
//
// AM46 dropped AM45's base lift, so the rows' effectiveBaseMs (12000 for
// chain 94) are no longer what chain 94 derives; they stay valid inputs of
// the back-off formula (AM45 items 2-3, unchanged by AM46), which is all
// this test checks. The AM46 chain-94 timer (6000/30000) is checked by
// TestProfile1AM46AnchorRowsPacemaker.
func TestProfile1AM45BackoffVectors(t *testing.T) {
	raw, err := os.ReadFile("../../../params/testdata/profile1/AM45/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Backoff []struct {
			Case            string   `json:"case"`
			N               int      `json:"n"`
			G               uint32   `json:"g"`
			EffectiveBaseMs uint64   `json:"effectiveBaseMs"`
			EffectiveMaxMs  uint64   `json:"effectiveMaxMs"`
			TimeoutMsByC    []uint64 `json:"timeoutMsByC"`
		} `json:"backoff"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Backoff) == 0 {
		t.Fatal("no back-off rows")
	}
	for _, row := range v.Backoff {
		// AM45: back-off rows are normative only for armable values; timers
		// above 86,400,000 ms (one day) are derivation-only (covered by the
		// params derivation test), arming them is out of scope. The pacemaker
		// holds deadlines as time.Duration (int64 ns) in any case.
		if row.EffectiveMaxMs > 86_400_000 {
			t.Logf("%s: not armable as a time.Duration, back-off row skipped", row.Case)
			continue
		}
		if g := BackoffGroupSize(row.N); g != row.G {
			t.Errorf("%s: BackoffGroupSize(%d) = %d, want %d", row.Case, row.N, g, row.G)
		}
		p := NewPacemaker(row.EffectiveBaseMs, row.EffectiveMaxMs)
		p.SetCommitteeSize(row.N)
		p.SetFixedBase(true)
		for c, want := range row.TimeoutMsByC {
			if got := uint64(p.TimeoutDuration(uint32(c)).Milliseconds()); got != want {
				t.Errorf("%s n=%d c=%d: %d ms, want %d", row.Case, row.N, c, got, want)
			}
		}
	}
}
