// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Package secretfile reads key material from files that only the running
// user can access. Secrets reach the node as files, never as command-line
// values (visible in /proc/<pid>/cmdline and ps to every user) or log lines.

package secretfile

import (
	"fmt"
	"io"
	"os"
)

// Read returns the contents of the secret file at path. On Unix it refuses a
// file that is not a regular file, that group or others can read, write or
// execute (any bit in 0o077), or that another user owns. Errors name the path
// and the mode, never the contents.
func Read(path string) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- operator-supplied key path
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if err := checkMode(path, fi); err != nil {
		return nil, err
	}
	return io.ReadAll(f)
}

func checkMode(path string, fi os.FileInfo) error {
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("secret file %s: not a regular file", path)
	}
	if !permChecked {
		return nil
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("secret file %s: mode %04o lets other users access it; run chmod 600 %s", path, perm, path)
	}
	if uid, ok := ownerUID(fi); ok && uid != os.Geteuid() {
		return fmt.Errorf("secret file %s: owned by uid %d, not by this process (uid %d)", path, uid, os.Geteuid())
	}
	return nil
}
