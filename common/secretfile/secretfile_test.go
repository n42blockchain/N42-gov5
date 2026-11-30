// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build unix

package secretfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadOwnerOnlyFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "k")
	if err := os.WriteFile(p, []byte("abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Read(p)
	if err != nil || string(got) != "abc\n" {
		t.Fatalf("Read = %q, %v", got, err)
	}
	if err := os.Chmod(p, 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(p); err != nil {
		t.Fatalf("0400 refused: %v", err)
	}
}

func TestReadRefusesSharedModes(t *testing.T) {
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o660, 0o601, 0o610} {
		p := filepath.Join(t.TempDir(), "k")
		if err := os.WriteFile(p, []byte("topsecret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		_, err := Read(p)
		if err == nil {
			t.Fatalf("mode %04o accepted", mode)
		}
		if strings.Contains(err.Error(), "topsecret") {
			t.Fatalf("error leaks the contents: %v", err)
		}
	}
}

func TestReadRefusesDirectory(t *testing.T) {
	if _, err := Read(t.TempDir()); err == nil {
		t.Fatal("directory accepted")
	}
}

func TestReadMissing(t *testing.T) {
	if _, err := Read(filepath.Join(t.TempDir(), "none")); !os.IsNotExist(err) {
		t.Fatalf("missing file: %v", err)
	}
}
