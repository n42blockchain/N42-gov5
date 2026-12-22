// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"fmt"
	"reflect"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// ExecEnv is everything the execution of a block takes from the block: the
// inputs of the EVM block context (NewEVMBlockContext), of the block-start
// and block-end system calls, of the fork rules (number and time), of
// BLOCKHASH (the parent hash) and of the rewards, and the transactions (the
// transactions root, which for a frame block commits to its frame list and
// so to every byte of its frames). execEnvOf builds it from a draft and from
// the sealed block alike, and the two are compared as a whole: a draft's
// execution is the sealed block's only when they are equal.
//
// Every header field is here except these, which no execution reads:
//   - Root, ReceiptHash, Bloom and GasUsed, which under deferred execution
//     carry an ancestor's result. They are what a draft is sealed with.
//   - Extra, which on HotStuff is the view, the last committed QC and the
//     seal: it always differs between a draft and the block sealed later, so
//     comparing it would discard every draft. The EVM has no access to it.
//
// TestExecEnvCoversTheHeader fails when a header field added later is in
// neither list.
type ExecEnv struct {
	Number      uint64
	ParentHash  types.Hash
	Time        uint64
	Coinbase    types.Address
	GasLimit    uint64
	BaseFee     optional[uint256.Int]
	Difficulty  optional[uint256.Int]
	MixDigest   types.Hash
	Nonce       block.BlockNonce
	UncleHash   types.Hash
	TxHash      types.Hash
	Withdrawals optional[types.Hash]
	BlobGasUsed optional[uint64]
	ExcessBlob  optional[uint64]
	BeaconRoot  optional[types.Hash]
	Requests    optional[types.Hash]
	AccessList  optional[types.Hash]
	Slot        optional[uint64]
	MobileRoot  optional[types.Hash]

	// The body beyond its transactions. A block built without execution has
	// none of these.
	Frames    int
	Rewards   int
	Verifiers int
	ZkProof   int
}

// optional is a header field that may be absent.
type optional[T comparable] struct {
	Set bool
	V   T
}

func optionalOf[T comparable](p *T) optional[T] {
	if p == nil {
		return optional[T]{}
	}
	return optional[T]{Set: true, V: *p}
}

// execEnvOf returns b's execution environment; ok is false for a block it
// cannot describe.
func execEnvOf(b *block.Block) (env ExecEnv, ok bool) {
	if b == nil {
		return env, false
	}
	h, _ := b.Header().(*block.Header)
	body, _ := b.Body().(*block.Body)
	if h == nil || body == nil || h.Number == nil || !h.Number.IsUint64() {
		return env, false
	}
	return ExecEnv{
		Number:      h.Number.Uint64(),
		ParentHash:  h.ParentHash,
		Time:        h.Time,
		Coinbase:    h.Coinbase,
		GasLimit:    h.GasLimit,
		BaseFee:     optionalOf(h.BaseFee),
		Difficulty:  optionalOf(h.Difficulty),
		MixDigest:   h.MixDigest,
		Nonce:       h.Nonce,
		UncleHash:   h.UncleHash,
		TxHash:      h.TxHash,
		Withdrawals: optionalOf(h.WithdrawalsHash),
		BlobGasUsed: optionalOf(h.BlobGasUsed),
		ExcessBlob:  optionalOf(h.ExcessBlobGas),
		BeaconRoot:  optionalOf(h.ParentBeaconRoot),
		Requests:    optionalOf(h.RequestsHash),
		AccessList:  optionalOf(h.BlockAccessListHash),
		Slot:        optionalOf(h.SlotNumber),
		MobileRoot:  optionalOf(h.MobileRegistryRoot),
		Frames:      len(body.FrameHashes),
		Rewards:     len(body.Rewards),
		Verifiers:   len(body.Verifiers),
		ZkProof:     len(body.ZkProof),
	}, true
}

// diff names the first field that differs, or "" when e equals o.
func (e ExecEnv) diff(o ExecEnv) string {
	if e == o {
		return ""
	}
	a, b := reflect.ValueOf(e), reflect.ValueOf(o)
	for i := 0; i < a.NumField(); i++ {
		if !a.Field(i).Equal(b.Field(i)) {
			return fmt.Sprintf("%s differs", a.Type().Field(i).Name)
		}
	}
	return "environment differs"
}
