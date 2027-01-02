package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
)

// TestStagedDownloadRefusesEngineAPI: the pair is refused before anything is
// opened, in any order of the flags, and the Engine API is on by default.
func TestStagedDownloadRefusesEngineAPI(t *testing.T) {
	t.Setenv("N42_STAGED", "1")
	dir := t.TempDir()
	for _, args := range [][]string{
		{"--hashed-canonical"},
		{"--hashed-canonical", "--engine.enabled"},
		{"--engine.enabled=true", "--hashed-canonical"},
		{"--engine.enabled=false", "--caplin.enabled", "--hashed-canonical"},
	} {
		app := &cli.App{Flags: flags(), Action: run}
		require.ErrorIs(t, app.Run(append([]string{"eth-el", "--datadir", dir}, args...)), errStagedEngine, args)
	}
	left, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, left)
}
