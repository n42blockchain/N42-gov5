// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"strings"
	"testing"
)

func TestDecodeHeaderRefusesHex(t *testing.T) {
	for _, in := range []string{"0xc0", "0XC0\n", "  0xc0"} {
		if _, err := decodeHeader([]byte(in), FileHeader); err == nil || !strings.Contains(err.Error(), "hex-encoded") {
			t.Fatalf("%q: got %v", in, err)
		}
	}
}
