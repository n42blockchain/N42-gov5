package main

import (
	"math/big"
	"testing"

	"github.com/n42blockchain/N42/params"
)

func TestFundingAmountsIncludeFaucetTransferGas(t *testing.T) {
	fundVal, total := fundingAmounts(3000, 3000, 10_000_000_000)
	if got, want := fundVal.ToBig(), bigFromDecimal(t, "632100000000000000"); got.Cmp(want) != 0 {
		t.Fatalf("fund value = %s, want %s", got, want)
	}
	if want := bigFromDecimal(t, "1903800000000000000000"); total.Cmp(want) != 0 {
		t.Fatalf("total funding cost = %s, want %s", total, want)
	}
}

func TestHexToBigDoesNotTruncateBalance(t *testing.T) {
	got, err := hexToBig("0xcba8dcad23af059a4b42")
	if err != nil {
		t.Fatal(err)
	}
	want := bigFromHex(t, "cba8dcad23af059a4b42")
	if got.Cmp(want) != 0 {
		t.Fatalf("balance = %s, want %s", got, want)
	}
}

func bigFromDecimal(t *testing.T, s string) *big.Int {
	t.Helper()
	n, ok := new(big.Int).SetString(s, 10)
	if !ok {
		t.Fatalf("invalid decimal fixture %q", s)
	}
	return n
}

func bigFromHex(t *testing.T, s string) *big.Int {
	t.Helper()
	n, ok := new(big.Int).SetString(s, 16)
	if !ok {
		t.Fatalf("invalid hex fixture %q", s)
	}
	return n
}

// A funding transfer creates its sender, which under Profile 1 (EIP-8037)
// owes 120 bytes x 1530 gas of new-account state gas on top of the 21,000
// intrinsic.
func TestFundingGasLimitCoversNewAccountStateGas(t *testing.T) {
	if need := params.TxGas + params.StateBytesPerNewAccount*params.CostPerStateByteEIP8037; fundingGasLimit < need {
		t.Fatalf("fundingGasLimit %d < %d", fundingGasLimit, need)
	}
}

// Funding counts as landed only when the sender's head balance rises above
// its balance before funding: a re-run against senders that still hold a
// balance must not start spending before the new funding is in a block.
func TestFundingLandedNeedsTheBalanceToRise(t *testing.T) {
	for _, c := range []struct {
		pre, cur int64
		want     bool
	}{{0, 0, false}, {0, 1, true}, {500, 500, false}, {500, 400, false}, {500, 501, true}} {
		if got := fundingLanded(big.NewInt(c.pre), big.NewInt(c.cur)); got != c.want {
			t.Fatalf("pre %d cur %d: landed %v, want %v", c.pre, c.cur, got, c.want)
		}
	}
	if fundingLanded(nil, big.NewInt(1)) {
		t.Fatal("landed with no pre-funding balance")
	}
}
