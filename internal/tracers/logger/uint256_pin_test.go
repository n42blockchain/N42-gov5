package logger

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/holiman/uint256"
)

// TestStructLogStackJSONPinned pins the struct-logger stack JSON to hex
// quantities, the form debug_traceTransaction clients expect. holiman/uint256
// v1.3 marshals uint256.Int as a decimal string, which would silently change
// this output on upgrade.
func TestStructLogStackJSONPinned(t *testing.T) {
	s := StructLog{Stack: []uint256.Int{*uint256.NewInt(0), *uint256.NewInt(255)}}
	enc, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(enc, []byte(`"stack":["0x0","0xff"]`)) {
		t.Fatalf("struct log stack is not hex: %s", enc)
	}
	var back StructLog
	if err := json.Unmarshal(enc, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.Stack) != 2 || back.Stack[1].Uint64() != 255 {
		t.Fatalf("struct log stack round trip = %v", back.Stack)
	}
}
