// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package block

import "github.com/n42blockchain/N42/common/hexutil"

// JSON encoders that keep uint256 quantities in the Ethereum 0x hex form,
// with the same keys and order as the default encoding. holiman/uint256 v1.3
// marshals uint256.Int as a decimal string; these pin the JSON of
// eth_getLogs, receipts and the mining-block push decoded by the mobile SDK
// to hex whatever version is linked. Decoding is left to the default
// decoder, which accepts hex under every uint256 version.

// MarshalJSON implements json.Marshaler.
func (h Header) MarshalJSON() ([]byte, error) {
	type plain Header
	return hexutil.MarshalJSONHexU256((*plain)(&h))
}

// MarshalJSON implements json.Marshaler.
func (l Log) MarshalJSON() ([]byte, error) {
	type plain Log
	return hexutil.MarshalJSONHexU256(plain(l))
}

// MarshalJSON implements json.Marshaler.
func (r Receipt) MarshalJSON() ([]byte, error) {
	type plain Receipt
	return hexutil.MarshalJSONHexU256(plain(r))
}

// MarshalJSON implements json.Marshaler.
func (r Reward) MarshalJSON() ([]byte, error) {
	type plain Reward
	return hexutil.MarshalJSONHexU256(plain(r))
}
