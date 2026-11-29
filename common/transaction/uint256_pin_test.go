package transaction

import (
	"encoding/json"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
)

// TestAuthorizationJSONUint256Pinned pins the EIP-7702 authorization JSON to
// hex quantities. holiman/uint256 v1.3 marshals *uint256.Int as a decimal
// string, which would silently change this encoding on upgrade.
func TestAuthorizationJSONUint256Pinned(t *testing.T) {
	auth := &Authorization{
		ChainID: *uint256.NewInt(1144),
		Address: types.HexToAddress("0x01"),
		Nonce:   7,
		V:       uint256.NewInt(1),
		R:       uint256.NewInt(0xabc),
		S:       uint256.NewInt(0xdef),
	}
	enc, err := json.Marshal(auth)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"chainId":"0x478","address":"0x0000000000000000000000000000000000000001","nonce":7,"v":"0x1","r":"0xabc","s":"0xdef"}`
	if string(enc) != want {
		t.Fatalf("authorization JSON\n  got  %s\n  want %s", enc, want)
	}
	var back Authorization
	if err := json.Unmarshal(enc, &back); err != nil {
		t.Fatal(err)
	}
	if back.ChainID.Uint64() != 1144 || back.R.Uint64() != 0xabc || back.S.Uint64() != 0xdef || back.V.Uint64() != 1 {
		t.Fatalf("authorization JSON round trip = %+v", back)
	}
}
