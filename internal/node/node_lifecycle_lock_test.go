package node

import (
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
)

func nodeTDataDirFree(t *testing.T, dir string) bool {
	t.Helper()
	l := flock.New(filepath.Join(dir, "LOCK"))
	free, err := l.TryLock()
	require.NoError(t, err)
	require.NoError(t, l.Unlock())
	return free
}

// The node owns the lock of its data directory from NewNode to Close.
func TestNodeHoldsDataDirLockUntilClose(t *testing.T) {
	dir := t.TempDir()
	cfg := nodeTMinimalConfig(dir)
	cfg.P2PCfg.LocalIP = "127.0.0.1"
	n, err := NewNode(nodeTNewContext(), cfg)
	require.NoError(t, err)

	// Also after a garbage collection.
	for i := 0; i < 5; i++ {
		runtime.GC()
		time.Sleep(20 * time.Millisecond)
	}
	held := !nodeTDataDirFree(t, dir)
	require.NoError(t, n.Close())
	require.True(t, held, "lock lost while the node is open")
	require.True(t, nodeTDataDirFree(t, dir), "lock kept after Close")

	n, err = NewNode(nodeTNewContext(), cfg)
	require.NoError(t, err)
	require.NoError(t, n.Close())
}
