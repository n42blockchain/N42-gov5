package main

import (
	"testing"

	"github.com/urfave/cli/v2"
)

func TestCaplinPrivateFlags(t *testing.T) {
	app := &cli.App{Flags: flags(), Action: func(c *cli.Context) error {
		cfg := assembleConfig(c).Beacon
		if cfg.ConfigFile != "minimal.yaml" || !cfg.NoDiscovery || cfg.StaticPeer != "peer-address" {
			t.Fatal("private network options lost")
		}
		return nil
	}}
	if err := app.Run([]string{"eth-el", "--datadir", t.TempDir(), "--caplin.config", "minimal.yaml", "--caplin.nodiscover", "--caplin.peer", "peer-address"}); err != nil {
		t.Fatal(err)
	}
}
