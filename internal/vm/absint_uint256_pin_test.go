package vm

import (
	"testing"

	"github.com/holiman/uint256"
)

// TestAbsValueStringifyRoundTripPinned pins the abstract-interpretation value
// text form to 0x hex: AbsValueDestringify only accepts that form, so the
// encoding must survive a holiman/uint256 upgrade (v1.3 MarshalText is decimal).
func TestAbsValueStringifyRoundTripPinned(t *testing.T) {
	for _, v := range []*uint256.Int{uint256.NewInt(0), uint256.NewInt(0x60), new(uint256.Int).SetAllOne()} {
		s := AbsValueConcrete(*v).Stringify()
		if s != v.Hex() {
			t.Fatalf("Stringify(%s) = %q, want %q", v.Hex(), s, v.Hex())
		}
		back := AbsValueDestringify(s)
		if back.kind != ConcreteValue || !back.value.Eq(v) {
			t.Fatalf("Destringify(%q) = %+v", s, back)
		}
	}
}
