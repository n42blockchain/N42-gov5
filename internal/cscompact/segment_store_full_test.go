//go:build linux

package cscompact

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSegmentStoreFullDisk: a segment whose data or index entry can't be
// written is an error, and the store has no entry for it.
func TestSegmentStoreFullDisk(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Symlink("/dev/full", filepath.Join(dir, "data.0000.cdat")))
	w, err := NewSegmentStoreWriter(dir, "data")
	require.NoError(t, err)
	defer w.Close()
	_, err = w.WriteSegment([]byte("segment"), "")
	require.ErrorIs(t, err, syscall.ENOSPC)
	require.Zero(t, w.SegmentCount())

	require.NoError(t, os.Symlink("/dev/full", filepath.Join(dir, "index.cidx")))
	w, err = NewSegmentStoreWriter(dir, "index")
	require.NoError(t, err)
	defer w.Close()
	_, err = w.WriteSegment([]byte("segment"), "")
	require.ErrorIs(t, err, syscall.ENOSPC)
}

// TestAppendToFileCutsBack: a part that fails leaves nothing of the entry. The
// size limit of the process lets a write end in the middle of the second part.
func TestAppendToFileCutsBack(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, appendToFile(f, []byte("first")))

	var old syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old))
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 10, Max: old.Max}))
	err = appendToFile(f, []byte("abc"), []byte("defghi"))
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old))
	require.ErrorIs(t, err, syscall.EFBIG)
	got, err := os.ReadFile(f.Name())
	require.NoError(t, err)
	require.Equal(t, "first", string(got))
}
