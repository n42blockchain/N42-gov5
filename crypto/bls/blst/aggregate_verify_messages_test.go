//go:build (android || (linux && amd64) || (linux && arm64) || (darwin && amd64) || (darwin && arm64) || (windows && amd64)) && !blst_disabled

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package blst

import (
	"testing"

	"github.com/n42blockchain/N42/crypto/bls/common"
)

// TestAggregateVerifyMessages: three keys, two messages of 56 bytes; the
// keys sharing a message are summed. A wrong message, a repeated message or
// a missing signer refuses.
func TestAggregateVerifyMessages(t *testing.T) {
	keys := make([]common.SecretKey, 3)
	for i := range keys {
		k, err := RandKey()
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = k
	}
	m1 := make([]byte, 56)
	m2 := make([]byte, 56)
	m2[55] = 1
	agg := AggregateSignatures([]common.Signature{keys[0].Sign(m1), keys[1].Sign(m1), keys[2].Sign(m2)})
	pk01 := AggregateMultiplePubkeys([]common.PublicKey{keys[0].PublicKey(), keys[1].PublicKey()})
	if !AggregateVerifyMessages(agg, []common.PublicKey{pk01, keys[2].PublicKey()}, [][]byte{m1, m2}) {
		t.Fatal("valid aggregate refused")
	}
	m3 := make([]byte, 56)
	m3[55] = 2
	if AggregateVerifyMessages(agg, []common.PublicKey{pk01, keys[2].PublicKey()}, [][]byte{m1, m3}) {
		t.Fatal("wrong message accepted")
	}
	if AggregateVerifyMessages(agg, []common.PublicKey{keys[0].PublicKey(), keys[1].PublicKey(), keys[2].PublicKey()}, [][]byte{m1, m1, m2}) {
		t.Fatal("repeated message accepted")
	}
	if AggregateVerifyMessages(agg, []common.PublicKey{keys[0].PublicKey(), keys[2].PublicKey()}, [][]byte{m1, m2}) {
		t.Fatal("missing signer accepted")
	}
}
