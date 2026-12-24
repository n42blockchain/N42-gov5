// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/conf"
)

// A limit counts as given when a flag or the config file names it, also with the
// number that is the flag's default. The file is read over the flags, as before.
func TestGivenPoolLimitsAreKept(t *testing.T) {
	const mib64 = 64 << 20
	saved := DefaultConfig.TxPoolCfg
	defer func() { DefaultConfig.TxPoolCfg = saved }()
	for _, c := range []struct {
		name, yaml string
		args       []string
		want       [6]uint64 // account slots, global slots, account queue, global queue, bytes of either on Profile 1
	}{
		{"nothing given", "", nil, [6]uint64{16, 16384, 1024, 8192, mib64, mib64}},
		{"flags", "", []string{"--txpool.accountqueue=64", "--txpool.globalslots=7", "--txpool.pendingbytes=1000"}, [6]uint64{16, 7, 64, 8192, 1000, mib64}},
		{"file", "txpool:\n  global_queue: 1024\n  account_slots: 5\n  queue_bytes: 2000\n", nil, [6]uint64{5, 16384, 1024, 1024, mib64, 2000}},
		{"file without the pool", "node:\n  miner: false\n", nil, [6]uint64{16, 16384, 1024, 8192, mib64, mib64}},
		{"file over flag", "txpool:\n  global_queue: 9\n", []string{"--txpool.globalqueue=8", "--txpool.accountslots=3"}, [6]uint64{3, 16384, 1024, 9, mib64, mib64}},
	} {
		t.Run(c.name, func(t *testing.T) {
			DefaultConfig.TxPoolCfg = conf.DefaultTxPoolConfig()
			app := &cli.App{Name: "t", Flags: txpoolFlags, Action: func(ctx *cli.Context) error {
				keepGivenPoolLimits(ctx, &DefaultConfig.TxPoolCfg)
				if c.yaml == "" {
					return nil
				}
				file := filepath.Join(t.TempDir(), "n42.yaml")
				if err := os.WriteFile(file, []byte(c.yaml), 0o600); err != nil {
					return err
				}
				cfg := conf.Config{TxPoolCfg: DefaultConfig.TxPoolCfg}
				err := loadConfigOverFlags(ctx, file, &cfg)
				DefaultConfig.TxPoolCfg = cfg.TxPoolCfg
				return err
			}}
			if err := app.Run(append([]string{"t"}, c.args...)); err != nil {
				t.Fatal(err)
			}
			got := DefaultConfig.TxPoolCfg
			got.FillLimits(true)
			if l := [6]uint64{got.AccountSlots, got.GlobalSlots, got.AccountQueue, got.GlobalQueue, got.PendingBytes, got.QueueBytes}; l != c.want {
				t.Fatalf("limits %v, want %v", l, c.want)
			}
			if got.Lifetime != conf.DefaultTxPoolConfig().Lifetime {
				t.Fatalf("lifetime %v changed", got.Lifetime)
			}
		})
	}
	for name := range txPoolLimitFlags {
		found := false
		for _, f := range txpoolFlags {
			found = found || f.Names()[0] == name
		}
		if !found {
			t.Errorf("no flag --%s", name)
		}
	}
}

// The start itself drops the flags' defaults, with and without a config file.
func TestAppRunKeepsOnlyGivenPoolLimits(t *testing.T) {
	tmp := t.TempDir()
	dir, file := filepath.Join(tmp, "d"), filepath.Join(tmp, "n42.yaml")
	if err := os.WriteFile(file, []byte("node:\n  profile: bogus\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--profile", "bogus"}, {"--config", file}} {
		out := runGuardChild(t, dir, nil, append(args, "--data.dir", dir, "--txpool.accountqueue", "64")...)
		if !strings.Contains(out, "Pool limits: 0 0 64 0\n") {
			t.Fatalf("%v:\n%s", args, out)
		}
	}
}
