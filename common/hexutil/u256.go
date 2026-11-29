// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hexutil

import (
	"reflect"

	"github.com/holiman/uint256"
)

var u256T = reflect.TypeOf((*U256)(nil))

// U256 marshals/unmarshals a uint256.Int as a JSON string with 0x prefix,
// the Ethereum hex quantity form. It pins that form independently of the
// linked holiman/uint256 version: from v1.3 uint256.Int marshals as a
// decimal string. Convert with (*U256)(x) / (*uint256.Int)(u).
type U256 uint256.Int

// MarshalText implements encoding.TextMarshaler.
func (b U256) MarshalText() ([]byte, error) {
	u := uint256.Int(b)
	return []byte(u.Hex()), nil
}

// UnmarshalJSON implements json.Unmarshaler. Only a quoted hex quantity is
// accepted, as uint256 v1.2 did.
func (b *U256) UnmarshalJSON(input []byte) error {
	if !isString(input) {
		return errNonString(u256T)
	}
	return wrapTypeError(b.UnmarshalText(input[1:len(input)-1]), u256T)
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (b *U256) UnmarshalText(input []byte) error {
	return (*uint256.Int)(b).SetFromHex(string(input))
}

// String returns the hex encoding of b.
func (b *U256) String() string {
	return (*uint256.Int)(b).Hex()
}

// U256Ptr converts a *uint256.Int to *U256 for JSON encoding (nil stays nil).
func U256Ptr(x *uint256.Int) *U256 { return (*U256)(x) }

// U256Slice converts a []uint256.Int to []U256 for JSON encoding.
func U256Slice(x []uint256.Int) []U256 {
	if x == nil {
		return nil
	}
	out := make([]U256, len(x))
	for i := range x {
		out[i] = U256(x[i])
	}
	return out
}
