package params

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

// AM46VectorsSHA256 pins the n42-rs AM46 vectors file this client checks
// (n42-rs 2b1301613, crates/n42/h2-consensus/testdata/profile1/AM46): AM46's
// values plus AM46a's (am46aMarginMs / am46aDeadlineMs / am46aTerm on the
// anchor rows, and the am46a section).
const AM46VectorsSHA256 = "a5c49ed582b0d98cefdd5c11a679050bc3894e17d30556b9d9fd2e9e7a64d8ad"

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
		AM46aMarginMs    *uint64 `json:"am46aMarginMs"`
		AM46aDeadlineMs  *uint64 `json:"am46aDeadlineMs"`
		AM46aTerm        *string `json:"am46aTerm"`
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
	AM46a struct {
		Rows []struct {
			Shape           string `json:"shape"`
			Entry           string `json:"entry"`
			BlockIntervalMs uint64 `json:"blockIntervalMs"`
			BaseTimeoutMs   uint64 `json:"baseTimeoutMs"`
			MaxTimeoutMs    uint64 `json:"maxTimeoutMs"`
			N               int    `json:"n"`
			G               uint32 `json:"g"`
			ParentTime      uint64 `json:"parentTime"`
			EntryMs         uint64 `json:"entryMs"`
			C               uint32 `json:"c"`
			AnchorMs        uint64 `json:"anchorMs"`
			TimeoutMs       uint64 `json:"timeoutMs"`
			MarginMs        uint64 `json:"marginMs"`
			DeadlineMs      uint64 `json:"deadlineMs"`
			Term            string `json:"term"`
			AM46DeadlineMs  uint64 `json:"am46DeadlineMs"`
		} `json:"rows"`
		Restart []struct {
			Shape           string `json:"shape"`
			Entry           string `json:"entry"`
			BlockIntervalMs uint64 `json:"blockIntervalMs"`
			BaseTimeoutMs   uint64 `json:"baseTimeoutMs"`
			ParentTime      uint64 `json:"parentTime"`
			RestartMs       uint64 `json:"restartMs"`
			AnchorMs        uint64 `json:"anchorMs"`
			MarginMs        uint64 `json:"marginMs"`
			DeadlineMs      uint64 `json:"deadlineMs"`
			AM46DeadlineMs  uint64 `json:"am46DeadlineMs"`
		} `json:"restart"`
	} `json:"am46a"`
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
	if len(v.AM46a.Rows) != 75 || len(v.AM46a.Restart) != 15 {
		t.Fatalf("unexpected AM46a section: %d rows (want 75), %d restart (want 15)", len(v.AM46a.Rows), len(v.AM46a.Restart))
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

// TestProfile1AM46aVectors checks AM46a's values in the file against
// Profile1MarginMs / Profile1AM46aDeadlineMs: the 17 anchor rows (with the
// constants' base_eff), the 75 rows of the am46a section (their own timers,
// anchor and timeout(c) recomputed) and its 15 restart rows (c = 0).
func TestProfile1AM46aVectors(t *testing.T) {
	v := loadAM46Vectors(t)
	g := v.Constants.GenesisTime
	anchorRows := 0
	for _, r := range v.AnchorRows {
		if r.AM46aMarginMs == nil || r.AM46aDeadlineMs == nil || r.AM46aTerm == nil {
			t.Errorf("row %d %s: AM46a values missing", r.Row, r.Name)
			continue
		}
		d, m, term := Profile1AM46aDeadlineMs(r.EntryMs, r.AnchorMs, r.TimeoutMs, r.BlockIntervalMs, v.Constants.EffectiveBaseMs)
		if m != *r.AM46aMarginMs || d != *r.AM46aDeadlineMs || term != *r.AM46aTerm {
			t.Errorf("row %d %s: (m %d, deadline %d, %s), want (%d, %d, %s)", r.Row, r.Name, m, d, term,
				*r.AM46aMarginMs, *r.AM46aDeadlineMs, *r.AM46aTerm)
		}
		anchorRows++
	}
	rows := 0
	for i, r := range v.AM46a.Rows {
		name := r.Shape + "/" + r.Entry
		if a := Profile1ViewAnchorMs(g, r.BlockIntervalMs, r.ParentTime, r.EntryMs); a != r.AnchorMs {
			t.Errorf("am46a row %d %s c=%d: anchor %d, want %d", i, name, r.C, a, r.AnchorMs)
		}
		baseEff, maxEff := Profile1EffectiveTimeoutsMs(r.BaseTimeoutMs, r.MaxTimeoutMs, r.BlockIntervalMs)
		// timeout(c) is recomputed here from the row's own g; that g equals the
		// production BackoffGroupSize and Pacemaker.TimeoutDuration is asserted in
		// hotstuff (TestProfile1AM46aRowsPacemaker), which params cannot import.
		if tMs := min(baseEff<<min(r.C/r.G, 40), maxEff); tMs != r.TimeoutMs {
			t.Errorf("am46a row %d %s c=%d: timeout %d, want %d", i, name, r.C, tMs, r.TimeoutMs)
		}
		d, m, term := Profile1AM46aDeadlineMs(r.EntryMs, r.AnchorMs, r.TimeoutMs, r.BlockIntervalMs, baseEff)
		if m != r.MarginMs || d != r.DeadlineMs || term != r.Term {
			t.Errorf("am46a row %d %s c=%d: (m %d, deadline %d, %s), want (%d, %d, %s)", i, name, r.C, m, d, term,
				r.MarginMs, r.DeadlineMs, r.Term)
		}
		if r.AM46DeadlineMs != r.AnchorMs+r.TimeoutMs {
			t.Errorf("am46a row %d %s: am46DeadlineMs %d != anchor + timeout", i, name, r.AM46DeadlineMs)
		}
		rows++
	}
	restarts := 0
	for i, r := range v.AM46a.Restart {
		name := r.Shape + "/" + r.Entry
		if a := Profile1ViewAnchorMs(g, r.BlockIntervalMs, r.ParentTime, r.RestartMs); a != r.AnchorMs {
			t.Errorf("am46a restart %d %s: anchor %d, want %d", i, name, a, r.AnchorMs)
		}
		baseEff, _ := Profile1EffectiveTimeoutsMs(r.BaseTimeoutMs, 0, r.BlockIntervalMs)
		d, m, _ := Profile1AM46aDeadlineMs(r.RestartMs, r.AnchorMs, baseEff, r.BlockIntervalMs, baseEff)
		if m != r.MarginMs || d != r.DeadlineMs {
			t.Errorf("am46a restart %d %s: (m %d, deadline %d), want (%d, %d)", i, name, m, d, r.MarginMs, r.DeadlineMs)
		}
		restarts++
	}
	if anchorRows != 17 || rows != 75 || restarts != 15 {
		t.Fatalf("checked %d anchor rows, %d am46a rows, %d restart rows; want 17, 75, 15", anchorRows, rows, restarts)
	}
}
