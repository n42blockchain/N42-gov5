package params

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

// AM46VectorsSHA256 pins the n42-rs AM46 vectors file this client checks
// (n42-rs main 7326895c9, crates/n42/h2-consensus/testdata/profile1/AM46).
const AM46VectorsSHA256 = "dce13f65b077e7243162de7fd05a850288181067f10282b78bdd11a1076d8aa3"

// AM46Vectors is the AM46 vectors file as this client reads it.
type AM46Vectors struct {
	Vector    string `json:"vector"`
	Constants struct {
		GenesisTime     uint64 `json:"genesisTime"`
		BaseTimeoutMs   uint64 `json:"baseTimeoutMs"`
		MaxTimeoutMs    uint64 `json:"maxTimeoutMs"`
		N               int    `json:"n"`
		G               uint32 `json:"g"`
		EffectiveBaseMs uint64 `json:"effectiveBaseMs"`
		EffectiveMaxMs  uint64 `json:"effectiveMaxMs"`
	} `json:"constants"`
	AnchorRows []struct {
		Row              int     `json:"row"`
		Name             string  `json:"name"`
		BlockIntervalMs  uint64  `json:"blockIntervalMs"`
		ParentTime       uint64  `json:"parentTime"`
		EntryMs          uint64  `json:"entryMs"`
		C                uint32  `json:"c"`
		ParentSlot       *uint64 `json:"parentSlot"`
		DeltaMs          *uint64 `json:"deltaMs"`
		UncappedAnchorMs *uint64 `json:"uncappedAnchorMs"`
		AnchorMs         uint64  `json:"anchorMs"`
		TimeoutMs        uint64  `json:"timeoutMs"`
		DeadlineMs       uint64  `json:"deadlineMs"`
	} `json:"anchorRows"`
	Derivation []struct {
		Name                string `json:"name"`
		BlockIntervalMs     uint64 `json:"blockIntervalMs"`
		BaseTimeoutMs       uint64 `json:"baseTimeoutMs"`
		MaxTimeoutMs        uint64 `json:"maxTimeoutMs"`
		EffectiveBaseMs     uint64 `json:"effectiveBaseMs"`
		EffectiveMaxMs      uint64 `json:"effectiveMaxMs"`
		AM45EffectiveBaseMs uint64 `json:"am45EffectiveBaseMs"`
		AM45EffectiveMaxMs  uint64 `json:"am45EffectiveMaxMs"`
	} `json:"derivation"`
	Restart []struct {
		BlockIntervalMs uint64 `json:"blockIntervalMs"`
		ParentTime      uint64 `json:"parentTime"`
		RestartMs       uint64 `json:"restartMs"`
		C               uint32 `json:"c"`
		AnchorMs        uint64 `json:"anchorMs"`
		DeadlineMs      uint64 `json:"deadlineMs"`
	} `json:"restart"`
	UnanchoredArms []struct {
		Arm               string `json:"arm"`
		BlockIntervalMs   uint64 `json:"blockIntervalMs"`
		ParentTime        uint64 `json:"parentTime"`
		NowMs             uint64 `json:"nowMs"`
		DeadlineMs        uint64 `json:"deadlineMs"`
		AnchoredWouldBeMs uint64 `json:"anchoredWouldBeMs"`
	} `json:"unanchoredArms"`
}

func loadAM46Vectors(t *testing.T) *AM46Vectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/profile1/AM46/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != AM46VectorsSHA256 {
		t.Fatalf("AM46 vectors sha256 %s, want %s", got, AM46VectorsSHA256)
	}
	var v AM46Vectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if v.Vector != "AM46" || len(v.AnchorRows) != 17 || len(v.Derivation) == 0 || len(v.Restart) == 0 || len(v.UnanchoredArms) == 0 {
		t.Fatalf("unexpected vectors file: %q, %d anchor rows", v.Vector, len(v.AnchorRows))
	}
	return &v
}

// TestProfile1AM46AnchorVectors checks every anchor row: delta, and the
// anchor of Profile1ViewAnchorMs. The deadline (anchor + timeout(c)) is
// checked against the pacemaker in the hotstuff package.
func TestProfile1AM46AnchorVectors(t *testing.T) {
	v := loadAM46Vectors(t)
	g := v.Constants.GenesisTime
	for _, r := range v.AnchorRows {
		if r.DeltaMs != nil {
			if d := Profile1AnchorGuardMs(r.BlockIntervalMs); d != *r.DeltaMs {
				t.Errorf("row %d %s: delta %d, want %d", r.Row, r.Name, d, *r.DeltaMs)
			}
		}
		if got := Profile1ViewAnchorMs(g, r.BlockIntervalMs, r.ParentTime, r.EntryMs); got != r.AnchorMs {
			t.Errorf("row %d %s: anchor %d, want %d", r.Row, r.Name, got, r.AnchorMs)
		}
		if r.AnchorMs < r.EntryMs || r.AnchorMs > r.EntryMs+r.BlockIntervalMs {
			t.Errorf("row %d %s: anchor outside [entry, entry+I]", r.Row, r.Name)
		}
		if r.ParentSlot != nil {
			if sP := profile1ParentSlotAM46(g, r.BlockIntervalMs, r.ParentTime); sP != *r.ParentSlot {
				t.Errorf("row %d %s: sP %d, want %d", r.Row, r.Name, sP, *r.ParentSlot)
			}
		}
		if r.UncappedAnchorMs != nil {
			if u := profile1UncappedAnchorMs(g, r.BlockIntervalMs, r.ParentTime, r.EntryMs); u != *r.UncappedAnchorMs {
				t.Errorf("row %d %s: uncapped anchor %d, want %d", r.Row, r.Name, u, *r.UncappedAnchorMs)
			}
		}
		if r.DeadlineMs != r.AnchorMs+r.TimeoutMs {
			t.Errorf("row %d %s: file deadline %d != anchor %d + timeout %d", r.Row, r.Name, r.DeadlineMs, r.AnchorMs, r.TimeoutMs)
		}
	}
}

// TestProfile1AM46ViewAnchorEdges covers the arithmetic edges the vectors
// do not: entry before genesis, saturation, and a parent far in the future.
func TestProfile1AM46ViewAnchorEdges(t *testing.T) {
	const g = 1700000000
	max := ^uint64(0)
	cases := []struct {
		name                    string
		iv, parent, entry, want uint64
	}{
		{"entry before genesis", 8000, 0, 1600000000000, 1600000008000},
		{"entry just before genesis, guard reaches it", 8000, 0, g*1000 - 500, g*1000 + 7500},
		{"parent far future saturates sP, cap", 8000, max, 1700000801500, 1700000809500},
		{"parent far future, odd I, cap", 7001, max / 2, 1700000801500, 1700000808501},
		{"entry near u64 max saturates", 8000, 0, max - 10, max},
		{"I = 0", 0, g + 800, 42, 42},
	}
	for _, c := range cases {
		if got := Profile1ViewAnchorMs(g, c.iv, c.parent, c.entry); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

// TestProfile1AM46DerivationVectors checks AM46 item 3 (base_eff = base,
// max_eff = max(max, sat(5 * base_eff))) on the constants and every
// derivation row. The rows' AM45 columns are reference data only: no
// AM45 derivation is left in this client to check them against.
func TestProfile1AM46DerivationVectors(t *testing.T) {
	v := loadAM46Vectors(t)
	if b, m := Profile1EffectiveTimeoutsMs(v.Constants.BaseTimeoutMs, v.Constants.MaxTimeoutMs, 8000); b != v.Constants.EffectiveBaseMs || m != v.Constants.EffectiveMaxMs {
		t.Errorf("constants: (%d,%d), want (%d,%d)", b, m, v.Constants.EffectiveBaseMs, v.Constants.EffectiveMaxMs)
	}
	for _, r := range v.Derivation {
		b, m := Profile1EffectiveTimeoutsMs(r.BaseTimeoutMs, r.MaxTimeoutMs, r.BlockIntervalMs)
		if b != r.EffectiveBaseMs || m != r.EffectiveMaxMs {
			t.Errorf("%s: (%d,%d), want (%d,%d)", r.Name, b, m, r.EffectiveBaseMs, r.EffectiveMaxMs)
		}
	}
}
