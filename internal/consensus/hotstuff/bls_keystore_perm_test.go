// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build unix

package hotstuff

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/common/types"
)

// A BLS key file other users can read is refused, and the error never
// quotes the key.
func TestLoadBLSKeyRefusesSharedFile(t *testing.T) {
	dir := t.TempDir()
	addr := types.Address{0x42}
	sk, err := bls.RandKey()
	if err != nil {
		t.Fatal(err)
	}
	secret := hex.EncodeToString(sk.Marshal())
	p := filepath.Join(dir, "bls_"+strings.ToLower(addr.Hex())+".key")
	if err := os.WriteFile(p, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = LoadBLSKeyFromDir(dir, addr)
	if err == nil {
		t.Fatal("0644 BLS key file accepted")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatal("error leaks the key")
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadBLSKeyFromDir(dir, addr); err != nil {
		t.Fatalf("0600 BLS key file refused: %v", err)
	}
}

// A malformed key file's error does not quote any byte of it.
func TestLoadBLSKeyBadHexErrorQuotesNothing(t *testing.T) {
	dir := t.TempDir()
	addr := types.Address{0x43}
	p := filepath.Join(dir, "bls_"+strings.ToLower(addr.Hex())+".key")
	if err := os.WriteFile(p, []byte("Q"+strings.Repeat("ab", 31)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadBLSKeyFromDir(dir, addr)
	if err == nil || strings.Contains(err.Error(), "Q") {
		t.Fatalf("err = %v", err)
	}
}
