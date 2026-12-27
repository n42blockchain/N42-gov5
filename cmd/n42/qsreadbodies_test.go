// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/frame"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// bodiesLeg writes blocks 1 to 30 of two frames each, with their frames in a
// frame log.
func bodiesLeg(t *testing.T) (chain, frames kv.RwDB, dir string) {
	t.Helper()
	ctx := context.Background()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	chain, dir = memdb.NewTestDB(t), t.TempDir()
	frames = mdbx.NewMDBX(log2.New()).InMem(t.TempDir()).
		WithTableCfg(func(c kv.TableCfg) kv.TableCfg { return rawdb.FrameLogIndexTables(rawdb.FrameStoreTables(c)) }).MustOpen()
	t.Cleanup(frames.Close)
	defer rawdb.SetFrameStore(frames)()
	closeLog, err := rawdb.OpenFrameLog(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer closeLog()
	to, seq := types.Address{7}, uint64(0)
	if err := chain.Update(ctx, func(tx kv.RwTx) error {
		for n := uint64(1); n <= 30; n++ {
			var hashes []types.Hash
			var raws [][]byte
			for range 2 {
				var txs [][]byte
				for range 3 {
					seq++
					signed, err := transaction.SignTx(transaction.NewTransaction(seq, types.Address{}, &to, uint256.NewInt(1), 21000, uint256.NewInt(1), nil), transaction.HomesteadSigner{}, key)
					if err != nil {
						return err
					}
					enc, err := transaction.EncodeEthereumTransaction(signed)
					if err != nil {
						return err
					}
					txs = append(txs, enc)
				}
				raw, h, err := frame.Encode(key, seq, frame.TxTypeEthereum, txs)
				if err != nil {
					return err
				}
				hashes, raws = append(hashes, h), append(raws, raw)
			}
			if err := rawdb.WriteFramesToStore(ctx, hashes, raws); err != nil {
				return err
			}
			b := block.NewLaggedBlock(&block.Header{Number: uint256.NewInt(n), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(0)}, hashes, raws)
			if err := rawdb.WriteBlock(tx, b); err != nil {
				return err
			}
			if err := rawdb.WriteCanonicalHash(tx, b.Hash(), n); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return chain, frames, dir
}

func TestReadBodies(t *testing.T) {
	chain, frames, dir := bodiesLeg(t)
	ctx := context.Background()
	if err := readBodies(ctx, chain, frames, dir, 1, 30, 20, 1, false); err != nil {
		t.Fatal(err)
	}
	if err := readBodies(ctx, chain, frames, dir, 1, 30, 20, 1, true); err == nil {
		t.Fatal("a changed payload byte passed")
	}
	if err := readBodies(ctx, chain, frames, dir, 25, 31, 7, 1, false); err == nil {
		t.Fatal("a block that does not exist passed")
	}
	segs, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil || len(segs) == 0 {
		t.Fatalf("no segment files: %v", err)
	}
	for _, s := range segs {
		if err := os.Remove(s); err != nil {
			t.Fatal(err)
		}
	}
	if err := readBodies(ctx, chain, frames, dir, 1, 30, 1, 1, false); err == nil {
		t.Fatal("blocks without their segment passed")
	}
}

func TestDrawBlocks(t *testing.T) {
	all := drawBlocks(5, 24, 20, 3)
	for i, n := range all {
		if n != uint64(5+i) {
			t.Fatalf("20 of 20 blocks: got %v", all)
		}
	}
}
