// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build unix

package p2p

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/conf"
)

// A network key file other users can read is refused, by path and in the
// datadir default; the error never quotes the key.
func TestNetworkKeyRefusesSharedFile(t *testing.T) {
	const key = "1111111111111111111111111111111111111111111111111111111111111111"
	dir := t.TempDir()
	p := filepath.Join(dir, "network-keys")
	if err := os.WriteFile(p, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := privKeyFromFile(p); err == nil || strings.Contains(err.Error(), key) {
		t.Fatalf("0644 network key: err = %v", err)
	}
	if _, err := privKey(&conf.P2PConfig{DataDir: dir}); err == nil {
		t.Fatal("0644 datadir network-keys accepted")
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := privKey(&conf.P2PConfig{DataDir: dir}); err != nil {
		t.Fatalf("0600 network-keys refused: %v", err)
	}
}
