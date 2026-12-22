package block

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/rlp"
	"github.com/n42blockchain/N42/common/types"
)

// These tests gate a holiman/uint256 upgrade. v1.3 switched String,
// MarshalText and MarshalJSON from hex ("0x10") to decimal ("16") and made
// UnmarshalJSON accept unquoted decimals; RLP is unchanged. The header hash
// is RLP, so it must not move; the JSON of Log/Receipt is what eth_getLogs and
// receipt RPCs return, so it must keep the Ethereum hex quantity form.

func TestUint256RLPEncodingPinned(t *testing.T) {
	for _, tc := range []struct {
		v    *uint256.Int
		want string
	}{
		{uint256.NewInt(0), "80"},
		{uint256.NewInt(1), "01"},
		{uint256.NewInt(0x7f), "7f"},
		{uint256.NewInt(0x80), "8180"},
		{uint256.NewInt(1_000_000_000), "843b9aca00"},
		{uint256.MustFromHex("0x33b2e3c9fd0803ce8000000"), "8c033b2e3c9fd0803ce8000000"},
		{new(uint256.Int).SetAllOne(), "a0" + strings.Repeat("ff", 32)},
	} {
		enc, err := rlp.EncodeToBytes(tc.v)
		if err != nil {
			t.Fatal(err)
		}
		if got := types.Bytes2Hex(enc); got != tc.want {
			t.Errorf("rlp(%s) = %s, want %s", tc.v.Hex(), got, tc.want)
		}
		var back uint256.Int
		if err := rlp.DecodeBytes(enc, &back); err != nil || !back.Eq(tc.v) {
			t.Errorf("rlp round trip of %s = %s (err %v)", tc.v.Hex(), back.Hex(), err)
		}
	}
}

func TestHeaderUint256FieldsHashPinned(t *testing.T) {
	h := &Header{
		Number:     uint256.NewInt(16),
		Difficulty: uint256.NewInt(0),
		BaseFee:    uint256.NewInt(1_000_000_000),
		GasLimit:   30_000_000,
		Time:       1_700_000_000,
	}
	const want = "0xa19c696547f35ebd7ccef26bf77510469220182466b376ac8c0e9d9c5299d699"
	if got := h.Hash().Hex(); got != want {
		t.Fatalf("header hash = %s, pinned %s", got, want)
	}
}

func TestLogJSONUint256Pinned(t *testing.T) {
	l := &Log{BlockNumber: uint256.NewInt(16)}
	enc, err := json.Marshal(l)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(enc, []byte(`"blockNumber":"0x10"`)) {
		t.Fatalf("log JSON blockNumber is not a hex quantity: %s", enc)
	}
	var back Log
	if err := json.Unmarshal(enc, &back); err != nil || back.BlockNumber == nil || back.BlockNumber.Uint64() != 16 {
		t.Fatalf("log JSON round trip: %v %v", back.BlockNumber, err)
	}
}

func TestReceiptJSONUint256Pinned(t *testing.T) {
	r := &Receipt{BlockNumber: uint256.NewInt(255)}
	enc, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(enc, []byte(`"blockNumber":"0xff"`)) {
		t.Fatalf("receipt JSON blockNumber is not a hex quantity: %s", enc)
	}
	var back Receipt
	if err := json.Unmarshal(enc, &back); err != nil || back.BlockNumber == nil || back.BlockNumber.Uint64() != 255 {
		t.Fatalf("receipt JSON round trip: %v %v", back.BlockNumber, err)
	}
}
