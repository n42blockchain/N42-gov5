// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The manifest is replaced as a whole and leaves no other file; when it cannot
// be written, the old one stays.
func TestWriteFileSynced(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "network.json")
	for _, text := range []string{"a longer first text", "second"} {
		require.NoError(t, writeFileSynced(path, []byte(text), 0o644))
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, text, string(got))
	}
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)

	if os.Geteuid() == 0 {
		t.Skip("root writes into a directory without write permission")
	}
	require.NoError(t, os.Chmod(dir, 0o500))
	defer os.Chmod(dir, 0o700)
	require.Error(t, writeFileSynced(path, []byte("third"), 0o644))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "second", string(got))
}
