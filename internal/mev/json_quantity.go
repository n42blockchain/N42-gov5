// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package mev

import "github.com/n42blockchain/N42/common/hexutil"

// The MarshalJSON methods below keep uint256 quantities in the 0x hex form,
// with the default keys and order, whatever holiman/uint256 version is
// linked (v1.3 marshals uint256.Int as a decimal string). Decoding is left to
// the default decoder, which accepts hex under every uint256 version.

// MarshalJSON implements json.Marshaler.
func (b BuilderBid) MarshalJSON() ([]byte, error) {
	type plain BuilderBid
	return hexutil.MarshalJSONHexU256(plain(b))
}

// MarshalJSON implements json.Marshaler.
func (e ExecutionPayload) MarshalJSON() ([]byte, error) {
	type plain ExecutionPayload
	return hexutil.MarshalJSONHexU256(plain(e))
}
