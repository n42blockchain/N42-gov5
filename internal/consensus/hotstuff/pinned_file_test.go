// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"testing"
)

// readPinned reads a shared vector file. One that is missing or has another
// content than the pinned one fails the test.
func readPinned(t *testing.T, path, want string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != want {
		t.Fatalf("%s sha256 %x, want %s", path, sum, want)
	}
	return raw
}
