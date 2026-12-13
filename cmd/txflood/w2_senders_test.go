// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"bufio"
	"os"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/crypto"
)

// TestW2SenderSet checks deriveKey at offset 900000 against the W2 package's
// shared sender list (N42_W2_SENDERS). Addresses only; no key material is read
// or printed.
func TestW2SenderSet(t *testing.T) {
	path := os.Getenv("N42_W2_SENDERS")
	if path == "" {
		t.Skip("N42_W2_SENDERS not set")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := senderOffset
	senderOffset = 900000
	defer func() { senderOffset = old }()
	sc := bufio.NewScanner(f)
	n, bad := 0, 0
	for sc.Scan() {
		want := strings.ToLower(strings.TrimSpace(sc.Text()))
		got := strings.ToLower(crypto.PubkeyToAddress(deriveKey(n).PublicKey).Hex())
		if got != want {
			bad++
			if bad <= 5 {
				t.Errorf("index %d: derived %s want %s", n, got, want)
			}
		}
		n++
	}
	if n != 18750 {
		t.Errorf("%d addresses, want 18750", n)
	}
	t.Logf("compared %d addresses, %d differ", n, bad)
}
