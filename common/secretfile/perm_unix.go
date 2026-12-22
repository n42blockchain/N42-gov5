// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build unix

package secretfile

import (
	"os"
	"syscall"
)

const permChecked = true

func ownerUID(fi os.FileInfo) (int, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}
