// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package ingest

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/transaction"
)

// The compact form keeps an absent amount apart from zero. Both readers of the
// feed count such a transaction as rejected and go on.
func TestIngestRefusesAbsentAmount(t *testing.T) {
	// marker, version, type, flags; chain id, nonce, gas, tip, cap, value, v, r, s
	full := []byte{0xff, 1, transaction.DynamicFeeTxType, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	_, err := decodeNative(full)
	require.NoError(t, err)
	for _, at := range []int{5, 8, 9, 10, 11, 12, 13} {
		raw := bytes.Clone(full)
		raw[at] = 0xff
		_, err := decodeNative(raw)
		require.ErrorContains(t, err, "lacks an amount", "byte %d", at)

		frame := binary.LittleEndian.AppendUint32(nil, 1)
		frame = append(binary.LittleEndian.AppendUint16(frame, uint16(len(raw))), raw...)
		frame = append(frame, make([]byte, 20)...)
		pool := &mockTxPool{}
		srv := NewServer("", pool, 10, 10)
		n, err := srv.readBatch(bytes.NewReader(frame))
		require.NoError(t, err)
		require.Zero(t, n)
		require.Zero(t, pool.Len())
		srv.hintOnly = true
		n, err = srv.readBatch(bytes.NewReader(frame))
		require.NoError(t, err)
		require.Zero(t, n)
	}
}
