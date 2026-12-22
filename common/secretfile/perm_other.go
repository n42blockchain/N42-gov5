// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build !unix

package secretfile

import "os"

// Windows has no Unix mode bits: file ACLs guard key files there.
const permChecked = false

func ownerUID(os.FileInfo) (int, bool) { return 0, false }
