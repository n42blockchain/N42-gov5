// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"testing"

	"github.com/urfave/cli/v2"
)

// TestTxLookupRepairFlagParses: the startup TxLookup repair is on by default
// and --txlookup.repair=false turns it off through the node config.
func TestTxLookupRepairFlagParses(t *testing.T) {
	saved := DefaultConfig.NodeCfg.TxLookupRepairOff
	t.Cleanup(func() { DefaultConfig.NodeCfg.TxLookupRepairOff = saved })
	for _, tc := range []struct {
		args    []string
		wantOff bool
	}{
		{nil, false},
		{[]string{"--txlookup.repair"}, false},
		{[]string{"--txlookup.repair=true"}, false},
		{[]string{"--txlookup.repair=false"}, true},
	} {
		DefaultConfig.NodeCfg.TxLookupRepairOff = false
		var flagOn bool
		app := &cli.App{
			Name:  "n42-test",
			Flags: nodeFlg,
			Action: func(ctx *cli.Context) error {
				flagOn = ctx.Bool("txlookup.repair")
				return nil
			},
		}
		if err := app.Run(append([]string{"n42-test"}, tc.args...)); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if got := DefaultConfig.NodeCfg.TxLookupRepairOff; got != tc.wantOff {
			t.Fatalf("%v: TxLookupRepairOff = %v, want %v", tc.args, got, tc.wantOff)
		}
		if flagOn == tc.wantOff {
			t.Fatalf("%v: flag value %v disagrees with config", tc.args, flagOn)
		}
	}
}
