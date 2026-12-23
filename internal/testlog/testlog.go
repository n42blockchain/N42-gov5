//go:build unix

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

// Package testlog lets a test read the lines the node logs.
package testlog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// Lines runs fn and returns the lines written to standard error meanwhile that
// contain text. The logger holds that file, so the descriptor itself is redirected.
// The test must not run beside others.
func Lines(t testing.TB, text string, fn func()) []string {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	saved, err := unix.Dup(2)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Dup2(int(f.Fd()), 2); err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			_ = unix.Dup2(saved, 2)
			_ = unix.Close(saved)
		}()
		fn()
	}()
	data, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(string(data), "\n") {
		if strings.Contains(l, text) {
			lines = append(lines, l)
		}
	}
	return lines
}
