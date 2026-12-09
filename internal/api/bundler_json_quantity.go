// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import "github.com/n42blockchain/N42/common/hexutil"

// The MarshalJSON methods below keep uint256 quantities in the 0x hex form,
// with the default keys and order, whatever holiman/uint256 version is
// linked (v1.3 marshals uint256.Int as a decimal string). Decoding is left to
// the default decoder, which accepts hex under every uint256 version.

// MarshalJSON implements json.Marshaler.
func (u UserOperationResult) MarshalJSON() ([]byte, error) {
	type plain UserOperationResult
	return hexutil.MarshalJSONHexU256(plain(u))
}

// MarshalJSON implements json.Marshaler.
func (s SendUserOperationArgs) MarshalJSON() ([]byte, error) {
	type plain SendUserOperationArgs
	return hexutil.MarshalJSONHexU256(plain(s))
}
