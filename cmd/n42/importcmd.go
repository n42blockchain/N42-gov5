// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/rlp"
	"github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/internal/ethel"
	"github.com/n42blockchain/N42/internal/node"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	libLog "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

var importCommand = &cli.Command{
	Name:      "import",
	Usage:     "Import Ethereum RLP-encoded blocks into an eth-el datadir",
	ArgsUsage: "<blocks.rlp>",
	Flags: []cli.Flag{
		DataDirFlag,
		ChainFlag,
		ProfileFlag,
	},
	Action: importRLPBlocks,
}

// importRLPBlocks imports one file: a single block, as in Hive's ordered
// /blocks/0001.rlp … files, or several one after another, as in /chain.rlp.
// It stops at the first block that fails; the blocks before it stay. Blocks
// take the path eth-el uses for blocks synced from peers, on every fork from
// Frontier on; proof-of-work seals aren't checked.
func importRLPBlocks(cliCtx *cli.Context) error {
	path := cliCtx.Args().First()
	if path == "" {
		return fmt.Errorf("must supply an RLP block file")
	}
	profile, err := params.ResolveExecutionProfile(DefaultConfig.NodeCfg.Profile)
	if err != nil {
		return err
	}
	if !profile.IsEthereumEL() {
		return fmt.Errorf("RLP import requires --profile eth")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read RLP blocks %q: %w", path, err)
	}
	blocks, err := splitRLPBlocks(raw)
	if err != nil {
		return fmt.Errorf("decode RLP blocks %q: %w", path, err)
	}

	lock := flock.New(filepath.Join(DefaultConfig.NodeCfg.DataDir, "LOCK"))
	if locked, err := lock.TryLock(); err != nil {
		return err
	} else if !locked {
		return fmt.Errorf("datadir %s is in use", DefaultConfig.NodeCfg.DataDir)
	}
	defer func() { _ = lock.Unlock() }()
	// With eth-el's tables: `n42 init` creates only the native ones.
	db, err := mdbx.NewMDBX(libLog.New("module", "import")).
		Path(filepath.Join(DefaultConfig.NodeCfg.DataDir, "chaindata")).
		Label(kv.ChainDB).
		WithTableCfg(ethel.ChainTableCfg).
		Open(cliCtx.Context)
	if err != nil {
		return err
	}
	defer db.Close()
	importer, err := newRLPImporter(cliCtx.Context, db)
	if err != nil {
		return err
	}
	for i, one := range blocks {
		if err := importer.importBlock(cliCtx.Context, one); err != nil {
			return fmt.Errorf("import %q, block %d of the file: %w", path, i+1, err)
		}
	}
	return nil
}

// splitRLPBlocks cuts a file of concatenated RLP blocks into its blocks.
func splitRLPBlocks(raw []byte) ([][]byte, error) {
	var blocks [][]byte
	for len(raw) > 0 {
		_, rest, err := rlp.SplitList(raw)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, raw[:len(raw)-len(rest)])
		raw = rest
	}
	if len(blocks) == 0 {
		return nil, fmt.Errorf("no blocks")
	}
	return blocks, nil
}

type rlpImporter struct{ v1 *api.EngineAPIV1 }

// newRLPImporter returns an importer into db, which `n42 init --profile eth`
// has given its genesis.
func newRLPImporter(ctx context.Context, db kv.RwDB) (*rlpImporter, error) {
	var cfg *params.ChainConfig
	if err := db.Update(ctx, func(tx kv.RwTx) error {
		genesis, err := rawdb.ReadCanonicalHash(tx, 0)
		if err != nil {
			return err
		}
		if cfg, err = rawdb.ReadChainConfig(tx, genesis); err != nil {
			return err
		}
		if err := node.ValidateDataDirNetworkBinding(&DefaultConfig, cfg, &genesis); err != nil {
			return err
		}
		// The genesis is written without its hashed leaves.
		if head := rawdb.ReadCurrentFullBlockNumber(tx); head == nil || *head == 0 {
			return ethel.RebuildHashedState(tx)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	engine := ethel.NewEthReplayEngine(cfg)
	v1 := api.NewEngineAPIV1(api.NewBlockChainAPI(api.NewAPI(nil, db, engine, ethel.NewMemoryTxPool(), nil, cfg)))
	v1.SetStateAdapter(api.NewEngineStateAdapter(db, nil, cfg, engine).WithHeadMarker(true))
	return &rlpImporter{v1: v1}, nil
}

// importBlock executes and checks one block and makes it the head.
func (i *rlpImporter) importBlock(ctx context.Context, raw []byte) error {
	blk, withdrawals, err := ethel.DecodeRawBlock(raw)
	if err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	status, err := i.v1.ImportSyncedBlock(ctx, blk, engineWithdrawals(withdrawals))
	if err != nil {
		return err
	}
	if status.Status != api.PayloadStatusValid || status.LatestValidHash == nil {
		reason := ""
		if status.ValidationError != nil {
			reason = *status.ValidationError
		}
		return fmt.Errorf("block %d: %s %s", blk.Number64().Uint64(), status.Status, reason)
	}
	resp, err := i.v1.ForkchoiceUpdatedV1(ctx, &api.ForkchoiceStateV1{HeadBlockHash: *status.LatestValidHash}, nil)
	if err != nil {
		return fmt.Errorf("update canonical head: %w", err)
	}
	if resp.PayloadStatus.Status != api.PayloadStatusValid {
		return fmt.Errorf("update canonical head: %s", resp.PayloadStatus.Status)
	}
	return nil
}

func engineWithdrawals(withdrawals []*ethel.Withdrawal) []*api.Withdrawal {
	if withdrawals == nil {
		return nil
	}
	converted := make([]*api.Withdrawal, 0, len(withdrawals))
	for _, withdrawal := range withdrawals {
		if withdrawal == nil {
			converted = append(converted, nil)
			continue
		}
		converted = append(converted, &api.Withdrawal{
			Index:          hexutil.Uint64(withdrawal.Index),
			ValidatorIndex: hexutil.Uint64(withdrawal.Validator),
			Address:        withdrawal.Address,
			Amount:         hexutil.Uint64(withdrawal.Amount),
		})
	}
	return converted
}
