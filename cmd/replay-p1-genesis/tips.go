package main

import (
	"errors"
	"fmt"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus/apos"
	"github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// blockTip returns the producer of a source block and what its transactions
// paid above the base fee. The source's body rewards don't list tips.
//
// The gas of each transaction comes from the source's receipts or, in a block
// the source holds none for, from those of gas, a chain replayed from the same
// source. Either must hash to the source header's receipts root.
func blockTip(src, gas kv.Tx, blk *block.Block) (types.Address, *uint256.Int, error) {
	list, sum := blk.Transactions(), new(uint256.Int)
	if len(list) == 0 {
		return types.Address{}, sum, nil
	}
	n, head := blk.Number64().Uint64(), blk.Header().(*block.Header)
	rs := rawdb.ReadRawReceipts(src, n)
	if len(rs) == 0 && gas != nil {
		rs = rawdb.ReadRawReceipts(gas, n)
	}
	rs, err := sourceReceipts(rs, blk)
	if err != nil {
		return types.Address{}, nil, fmt.Errorf("the gas of the transactions of source block %d: %w", n, err)
	}
	producer, err := producerOf(head)
	if err != nil {
		return types.Address{}, nil, fmt.Errorf("the producer of source block %d: %w", n, err)
	}
	base, prev := head.BaseFee, uint64(0)
	if base == nil {
		base = new(uint256.Int)
	}
	for i, t := range list {
		if t.GasFeeCap().Gt(base) {
			tip := new(uint256.Int).Sub(t.GasFeeCap(), base)
			if t.GasTipCap().Lt(tip) {
				tip.Set(t.GasTipCap())
			}
			sum.Add(sum, tip.Mul(tip, uint256.NewInt(rs[i].CumulativeGasUsed-prev)))
		}
		prev = rs[i].CumulativeGasUsed
	}
	return producer, sum, nil
}

// sourceReceipts returns the receipts of the block's own transactions as the
// source has them. A replayed block starts with the funder's transfers. It
// also charges the EIP-7623 floor, which the source never did.
func sourceReceipts(rs block.Receipts, blk *block.Block) (block.Receipts, error) {
	list, want := blk.Transactions(), blk.Header().(*block.Header).ReceiptHash
	if len(rs) < len(list) {
		return nil, fmt.Errorf("%d receipts for %d transactions; --gas-from takes a chain replayed from this source", len(rs), len(list))
	}
	funder, before := len(rs)-len(list), uint64(0)
	if funder > 0 {
		before = rs[funder-1].CumulativeGasUsed
	}
	equal, lowered := make(block.Receipts, len(list)), make(block.Receipts, len(list))
	prev, floors := before, uint64(0)
	for i, t := range list {
		a, b := *rs[funder+i], *rs[funder+i]
		used := a.CumulativeGasUsed - prev
		prev = a.CumulativeGasUsed
		intrinsic, err := internal.IntrinsicGas(t.Data(), t.AccessList(), t.AuthList(), t.To() == nil, true, true, true, true, false, false, false)
		if err != nil {
			return nil, err
		}
		if floor := vm.FloorDataGas(t.Data()); floor > intrinsic && used == floor {
			floors += floor - intrinsic
		}
		a.CumulativeGasUsed -= before
		b.CumulativeGasUsed -= before + floors
		equal[i], lowered[i] = &a, &b
	}
	for _, x := range []block.Receipts{equal, lowered} {
		if hash.DeriveSha(x) == want {
			return x, nil
		}
	}
	return nil, errors.New("the receipts don't hash to the header's receipts root")
}

// producerOf recovers the account that sealed a source header. SealHash keeps
// the seal of an Extra that holds only vanity and seal: it is cut off here.
func producerOf(h *block.Header) (types.Address, error) {
	at := len(h.Extra) - crypto.SignatureLength
	if at < 0 {
		return types.Address{}, fmt.Errorf("an extraData of %d bytes holds no seal", len(h.Extra))
	}
	c := *h
	c.Extra = h.Extra[:at]
	pub, err := crypto.Ecrecover(apos.SealHash(&c).Bytes(), h.Extra[at:])
	if err != nil {
		return types.Address{}, err
	}
	return types.BytesToAddress(crypto.Keccak256(pub[1:])[12:]), nil
}
