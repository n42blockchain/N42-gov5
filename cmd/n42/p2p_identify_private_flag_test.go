package main

import (
	"testing"

	"github.com/urfave/cli/v2"
)

// TestP2PIdentifyPrivateFlagParses checks that --p2p.identify-private is
// registered with the p2p flags, defaults to off and sets
// P2PCfg.IdentifyPrivate when given.
func TestP2PIdentifyPrivateFlagParses(t *testing.T) {
	orig := DefaultConfig.P2PCfg.IdentifyPrivate
	t.Cleanup(func() { DefaultConfig.P2PCfg.IdentifyPrivate = orig })

	found := false
	for _, f := range p2pFlags {
		if f == P2PIdentifyPrivate {
			found = true
		}
	}
	if !found {
		t.Fatal("P2PIdentifyPrivate is not in p2pFlags")
	}

	run := func(args ...string) bool {
		DefaultConfig.P2PCfg.IdentifyPrivate = false
		app := &cli.App{
			Flags:  []cli.Flag{P2PIdentifyPrivate},
			Action: func(*cli.Context) error { return nil },
		}
		if err := app.Run(append([]string{"n42"}, args...)); err != nil {
			t.Fatalf("app.Run(%v): %v", args, err)
		}
		return DefaultConfig.P2PCfg.IdentifyPrivate
	}
	if run() {
		t.Fatal("identify-private must default to off")
	}
	if !run("--p2p.identify-private") {
		t.Fatal("--p2p.identify-private did not set P2PCfg.IdentifyPrivate")
	}
}
