package conf

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
)

// These tests pin how genesis JSON numbers decode, independently of the
// holiman/uint256 text/JSON methods (v1.3 changed String, MarshalText and
// MarshalJSON from hex to decimal and made UnmarshalJSON accept unquoted
// decimals). Genesis decoding goes through explicit helpers, so every form
// below must keep decoding to the same value whatever uint256 version is
// linked.

func decodeGenesisForPin(t *testing.T, difficulty, baseFee, balance string) (*Genesis, error) {
	t.Helper()
	input := `{"config":{"chainId":7},"gasLimit":"0x1c9c380",` +
		`"difficulty":` + difficulty + `,"baseFeePerGas":` + baseFee + `,` +
		`"alloc":{"0x0000000000000000000000000000000000000001":{"balance":` + balance + `}}}`
	g := new(Genesis)
	return g, json.Unmarshal([]byte(input), g)
}

func TestGenesisUint256NumberFormsPinned(t *testing.T) {
	gwei := uint256.NewInt(1_000_000_000)
	for _, tc := range []struct {
		name, difficulty, baseFee, balance string
	}{
		{"hex quoted", `"0x1"`, `"0x3b9aca00"`, `"0x1bc16d674ec80000"`},
		{"hex upper prefix", `"0X1"`, `"0X3B9ACA00"`, `"0X1BC16D674EC80000"`},
		{"hex leading zeros", `"0x01"`, `"0x003b9aca00"`, `"0x01bc16d674ec80000"`},
		{"decimal quoted", `"1"`, `"1000000000"`, `"2000000000000000000"`},
		{"decimal unquoted", `1`, `1000000000`, `"2000000000000000000"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, err := decodeGenesisForPin(t, tc.difficulty, tc.baseFee, tc.balance)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if g.Difficulty == nil || !g.Difficulty.Eq(uint256.NewInt(1)) {
				t.Fatalf("difficulty = %v, want 1", g.Difficulty)
			}
			if g.BaseFee == nil || !g.BaseFee.Eq(gwei) {
				t.Fatalf("baseFee = %v, want 1e9", g.BaseFee)
			}
			acct := g.Alloc[types.HexToAddress("0x01")]
			if got := strings.ToLower(acct.Balance); got != strings.ToLower(strings.Trim(tc.balance, `"`)) {
				t.Fatalf("alloc balance kept as %q, want the source text %s", acct.Balance, tc.balance)
			}
		})
	}
}

// The alloc balance is a JSON string field: an unquoted number is refused in
// every uint256 version, and an empty or missing difficulty/baseFee stays nil.
func TestGenesisUint256RefusedAndEmptyFormsPinned(t *testing.T) {
	if _, err := decodeGenesisForPin(t, `"0x1"`, `"0x1"`, `2000000000000000000`); err == nil {
		t.Fatal("unquoted alloc balance was accepted")
	}
	g, err := decodeGenesisForPin(t, `""`, `null`, `""`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if g.Difficulty != nil || g.BaseFee != nil {
		t.Fatalf("empty difficulty/baseFee decoded to %v/%v, want nil", g.Difficulty, g.BaseFee)
	}
	// A bare "0x" quantity is read as zero (normalizeGenesisHexQuantity).
	g, err = decodeGenesisForPin(t, `"0x"`, `"0x0"`, `"0x"`)
	if err != nil || g.Difficulty == nil || !g.Difficulty.IsZero() || !g.BaseFee.IsZero() {
		t.Fatalf("bare 0x difficulty = %v (err %v), want 0", g.Difficulty, err)
	}
	for _, bad := range []string{`"-1"`, `"0x1g"`, `"1e9"`,
		`"0x10000000000000000000000000000000000000000000000000000000000000000"`} {
		if _, err := decodeGenesisForPin(t, bad, `"0x1"`, `"0x1"`); err == nil {
			t.Errorf("difficulty %s was accepted", bad)
		}
	}
}
