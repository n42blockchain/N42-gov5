// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package block

import (
	"encoding/json"

	"github.com/n42blockchain/N42/common/hexutil"
)

// JSON encoders that keep uint256 quantities in the Ethereum 0x hex form.
// holiman/uint256 v1.3 marshals uint256.Int as a decimal string; these
// shadow each uint256 field with hexutil.U256 so the JSON (eth_getLogs,
// receipts, the mining-block push read by the mobile SDK) does not depend on
// the linked version. Decoding is left to the default decoder, which accepts
// the hex form under every uint256 version.

// MarshalJSON implements json.Marshaler.
func (h *Header) MarshalJSON() ([]byte, error) {
	type plain Header
	return json.Marshal(struct {
		*plain
		Difficulty *hexutil.U256 `json:"difficulty"`
		Number     *hexutil.U256 `json:"number"`
		BaseFee    *hexutil.U256 `json:"baseFeePerGas"`
	}{(*plain)(h), hexutil.U256Ptr(h.Difficulty), hexutil.U256Ptr(h.Number), hexutil.U256Ptr(h.BaseFee)})
}

// MarshalJSON implements json.Marshaler.
func (l Log) MarshalJSON() ([]byte, error) {
	type plain Log
	return json.Marshal(struct {
		*plain
		BlockNumber *hexutil.U256 `json:"blockNumber"`
	}{(*plain)(&l), hexutil.U256Ptr(l.BlockNumber)})
}

// MarshalJSON implements json.Marshaler.
func (r Receipt) MarshalJSON() ([]byte, error) {
	type plain Receipt
	return json.Marshal(struct {
		*plain
		BlockNumber *hexutil.U256 `json:"blockNumber,omitempty"`
	}{(*plain)(&r), hexutil.U256Ptr(r.BlockNumber)})
}

// MarshalJSON implements json.Marshaler.
func (r Reward) MarshalJSON() ([]byte, error) {
	type plain Reward
	return json.Marshal(struct {
		*plain
		Amount *hexutil.U256
	}{(*plain)(&r), hexutil.U256Ptr(r.Amount)})
}
