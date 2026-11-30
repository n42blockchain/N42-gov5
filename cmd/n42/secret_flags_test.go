// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build unix

package main

import (
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/conf"
)

func secretFlagsCtx(t *testing.T, args ...string) *cli.Context {
	t.Helper()
	devTxGenKeyFile = ""
	t.Cleanup(func() { devTxGenKeyFile = "" })
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	var dummy string
	for _, f := range []cli.Flag{DevTxGenKeyFileFlag, &cli.StringFlag{Name: DevTxGenKeyFlag.Name, Destination: &dummy},
		&cli.StringFlag{Name: "p2p.key"}, &cli.StringFlag{Name: "node.key"}} {
		if err := f.Apply(fs); err != nil {
			t.Fatal(err)
		}
	}
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return cli.NewContext(cli.NewApp(), fs, nil)
}

const testFaucetKey = "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"

func TestDevTxGenKeyFileLoaded(t *testing.T) {
	p := filepath.Join(t.TempDir(), "faucet.key")
	if err := os.WriteFile(p, []byte("0x"+testFaucetKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var cfg conf.Config
	if err := applySecretKeyFlags(secretFlagsCtx(t, "--dev.txgen.key-file", p), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.DevCfg.TxGenKey != testFaucetKey {
		t.Fatalf("TxGenKey not loaded from the file")
	}
}

func TestDevTxGenKeyFileRefusedWhenShared(t *testing.T) {
	p := filepath.Join(t.TempDir(), "faucet.key")
	if err := os.WriteFile(p, []byte(testFaucetKey), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	var cfg conf.Config
	if err := applySecretKeyFlags(secretFlagsCtx(t, "--dev.txgen.key-file", p), &cfg); err == nil {
		t.Fatal("0644 faucet key file accepted")
	}
	if cfg.DevCfg.TxGenKey != "" {
		t.Fatal("key loaded from a refused file")
	}
}

func TestDevTxGenKeyAndFileConflict(t *testing.T) {
	p := filepath.Join(t.TempDir(), "faucet.key")
	if err := os.WriteFile(p, []byte(testFaucetKey), 0o600); err != nil {
		t.Fatal(err)
	}
	var cfg conf.Config
	if err := applySecretKeyFlags(secretFlagsCtx(t, "--dev.txgen.key", testFaucetKey, "--dev.txgen.key-file", p), &cfg); err == nil {
		t.Fatal("both flags accepted")
	}
}

func TestDeprecatedKeyFlagsOnlyWarn(t *testing.T) {
	var cfg conf.Config
	if err := applySecretKeyFlags(secretFlagsCtx(t, "--p2p.key", "aa", "--node.key", "bb"), &cfg); err != nil {
		t.Fatal(err)
	}
}
