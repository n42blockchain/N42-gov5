// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package coord

import "github.com/n42blockchain/N42/common/hexutil"

// The MarshalJSON methods below keep uint256 quantities in the 0x hex form,
// with the default keys and order, whatever holiman/uint256 version is
// linked (v1.3 marshals uint256.Int as a decimal string). Decoding is left to
// the default decoder, which accepts hex under every uint256 version.

// MarshalJSON implements json.Marshaler.
func (t TaskSpec) MarshalJSON() ([]byte, error) {
	type plain TaskSpec
	return hexutil.MarshalJSONHexU256(plain(t))
}

// MarshalJSON implements json.Marshaler.
func (b Bid) MarshalJSON() ([]byte, error) {
	type plain Bid
	return hexutil.MarshalJSONHexU256(plain(b))
}

// MarshalJSON implements json.Marshaler.
func (n Negotiation) MarshalJSON() ([]byte, error) {
	type plain Negotiation
	return hexutil.MarshalJSONHexU256(plain(n))
}

// MarshalJSON implements json.Marshaler.
func (a AgentInfo) MarshalJSON() ([]byte, error) {
	type plain AgentInfo
	return hexutil.MarshalJSONHexU256(plain(a))
}
