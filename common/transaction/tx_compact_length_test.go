// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package transaction

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

// A length is held to the bytes that are left before anything is made from it.
func TestCompactTxRefusesLengthBeyondInput(t *testing.T) {
	// marker, version, type, flags; chain id, nonce, gas, tip, cap, value
	head := func(flags byte) []byte {
		return []byte{compactTxMarker, compactTxVersion, DynamicFeeTxType, flags, 0, 0, 0, 0, 0, 0, 0}
	}
	oneEntry := append([]byte{1}, make([]byte, 20)...)
	for _, n := range []uint64{4, 1 << 40, 1<<63 - 1, 1 << 63, 1<<64 - 1} {
		length := binary.AppendUvarint(nil, n)
		for name, b := range map[string][]byte{
			"data":         append(head(tcfData), length...),
			"sign":         append(head(tcfSign), length...),
			"access list":  append(head(tcfAccessList), length...),
			"storage keys": append(append(head(tcfAccessList), oneEntry...), length...),
		} {
			err := new(Transaction).Unmarshal(append(b, 1, 2, 3))
			require.ErrorContains(t, err, "truncated", "%s, length %d", name, n)
		}
	}
}
