// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Secret key material reaches the node as files only. A key given as a
// command-line value is visible in /proc/<pid>/cmdline and ps to every user
// on the host.

package main

import (
	"errors"
	"strings"

	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/common/secretfile"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/log"
)

// applySecretKeyFlags loads --dev.txgen.key-file into the config and warns
// about flags that carry a key in argv.
func applySecretKeyFlags(ctx *cli.Context, cfg *conf.Config) error {
	for _, name := range []string{"p2p.key", "node.key"} {
		if ctx.IsSet(name) {
			log.Warn("--"+name+" is ignored and exposes its value in the process command line; remove it",
				"networkKey", "--p2p.priv-key <file> or <datadir>/network-keys")
		}
	}
	if ctx.IsSet(DevTxGenKeyFlag.Name) {
		if devTxGenKeyFile != "" {
			return errors.New("--dev.txgen.key and --dev.txgen.key-file are both set; use only the file")
		}
		log.Warn("--dev.txgen.key exposes the faucet private key in the process command line (ps, /proc/<pid>/cmdline); use --dev.txgen.key-file (mode 0600). Test use only")
		return nil
	}
	if devTxGenKeyFile == "" {
		return nil
	}
	raw, err := secretfile.Read(devTxGenKeyFile)
	if err != nil {
		return err
	}
	cfg.DevCfg.TxGenKey = strings.TrimPrefix(strings.TrimSpace(string(raw)), "0x")
	return nil
}
