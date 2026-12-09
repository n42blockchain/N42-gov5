package api

import (
	"testing"

	"github.com/holiman/uint256"
)

// TestCheckTxFeeErrorTextIsHex pins the RPC error text for a gas price above
// the ceiling. The text must stay 0x hex, as it was under uint256 v1.2.3,
// where String() returned hex; v1.3 String() returns decimal.
func TestCheckTxFeeErrorTextIsHex(t *testing.T) {
	max := new(uint256.Int).SetAllOne()
	err := checkTxFee(*max, 1000)
	if err == nil {
		t.Fatal("checkTxFee above ceiling returned nil")
	}
	want := "gas price 0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff exceeds maximum allowed 0x3e8"
	if err.Error() != want {
		t.Fatalf("error text = %q, want %q", err.Error(), want)
	}
}
