// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package block

import (
	"bytes"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/rlp"
)

// TestBlockListCap: every list of a body is refused at the first entry above
// the bound, on both decoders, before a transaction is decoded; without a
// bound nothing changes.
func TestBlockListCap(t *testing.T) {
	defer maxListEntries.Store(0)
	hdr := &Header{Number: uint256.NewInt(1), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(1)}
	const limit = 10
	list := func(n int) *blockRLP {
		return &blockRLP{Header: hdr, TxData: make([][]byte, n)} // empty entries: no transaction decodes
	}
	rewards := func(n int) *blockRLP {
		b := &blockRLP{Header: hdr}
		for i := 0; i < n; i++ {
			b.Rewards = append(b.Rewards, &Reward{Address: types.Address{byte(i)}, Amount: uint256.NewInt(1)})
		}
		return b
	}
	verifiers := func(n int) *blockRLP {
		b := &blockRLP{Header: hdr}
		for i := 0; i < n; i++ {
			b.Verifiers = append(b.Verifiers, &Verify{Address: types.Address{byte(i)}})
		}
		return b
	}
	decode := func(b *blockRLP) (plain, reuse error) {
		enc, err := rlp.EncodeToBytes(b)
		require.NoError(t, err)
		plain = rlp.DecodeBytes(enc, new(Block))
		_, _, reuse = new(Block).DecodeRLPReusePool(rlp.NewStream(bytes.NewReader(enc), uint64(len(enc))), nil)
		return plain, reuse
	}
	const refused = "lists more than 10 entries"
	SetMaxBodyEntries(limit)
	for name, mk := range map[string]func(int) *blockRLP{"transactions": list, "rewards": rewards, "verifiers": verifiers} {
		plain, reuse := decode(mk(limit + 1))
		require.ErrorContains(t, plain, refused, name)
		require.ErrorContains(t, reuse, refused, name)
		plain, reuse = decode(mk(limit))
		if name == "transactions" { // at the bound: read, and refused as no transactions
			require.Error(t, plain)
			require.NotContains(t, plain.Error(), refused)
			require.NotContains(t, reuse.Error(), refused)
			continue
		}
		require.NoError(t, plain, name)
		require.NoError(t, reuse, name)
	}
	maxListEntries.Store(0)
	plain, reuse := decode(rewards(limit + 1))
	require.NoError(t, plain)
	require.NoError(t, reuse)
}

// TestBlockListCapStopsReading: a body of millions of one-byte entries costs
// no more memory than the bound allows.
func TestBlockListCapStopsReading(t *testing.T) {
	defer maxListEntries.Store(0)
	hdr := &Header{Number: uint256.NewInt(1), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(1)}
	enc, err := rlp.EncodeToBytes(&blockRLP{Header: hdr, TxData: make([][]byte, 4_000_000)})
	require.NoError(t, err)
	SetMaxBodyEntries(80_000)
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if rlp.DecodeBytes(enc, new(Block)) == nil {
				b.Fatal("decoded")
			}
		}
	})
	require.Less(t, res.AllocedBytesPerOp(), int64(32<<20))
}

// TestBlockDecodeErrorsNameTheField: with the bound in place a body that doesn't
// decode gives the error of plain lists, with the type and the field in it.
func TestBlockDecodeErrorsNameTheField(t *testing.T) {
	defer maxListEntries.Store(0)
	hdr := &Header{Number: uint256.NewInt(1), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(1)}
	none := []uint64{}
	const at = ", decoding into (block.Block)(block.blockRLP)"
	for _, limit := range []uint64{0, 10} {
		SetMaxBodyEntries(limit)
		for want, body := range map[string][]interface{}{
			"rlp: expected input list for [][]uint8" + at + ".TxData":            {hdr, uint64(5), none, none},
			"rlp: expected input string or byte for []uint8" + at + ".TxData[1]": {hdr, []interface{}{[]byte{1}, none}, none, none},
			"rlp: expected input list for []*block.Verify" + at + ".Verifiers":   {hdr, none, uint64(5), none},
			"rlp: expected input list for block.Verify" + at + ".Verifiers[0]":   {hdr, none, []uint64{5}, none},
			"rlp: expected input list for block.Reward" + at + ".Rewards[0]":     {hdr, none, none, []uint64{5}},
			"rlp: too few elements for block.blockRLP":                           {hdr, none, none},
			"rlp: expected input string or byte for []uint8" + at + ".ZkProof":   {hdr, none, none, none, none},
			"rlp: input list has too many elements for block.blockRLP":           {hdr, none, none, none, []byte{1}, []byte{1}},
		} {
			enc, err := rlp.EncodeToBytes(body)
			require.NoError(t, err)
			require.EqualError(t, rlp.DecodeBytes(enc, new(Block)), want)
		}
	}
}
