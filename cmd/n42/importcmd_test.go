package main

import (
	"bytes"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/ethel"
)

func TestEngineWithdrawalsPreservesWireFields(t *testing.T) {
	address := types.HexToAddress("0x000000000000000000000000000000000000c0de")
	converted := engineWithdrawals([]*ethel.Withdrawal{{
		Index:     3,
		Validator: 5,
		Address:   address,
		Amount:    7,
	}})
	if len(converted) != 1 {
		t.Fatalf("withdrawal count = %d, want 1", len(converted))
	}
	got := converted[0]
	if uint64(got.Index) != 3 || uint64(got.ValidatorIndex) != 5 || got.Address != address || uint64(got.Amount) != 7 {
		t.Fatalf("converted withdrawal = %#v", got)
	}
}

func TestSplitRLPBlocks(t *testing.T) {
	one, two := []byte{0xc2, 1, 2}, []byte{0xc1, 3}
	got, err := splitRLPBlocks(append(append([]byte{}, one...), two...))
	if err != nil || len(got) != 2 || !bytes.Equal(got[0], one) || !bytes.Equal(got[1], two) {
		t.Fatalf("got %x, %v", got, err)
	}
	for _, bad := range [][]byte{nil, {0xc2, 1}, {0xc1, 3, 0x05}} {
		if got, err := splitRLPBlocks(bad); err == nil {
			t.Fatalf("%x gave %x, want an error", bad, got)
		}
	}
}
