// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package apos

import "github.com/n42blockchain/N42/common/hexutil"

// The MarshalJSON methods below keep uint256 quantities in the 0x hex form,
// with the default keys and order, whatever holiman/uint256 version is
// linked (v1.3 marshals uint256.Int as a decimal string). Decoding is left to
// the default decoder, which accepts hex under every uint256 version.

// MarshalJSON implements json.Marshaler.
func (m MinedBlock) MarshalJSON() ([]byte, error) {
	type plain MinedBlock
	return hexutil.MarshalJSONHexU256(plain(m))
}

// MarshalJSON implements json.Marshaler.
func (m MinedBlockResponse) MarshalJSON() ([]byte, error) {
	type plain MinedBlockResponse
	return hexutil.MarshalJSONHexU256(plain(m))
}

// MarshalJSON implements json.Marshaler.
func (v VerifiedBlockResponse) MarshalJSON() ([]byte, error) {
	type plain VerifiedBlockResponse
	return hexutil.MarshalJSONHexU256(plain(v))
}

// MarshalJSON implements json.Marshaler.
func (r RewardResponse) MarshalJSON() ([]byte, error) {
	type plain RewardResponse
	return hexutil.MarshalJSONHexU256(plain(r))
}

// MarshalJSON implements json.Marshaler.
func (r RewardResponseValue) MarshalJSON() ([]byte, error) {
	type plain RewardResponseValue
	return hexutil.MarshalJSONHexU256(plain(r))
}
