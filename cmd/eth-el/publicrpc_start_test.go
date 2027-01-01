package main

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
)

// TestStartEndsWithoutTheWantedRPC: a public RPC that was asked for and can't be
// served ends the start before any service runs. The first service that runs
// fails on its unknown mode, which ends the other starts.
func TestStartEndsWithoutTheWantedRPC(t *testing.T) {
	const first = `unknown mode "bogus"`
	for _, c := range []struct {
		want string
		args []string
	}{
		{"chain 1 is a public network", []string{"--publicrpc.enabled", "--publicrpc.testing"}},
		{"DATC archive", []string{"--publicrpc.enabled", "--publicrpc.datc", "/nonexistent"}},
		{first, []string{"--publicrpc.enabled"}},
		{first, []string{"--publicrpc.testing"}},
	} {
		app := &cli.App{Flags: flags(), Action: run}
		args := append([]string{"eth-el", "--datadir", t.TempDir(), "--storage.mapsize.gb", "1", "--bootstrap.mode", "bogus"}, c.args...)
		require.ErrorContains(t, app.Run(args), c.want, c.args)
	}
}
