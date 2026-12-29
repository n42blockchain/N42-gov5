package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/crypto"
)

func TestNewFunderKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "funder.key")
	addr, err := newFunderKey(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", st.Mode().Perm())
	}
	key, err := crypto.LoadECDSA(path)
	if err != nil {
		t.Fatal(err)
	}
	if crypto.PubkeyToAddress(key.PublicKey) != addr {
		t.Error("address does not match the written key")
	}
	if _, err := newFunderKey(path); err == nil {
		t.Error("overwrote an existing key file")
	}
}
