// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"context"
	"fmt"
	"math/rand"
	"sort"

	"github.com/c2h5oh/datasize"
	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/frame"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// qs-read-bodies draws loaded blocks of a stopped perf leg and reads their
// transactions back from the node's own disk. Every frame's hash is computed
// again from its bytes, the transactions root again from those hashes, and
// both must be what the block's header carries. Nothing is written.
var qsReadBodiesCommand = &cli.Command{
	Name:  "qs-read-bodies",
	Usage: "read drawn blocks of a leg back from the node's disk and compute their transactions root again (read-only)",
	Flags: []cli.Flag{
		&cli.StringFlag{Name: "b.source", Required: true, Usage: "datadir of the leg's full node, stopped"},
		&cli.Uint64Flag{Name: "b.from", Required: true, Usage: "first loaded block"},
		&cli.Uint64Flag{Name: "b.to", Required: true, Usage: "last loaded block"},
		&cli.IntFlag{Name: "b.count", Value: 20, Usage: "number of blocks drawn"},
		&cli.Int64Flag{Name: "b.seed", Value: 1, Usage: "seed of the draw"},
		&cli.BoolFlag{Name: "b.control", Usage: "negative control that must fail: one byte of one frame is changed after reading"},
	},
	Action: func(c *cli.Context) error {
		open := func(dir string, tables kv.TableCfg) (kv.RoDB, error) {
			o := mdbx.NewMDBX(log2.New()).Path(c.String("b.source") + dir).Label(kv.ChainDB).
				PageSize(4096).MapSize(4 * datasize.TB).Readonly().Accede()
			if tables != nil {
				o = o.WithTableCfg(func(kv.TableCfg) kv.TableCfg { return tables })
			}
			return o.Open(c.Context)
		}
		chain, err := open("/chaindata", nil)
		if err != nil {
			return fmt.Errorf("open the chain database: %w", err)
		}
		defer chain.Close()
		frames, err := open("/frames", rawdb.FrameLogIndexTables(kv.TableCfg{}))
		if err != nil {
			return fmt.Errorf("open the frame store: %w", err)
		}
		defer frames.Close()
		return readBodies(c.Context, chain, frames, c.String("b.source")+"/framelog",
			c.Uint64("b.from"), c.Uint64("b.to"), c.Int("b.count"), c.Int64("b.seed"), c.Bool("b.control"))
	},
}

func readBodies(ctx context.Context, chain, frames kv.RoDB, dir string, from, to uint64, count int, seed int64, control bool) error {
	if from < 1 || to < from || count < 1 || uint64(count) > to-from+1 {
		return fmt.Errorf("cannot draw %d blocks from %d to %d", count, from, to)
	}
	drawn := drawBlocks(from, to, count, seed)
	good, txs := 0, 0
	err := chain.View(ctx, func(tx kv.Tx) error {
		return frames.View(ctx, func(ftx kv.Tx) error {
			for i, n := range drawn {
				got, err := readBody(tx, ftx, dir, n, control && i == len(drawn)/2)
				if err != nil {
					fmt.Printf("BAD block %d: %v\n", n, err)
					continue
				}
				fmt.Printf("ok block %d: %d transactions\n", n, got)
				good++
				txs += got
			}
			return nil
		})
	})
	if err != nil {
		return err
	}
	fmt.Printf("RESULT %d of %d drawn blocks (%d to %d, seed %d) read back with the header's transactions root, %d transactions\n",
		good, count, from, to, seed, txs)
	if good != count {
		return fmt.Errorf("%d of %d blocks failed", count-good, count)
	}
	return nil
}

// drawBlocks draws count different blocks from from to to, in order.
func drawBlocks(from, to uint64, count int, seed int64) []uint64 {
	rnd := rand.New(rand.NewSource(seed)) //nolint:gosec // a repeatable sample
	seen := make(map[uint64]bool, count)
	out := make([]uint64, 0, count)
	for len(out) < count {
		if n := from + uint64(rnd.Int63n(int64(to-from+1))); !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// readBody reads the transactions of canonical block n from the frame log and
// returns their number. spoil changes one byte before the check.
func readBody(tx, ftx kv.Tx, dir string, n uint64, spoil bool) (int, error) {
	hash, err := rawdb.ReadCanonicalHash(tx, n)
	if err != nil {
		return 0, err
	}
	header := rawdb.ReadHeader(tx, hash, n)
	if header == nil {
		return 0, fmt.Errorf("no header")
	}
	if h := header.Hash(); h != hash {
		return 0, fmt.Errorf("the header hashes to %x, the chain names %x", h, hash)
	}
	want, err := rawdb.ReadFrameBodyHashes(tx, hash, n)
	if err != nil {
		return 0, err
	}
	if len(want) == 0 {
		return 0, fmt.Errorf("the block holds no transactions")
	}
	raws, err := rawdb.ReadFramesFromLogDir(ftx, dir, want)
	if err != nil {
		return 0, err
	}
	if spoil {
		// A payload byte: the frame hash does not cover the signature behind it.
		raws[len(raws)/2][frame.HeaderSize] ^= 1
	}
	got := make([]types.Hash, len(raws))
	for i, raw := range raws {
		if got[i], err = frame.HashOf(raw); err != nil {
			return 0, fmt.Errorf("frame %d: %w", i, err)
		}
	}
	if root := block.FrameTxRoot(got); root != header.TxHash {
		return 0, fmt.Errorf("transactions root %x, the header has %x", root, header.TxHash)
	}
	decoded, dropped, err := frame.DecodeFrames(raws, 0)
	if err != nil {
		return 0, err
	}
	if dropped != 0 || len(decoded) == 0 {
		return 0, fmt.Errorf("%d transactions decoded, %d not decodable", len(decoded), dropped)
	}
	return len(decoded), nil
}
