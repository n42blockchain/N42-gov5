// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
)

// feeWidthCase is one fee field of one transaction type set to v; the
// other fee field of types 2 and 4 is set so that only v's width decides.
type feeWidthCase struct {
	name  string
	build func(v *uint256.Int) transaction.TxData
}

func feeWidthCases() []feeWidthCase {
	to := types.HexToAddress("0x2222222222222222222222222222222222222222")
	maxFee := func() *uint256.Int {
		return new(uint256.Int).Sub(new(uint256.Int).Lsh(uint256.NewInt(1), 128), uint256.NewInt(1))
	}
	auths := func() transaction.AuthorizationList {
		return transaction.AuthorizationList{{ChainID: *uint256.NewInt(1)}}
	}
	return []feeWidthCase{
		{"legacy gasPrice", func(v *uint256.Int) transaction.TxData {
			return &transaction.LegacyTx{GasPrice: v, Gas: 100_000, To: &to, Value: uint256.NewInt(0)}
		}},
		{"2930 gasPrice", func(v *uint256.Int) transaction.TxData {
			return &transaction.AccessListTx{ChainID: uint256.NewInt(1), GasPrice: v, Gas: 100_000, To: &to, Value: uint256.NewInt(0)}
		}},
		{"1559 maxFeePerGas", func(v *uint256.Int) transaction.TxData {
			return &transaction.DynamicFeeTx{ChainID: uint256.NewInt(1), GasTipCap: uint256.NewInt(1), GasFeeCap: v, Gas: 100_000, To: &to, Value: uint256.NewInt(0)}
		}},
		{"1559 maxPriorityFeePerGas", func(v *uint256.Int) transaction.TxData {
			return &transaction.DynamicFeeTx{ChainID: uint256.NewInt(1), GasTipCap: v, GasFeeCap: maxFee(), Gas: 100_000, To: &to, Value: uint256.NewInt(0)}
		}},
		{"7702 maxFeePerGas", func(v *uint256.Int) transaction.TxData {
			return &transaction.SetCodeTx{ChainID: uint256.NewInt(1), GasTipCap: uint256.NewInt(1), GasFeeCap: v, Gas: 100_000, To: &to, Value: uint256.NewInt(0), AuthList: auths()}
		}},
		{"7702 maxPriorityFeePerGas", func(v *uint256.Int) transaction.TxData {
			return &transaction.SetCodeTx{ChainID: uint256.NewInt(1), GasTipCap: v, GasFeeCap: maxFee(), Gas: 100_000, To: &to, Value: uint256.NewInt(0), AuthList: auths()}
		}},
	}
}

// feeWidthBounds: 2^128 - 1 is held, 2^128 is not.
func feeWidthBounds() (atMax, over *uint256.Int) {
	over = new(uint256.Int).Lsh(uint256.NewInt(1), 128)
	return new(uint256.Int).Sub(over, uint256.NewInt(1)), over
}

// On Profile 1 a fee field past 128 bits (gasPrice, maxFeePerGas,
// maxPriorityFeePerGas) is refused under tx_decode, before the type rule;
// 2^128 - 1 passes. Value is not a fee. Outside the profile no width bound.
func TestCheckProfile1FeeWidth(t *testing.T) {
	p1 := profile1RulesTestConfig()
	atMax, over := feeWidthBounds()
	for _, c := range feeWidthCases() {
		if err := CheckProfile1FeeWidth(p1, transaction.NewTx(c.build(atMax))); err != nil {
			t.Fatalf("%s at 2^128-1: %v", c.name, err)
		}
		if err := CheckProfile1FeeWidth(p1, transaction.NewTx(c.build(over))); !errors.Is(err, ErrProfile1FeeWidth) {
			t.Fatalf("%s at 2^128: err = %v, want ErrProfile1FeeWidth", c.name, err)
		}
		if err := CheckProfile1FeeWidth(nativeShapeTestConfig(), transaction.NewTx(c.build(over))); err != nil {
			t.Fatalf("%s outside the profile: %v", c.name, err)
		}
	}
	to := types.HexToAddress("0x2222222222222222222222222222222222222222")
	wideValue := transaction.NewTx(&transaction.DynamicFeeTx{ChainID: uint256.NewInt(1), GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(100),
		Gas: 100_000, To: &to, Value: new(uint256.Int).Lsh(uint256.NewInt(1), 200)})
	if err := CheckProfile1FeeWidth(p1, wideValue); err != nil {
		t.Fatalf("value is not a fee: %v", err)
	}
	// A blob transaction with a wide fee is refused at decode, before the
	// type rule refuses it.
	blob := transaction.NewTx(&transaction.BlobTx{ChainID: uint256.NewInt(1), GasTipCap: uint256.NewInt(1), GasFeeCap: over, Gas: 100_000, To: to,
		Value: uint256.NewInt(0), BlobFeeCap: uint256.NewInt(1), BlobHashes: []types.Hash{{transaction.VersionedHashVersionKZG}}})
	blob.SetFrom(to)
	if _, err := deferredTxPlan(p1, &block.Header{Number: uint256.NewInt(10), Time: 1, GasLimit: 30_000_000, BaseFee: uint256.NewInt(1)},
		[]*transaction.Transaction{blob}); !errors.Is(err, ErrProfile1FeeWidth) {
		t.Fatalf("blob with a wide fee: err = %v, want ErrProfile1FeeWidth", err)
	}
}

// The vote check (deferredTxPlan) and the builder refuse a fee past 128
// bits on Profile 1 and accept 2^128 - 1; outside the profile the wide fee
// is not refused for its width.
func TestProfile1FeeWidthVoteAndBuilder(t *testing.T) {
	sign := profile1TestSigner(t)
	hdr := &block.Header{Number: uint256.NewInt(10), Time: 1, GasLimit: 30_000_000, BaseFee: uint256.NewInt(1)}
	atMax, over := feeWidthBounds()
	outside := nativeShapeTestConfig()
	outside.AmsterdamTime = new(big.Int)
	for _, c := range feeWidthCases() {
		t.Run(c.name, func(t *testing.T) {
			ok := sign(transaction.NewTx(c.build(atMax)))
			if _, err := deferredTxPlan(profile1RulesTestConfig(), hdr, []*transaction.Transaction{ok}); err != nil {
				t.Fatalf("vote at 2^128-1: %v", err)
			}
			// The block carries bytes: the wide transaction as gov5's decoder
			// reads its EIP-2718 encoding.
			enc, err := transaction.EncodeEthereumTransaction(sign(transaction.NewTx(c.build(over))))
			if err != nil {
				t.Fatal(err)
			}
			wide, err := transaction.DecodeEthereumTransaction(enc)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			_, err = deferredTxPlan(profile1RulesTestConfig(), hdr, []*transaction.Transaction{wide})
			if !errors.Is(err, ErrProfile1FeeWidth) {
				t.Fatalf("vote at 2^128: err = %v, want ErrProfile1FeeWidth", err)
			}
			_, err = NewDeferredIncludability(profile1RulesTestConfig(), hdr, nil).Check(wide)
			if !errors.Is(err, ErrDeferredNotIncludable) || !strings.Contains(err.Error(), ErrProfile1FeeWidth.Error()) {
				t.Fatalf("builder at 2^128: err = %v", err)
			}
			if _, err := deferredTxPlan(outside, hdr, []*transaction.Transaction{wide}); errors.Is(err, ErrProfile1FeeWidth) {
				t.Fatalf("outside the profile: %v", err)
			}
		})
	}
}

// Import: ValidateBody refuses a Profile-1 block carrying a fee past 128
// bits and accepts one at 2^128 - 1; outside the profile it is not refused
// for its width.
func TestProfile1FeeWidthValidateBody(t *testing.T) {
	bc, genesis, _ := newReaderTestChain(t)
	from := types.HexToAddress("0x4444444444444444444444444444444444444444")
	atMax, over := feeWidthBounds()
	body := func(v *uint256.Int, c feeWidthCase) *block.Block {
		tx := transaction.NewTx(c.build(v))
		tx.SetFrom(from)
		txs := []*transaction.Transaction{tx}
		return block.NewBlock(&block.Header{
			Number:     uint256.NewInt(2),
			ParentHash: genesis.Hash(),
			Difficulty: uint256.NewInt(1),
			TxHash:     block.TxRootAt(txs, 0),
		}, txs).(*block.Block)
	}
	for _, c := range feeWidthCases() {
		t.Run(c.name, func(t *testing.T) {
			v := NewBlockValidator(profile1RulesTestConfig(), bc, nil)
			if err := v.ValidateBodyContent(body(atMax, c)); err != nil {
				t.Fatalf("import at 2^128-1: %v", err)
			}
			if err := v.ValidateBody(body(over, c)); !errors.Is(err, ErrProfile1FeeWidth) {
				t.Fatalf("import at 2^128: err = %v, want ErrProfile1FeeWidth", err)
			}
			if err := v.ValidateBodyContent(body(over, c)); !errors.Is(err, ErrProfile1FeeWidth) {
				t.Fatalf("import content at 2^128: err = %v, want ErrProfile1FeeWidth", err)
			}
			if err := NewBlockValidator(nativeShapeTestConfig(), bc, nil).ValidateBodyContent(body(over, c)); err != nil {
				t.Fatalf("outside the profile: %v", err)
			}
		})
	}
}
