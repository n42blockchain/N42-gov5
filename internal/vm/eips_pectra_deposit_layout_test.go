// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package vm

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// TestParseDepositLogStrictLayout pins the EIP-6110 layout check: the data is
// exactly 576 bytes and the five head offsets are 160/256/320/384/512.
func TestParseDepositLogStrictLayout(t *testing.T) {
	topics := []types.Hash{DepositEventSignature}
	valid := makeValidDepositLogData(t)
	if _, err := ParseDepositLog(topics, valid); err != nil {
		t.Fatalf("valid layout refused: %v", err)
	}

	cases := map[string]func([]byte) []byte{
		"pubkey offset 0xc0": func(d []byte) []byte { d[31] = 0xc0; return d },
		"index offset 0x220": func(d []byte) []byte { d[4*32+30] = 0x02; d[4*32+31] = 0x20; return d },
		"high offset byte":   func(d []byte) []byte { d[0] = 0x01; return d },
		"608 bytes":          func(d []byte) []byte { return append(d, make([]byte, 32)...) },
		"575 bytes":          func(d []byte) []byte { return d[:575] },
	}
	for name, mutate := range cases {
		d := mutate(append([]byte(nil), valid...))
		if _, err := ParseDepositLog(topics, d); err != errInvalidDepositLog {
			t.Errorf("%s: got %v, want errInvalidDepositLog", name, err)
		}
	}
}
