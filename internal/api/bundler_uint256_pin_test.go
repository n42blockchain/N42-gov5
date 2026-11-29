package api

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/holiman/uint256"
)

// TestBundlerJSONUint256Pinned pins ERC-4337 RPC quantities to hex, both on
// output and on input (clients send 0x quantities). holiman/uint256 v1.3
// marshals *uint256.Int as a decimal string, which would silently change
// eth_getUserOperationByHash on upgrade.
func TestBundlerJSONUint256Pinned(t *testing.T) {
	res := UserOperationResult{Nonce: uint256.NewInt(1), MaxFeePerGas: uint256.NewInt(1_000_000_000)}
	enc, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"nonce":"0x1"`, `"maxFeePerGas":"0x3b9aca00"`} {
		if !bytes.Contains(enc, []byte(want)) {
			t.Fatalf("user operation JSON lacks %s: %s", want, enc)
		}
	}
	var args SendUserOperationArgs
	if err := json.Unmarshal([]byte(`{"nonce":"0x2","callGasLimit":"0x5208","maxFeePerGas":"0x3b9aca00"}`), &args); err != nil {
		t.Fatal(err)
	}
	if args.Nonce.Uint64() != 2 || args.CallGasLimit.Uint64() != 21000 || args.MaxFeePerGas.Uint64() != 1_000_000_000 {
		t.Fatalf("user operation args decode = %+v", args)
	}
}
