// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/node"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

func init() {
	dbCommand.Subcommands = append(dbCommand.Subcommands, &cli.Command{
		Name:   "verify-qmdb",
		Usage:  "Check every live state entry against the state root (read-only, node stopped)",
		Action: verifyQMDB,
		Flags:  []cli.Flag{DataDirFlag},
		Description: `Loads the QMDB forest, compares its root with the stored one and checks every
live entry against the leaves of its twig, and those against the twig's root.
Ends at the first damage and names the twig or slot.

NOT looked at: the leaves of twigs without a live entry (their stored roots are
checked) and everything outside the QMDB tables. OK says nothing about those.

Refuses to run while a node uses the directory, and keeps a node from starting
on it meanwhile. Writes nothing.`,
	})
}

func verifyQMDB(cliCtx *cli.Context) error {
	dir := cliCtx.String(DataDirFlag.Name)
	// Every node makes LOCK at its start; none is made here.
	if _, err := os.Stat(filepath.Join(dir, "LOCK")); err == nil {
		lock := flock.New(filepath.Join(dir, "LOCK"))
		if ok, err := lock.TryLock(); err != nil {
			return err
		} else if !ok {
			return node.ErrDatadirUsed
		}
		defer func() { _ = lock.Unlock() }()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db, err := mdbx.NewMDBX(log2.New()).Path(filepath.Join(dir, "chaindata")).Label(kv.ChainDB).Readonly().Open(cliCtx.Context)
	if err != nil {
		return err
	}
	defer db.Close()
	return db.View(cliCtx.Context, func(tx kv.Tx) error {
		number, hash, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("no QMDB state in this directory")
		}
		commitment.PreloadQMDB(cliCtx.Context, db)
		rc := commitment.NewQMDBRootComputer()
		rc.SetCold(tx)
		if err := rc.LoadFrom(tx); err != nil {
			return err
		}
		stored, err := tx.GetOne(qmdb.MetaTable, []byte("root"))
		if err != nil {
			return err
		}
		if root := rc.Root(); root != types.BytesToHash(stored) {
			return fmt.Errorf("the forest has root %x, the stored one is %x", root, stored)
		}
		if err := rc.Tree().VerifyPersistedValues(tx); err != nil {
			return err
		}
		fmt.Printf("OK block %d %x root %x, %d live entries\n", number, hash, stored, rc.Tree().LiveCount())
		return nil
	})
}
