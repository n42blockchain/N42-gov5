//go:build !windows

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"os"
	"syscall"
)

// hasOneName reports whether no other directory entry leads to the file.
func hasOneName(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}
