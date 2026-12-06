// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package block

import (
	"testing"

	"github.com/n42blockchain/N42/common/transaction"
)

// legacyFallbackBody builds a compact body the way earlier versions did: txs
// the compact codec does not cover were stored as protobuf.
func legacyFallbackBody(t *testing.T, txs []*transaction.Transaction) []byte {
	t.Helper()
	buf := []byte{compactBodyMarker, compactBodyVersion}
	buf = rcAppendUvarint(buf, uint64(len(txs)))
	for i, tx := range txs {
		enc := tx.MarshalCompactStorage()
		if enc == nil {
			var err error
			if enc, err = tx.Marshal(); err != nil {
				t.Fatalf("proto marshal %d: %v", i, err)
			}
		}
		buf = rcAppendUvarint(buf, uint64(len(enc)))
		buf = append(buf, enc...)
	}
	buf = rcAppendUvarint(buf, 0) // verifiers
	buf = rcAppendUvarint(buf, 0) // rewards
	buf = rcAppendUvarint(buf, 0) // zk proof
	return buf
}

func TestCompactBodyUncoveredTxTypesRoundTrip(t *testing.T) {
	txs := sampleTxsOneOfEach(t) // legacy, access-list, dynamic-fee, blob, set-code
	enc, err := (&Body{Txs: txs}).MarshalCompact()
	if err != nil {
		t.Fatal(err)
	}
	var got Body
	if err := got.UnmarshalCompact(enc); err != nil {
		t.Fatal(err)
	}
	if len(got.Txs) != len(txs) {
		t.Fatalf("decoded %d txs, want %d", len(got.Txs), len(txs))
	}
	for i := range txs {
		if got.Txs[i].Hash() != txs[i].Hash() {
			t.Fatalf("tx %d (type %d): hash %x, want %x", i, txs[i].Type(), got.Txs[i].Hash(), txs[i].Hash())
		}
	}
	// The uncovered types are stored as EIP-2718, not protobuf.
	for _, tx := range txs {
		if tx.MarshalCompactStorage() != nil {
			continue
		}
		want, err := transaction.EncodeEthereumTransaction(tx)
		if err != nil {
			t.Fatal(err)
		}
		if !bytesContains(enc, want) {
			t.Fatalf("type %d: body does not embed its EIP-2718 bytes", tx.Type())
		}
	}
}

func TestCompactBodyReadsOldProtoFallback(t *testing.T) {
	txs := sampleTxsOneOfEach(t)
	var got Body
	if err := got.UnmarshalCompact(legacyFallbackBody(t, txs)); err != nil {
		t.Fatal(err)
	}
	if len(got.Txs) != len(txs) {
		t.Fatalf("decoded %d txs, want %d", len(got.Txs), len(txs))
	}
	for i := range txs {
		if got.Txs[i].Hash() != txs[i].Hash() {
			t.Fatalf("old-format tx %d (type %d): hash mismatch", i, txs[i].Type())
		}
	}
}

func bytesContains(hay, needle []byte) bool {
	for i := 0; i+len(needle) <= len(hay); i++ {
		if string(hay[i:i+len(needle)]) == string(needle) {
			return true
		}
	}
	return false
}
