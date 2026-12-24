package node

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/conf"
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

// A Start that fails before the sync services run leaves nothing for Close to
// wait for.
func TestCloseAfterFailedStartDoesNotWaitForSync(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer lis.Close()

	dir := t.TempDir()
	cfg := nodeTAuthRPCConfig(dir)
	cfg.P2PCfg.LocalIP = "127.0.0.1"
	cfg.NodeCfg.AuthPort = lis.Addr().(*net.TCPAddr).Port
	n, err := NewNode(nodeTNewContext(), cfg)
	require.NoError(t, err)
	require.Error(t, n.Start())

	begin := time.Now()
	require.NoError(t, n.Close())
	require.Less(t, time.Since(begin), 8*time.Second)
	require.True(t, nodeTDataDirFree(t, dir))
}

func TestStartedNodeStopsItsSyncServices(t *testing.T) {
	cfg := nodeTMinimalConfig(t.TempDir())
	cfg.P2PCfg.LocalIP = "127.0.0.1"
	n, err := NewNode(nodeTNewContext(), cfg)
	require.NoError(t, err)
	err = n.Start()
	launched := n.syncLaunched
	require.NoError(t, n.Close())
	require.NoError(t, err)
	require.True(t, launched)
}

const (
	nodeTLockChildDir   = "N42_TEST_LOCK_CHILD_DIR"
	nodeTLockChildReady = "lock child is ready"
)

// TestLockChild is the process that TestKilledNodeLeavesTheDataDirFree kills.
func TestLockChild(t *testing.T) {
	dir := os.Getenv(nodeTLockChildDir)
	if dir == "" {
		t.Skip("started by TestKilledNodeLeavesTheDataDirFree")
	}
	cfg := nodeTMinimalConfig(dir)
	cfg.P2PCfg.LocalIP = "127.0.0.1"
	n, err := NewNode(nodeTNewContext(), cfg)
	require.NoError(t, err)
	fmt.Println("\n" + nodeTLockChildReady)
	_, _ = io.Copy(io.Discard, os.Stdin) // until killed, or the parent is gone
	require.NoError(t, n.Close())
}

// The lock of a killed process is free for the next start.
func TestKilledNodeLeavesTheDataDirFree(t *testing.T) {
	dir := t.TempDir()
	child := exec.Command(os.Args[0], "-test.run=^TestLockChild$")
	child.Env = append(os.Environ(), nodeTLockChildDir+"="+dir)
	stdin, err := child.StdinPipe()
	require.NoError(t, err)
	defer stdin.Close()
	stdout, err := child.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, child.Start())
	defer func() { _ = child.Process.Kill() }()

	ready := false
	for out := bufio.NewScanner(stdout); !ready && out.Scan(); {
		ready = strings.Contains(out.Text(), nodeTLockChildReady)
	}
	require.True(t, ready, "the child did not open its node")
	cfg := nodeTMinimalConfig(dir)
	cfg.P2PCfg.LocalIP = "127.0.0.1"
	_, err = NewNode(nodeTNewContext(), cfg)
	require.ErrorIs(t, err, ErrDatadirUsed)

	require.NoError(t, child.Process.Kill())
	require.Error(t, child.Wait())
	n, err := NewNode(nodeTNewContext(), cfg)
	require.NoError(t, err)
	require.NoError(t, n.Close())
}

// A NewNode that fails after it took the lock gives the directory back.
func TestFailedNewNodeFreesTheDataDir(t *testing.T) {
	dir := t.TempDir()
	cfg := nodeTMCPConfig(dir, 0)
	cfg.MCPCfg.Enabled = false
	n, err := NewNode(nodeTNewContext(), cfg)
	require.NoError(t, err)
	require.NoError(t, n.Close())

	// The directory is bound to the n42 profile.
	_, err = NewNode(nodeTNewContext(), nodeTMinimalConfig(dir))
	require.ErrorContains(t, err, "datadir network binding mismatch")
	require.True(t, nodeTDataDirFree(t, dir), "lock kept after a failed NewNode")

	n, err = NewNode(nodeTNewContext(), cfg)
	require.NoError(t, err)
	require.NoError(t, n.Close())
}

// nodeTTree describes every file below dir but the lock: size, time, content.
func nodeTTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == dir || path == filepath.Join(dir, "LOCK") {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		sum := sha256.New()
		if !d.IsDir() {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err := io.Copy(sum, f); err != nil {
				return err
			}
		}
		tree[path] = fmt.Sprintf("%d %s %x", info.Size(), info.ModTime(), sum.Sum(nil))
		return nil
	}))
	return tree
}

// A NewNode refused for the lock has not opened the chain database, nor made
// the directories of the storage tiers.
func TestRefusedNewNodeLeavesTheDataDirAlone(t *testing.T) {
	refused := func(t *testing.T, dir string, cfg *conf.Config) {
		l := flock.New(filepath.Join(dir, "LOCK"))
		locked, err := l.TryLock()
		require.NoError(t, err)
		require.True(t, locked)
		before := nodeTTree(t, dir)
		_, err = NewNode(nodeTNewContext(), cfg)
		require.ErrorIs(t, err, ErrDatadirUsed)
		require.Equal(t, before, nodeTTree(t, dir))
		require.False(t, nodeTDataDirFree(t, dir), "the owner lost its lock")
		require.NoError(t, l.Unlock())
	}

	t.Run("empty", func(t *testing.T) {
		dir := t.TempDir()
		refused(t, dir, nodeTMinimalConfig(dir))
	})
	t.Run("with a chain", func(t *testing.T) {
		dir := t.TempDir()
		cfg := nodeTMinimalConfig(dir)
		n, err := NewNode(nodeTNewContext(), cfg)
		require.NoError(t, err)
		require.NoError(t, n.Close())
		refused(t, dir, cfg)
	})
	t.Run("storage tiers", func(t *testing.T) {
		dir := t.TempDir()
		cfg := nodeTMinimalConfig(dir)
		cfg.StorageTierCfg.Enabled = true
		cfg.StorageTierCfg.HotPath = filepath.Join(dir, "hot")
		refused(t, dir, cfg)
	})
}

// A NewNode that fails before the chain database is open gives the directory
// back too.
func TestNewNodeWithoutDatabaseFreesTheDataDir(t *testing.T) {
	dir := t.TempDir()
	cfg := nodeTMinimalConfig(dir)
	cfg.StorageTierCfg.Enabled = true // without a path
	_, err := NewNode(nodeTNewContext(), cfg)
	require.ErrorContains(t, err, "no tier paths configured")
	require.True(t, nodeTDataDirFree(t, dir))

	dir = t.TempDir()
	cfg = nodeTMinimalConfig(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "chaindata"), nil, 0o600)) // not a directory
	_, err = NewNode(nodeTNewContext(), cfg)
	require.Error(t, err)
	require.True(t, nodeTDataDirFree(t, dir))
}
