//go:build windows

// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import "os"

// hasOneName cannot be answered here, so page:N is refused.
func hasOneName(os.FileInfo) bool { return false }
