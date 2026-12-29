// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"
	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/apos"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/node"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// qs-serial-proof is the independent serial proof of a kept perf leg. It reads
// only the canonical blocks of a kept node0 chaindata (headers, bodies and, for
// comparison, the stored executed results and change sets; QMDB is never
// opened), re-executes them one by one on the plain serial processor from the
// same genesis in a FRESH datadir (created with `n42 init`), and compares per
// block with what the source chain carries:
//
//   - the executed result (state root, receipts root, bloom, gas used) of block
//     t against header t+k(t), resolved per height through
//     block.DeferredDepthAt (deferred execution depth k, DEPTH_FROM/PREV
//     boundary rule), never through a fixed offset;
//   - the same result against the source's own stored ExecutedResult row;
//   - the account and storage change-set rows the block wrote.
//
// It stops at the first mismatch. Run it without --parallel-evm and with
// N42_EXEC_TRANSFER_LANES=0 (the tool refuses to run when the parallel path or
// the lag pipeline is on).
var qsSerialProofCommand = &cli.Command{
	Name:  "qs-serial-proof",
	Usage: "Re-execute a kept perf leg's blocks serially in a fresh datadir and compare roots, receipts, gas and rows",
	Flags: []cli.Flag{
		DataDirFlag,
		ChainFlag,
		ProfileFlag,
		&cli.StringFlag{Name: "proof.source", Required: true, Usage: "kept source datadir (its chaindata is opened read-only; use a reflink copy)"},
		&cli.Uint64Flag{Name: "proof.from", Value: 1, Usage: "first block to re-execute (the fresh datadir must hold state at from-1)"},
		&cli.Uint64Flag{Name: "proof.to", Value: 0, Usage: "last block (0 = source head)"},
		&cli.StringFlag{Name: "proof.corpus", Usage: "txflood corpus dir (corpus-*.bin) that holds the leg's frames; needed when the source blocks are frame blocks (bodies are hash lists, the frame store was pruned)"},
		&cli.BoolFlag{Name: "proof.rows", Value: true, Usage: "also compare AccountChangeSet/StorageChangeSet rows per block"},
		&cli.StringFlag{Name: "proof.inject", Usage: "negative control kind:block, kind in root|receipts|gas|bloom|srcexec|row|page (page deletes a row of a throwaway source)"},
		&cli.IntFlag{Name: "proof.log-every", Value: 100, Usage: "progress line every N blocks"},
		&cli.IntFlag{Name: "pprof.maxcpu", Value: 0, Usage: "GOMAXPROCS (0 = all)", Destination: &DefaultConfig.PprofCfg.MaxCpu},
	},
	Action: qsSerialProof,
}

func qsSerialProof(cliCtx *cli.Context) error {
	inject, err := parseSerialProofInject(cliCtx.String("proof.inject"))
	if err != nil {
		return err
	}
	ctx := cliCtx.Context
	srcDir := cliCtx.String("proof.source")
	openSource := func() (kv.RwDB, error) {
		db, err := mdbx.NewMDBX(log2.New()).Path(srcDir + "/chaindata").Label(kv.ChainDB).
			PageSize(4096).MapSize(4 * datasize.TB).Readonly().Accede().Open(ctx)
		if err != nil {
			return nil, fmt.Errorf("open source chaindata read-only: %w", err)
		}
		return db, nil
	}
	src, err := openSource()
	if err != nil {
		return err
	}
	defer func() {
		if src != nil {
			src.Close()
		}
	}()

	stack, err := node.NewNode(cliCtx, &DefaultConfig)
	if err != nil {
		return err
	}
	defer stack.Close()
	bc, ok := stack.BlockChain().(*internal.BlockChain)
	if !ok {
		return fmt.Errorf("need the native BlockChain, got %T", stack.BlockChain())
	}
	if DefaultConfig.NodeCfg.ParallelEVM {
		return fmt.Errorf("refusing to run: the parallel EVM is on (drop --parallel-evm); this tool proves the serial path")
	}
	if os.Getenv("N42_EXEC_TRANSFER_LANES") != "0" || os.Getenv("N42_PARALLEL_WORKERS") != "" {
		return fmt.Errorf("refusing to run: set N42_EXEC_TRANSFER_LANES=0 and leave N42_PARALLEL_WORKERS unset")
	}
	db := stack.Database()
	if hs, ok := stack.Engine().(*hotstuff.HotStuff); ok {
		hs.SetRewardFunc(func(chainCfg *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, chain consensus.N42ChainHeaderReader) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
			return apos.DoReward(chainCfg, ibs, header, chain)
		})
	}

	var srcHead uint64
	var genesisSrc, genesisMine types.Hash
	if err := src.View(ctx, func(tx kv.Tx) error {
		hn := rawdb.ReadCurrentBlockNumber(tx)
		if hn == nil {
			return fmt.Errorf("source has no head")
		}
		srcHead = *hn
		var e error
		genesisSrc, e = rawdb.ReadCanonicalHash(tx, 0)
		return e
	}); err != nil {
		return err
	}
	if err := db.View(ctx, func(tx kv.Tx) error {
		var e error
		genesisMine, e = rawdb.ReadCanonicalHash(tx, 0)
		return e
	}); err != nil {
		return err
	}
	if genesisSrc != genesisMine {
		return fmt.Errorf("genesis differs: source %x, fresh datadir %x (init the fresh datadir from the leg's genesis)", genesisSrc[:8], genesisMine[:8])
	}
	from, to := cliCtx.Uint64("proof.from"), cliCtx.Uint64("proof.to")
	if to == 0 {
		to = srcHead
	}
	if to > srcHead {
		return fmt.Errorf("--proof.to %d is above the source's head %d", to, srcHead)
	}
	k0, kFrom, kPrev := block.DeferredDepth(), block.DeferredDepthFrom(), block.DeferredDepthPrev()
	fmt.Printf("qs-serial-proof: genesis %x, source head %d, range %d..%d, deferred depth k=%d (from height %d; below it k=%d), inject=%q\n",
		genesisSrc[:8], srcHead, from, to, k0, kFrom, kPrev, cliCtx.String("proof.inject"))
	if from < 1 {
		from = 1
	}
	if err := inject.covered(from, to, cliCtx.Bool("proof.rows")); err != nil {
		return err
	}
	if inject.kind == "page" {
		src.Close()
		if err := removeSourcePage(ctx, srcDir, inject.n); err != nil {
			return err
		}
		if src, err = openSource(); err != nil {
			return err
		}
	}
	// Frame blocks: find every wanted frame in the corpus once.
	var corpus *corpusIndex
	if dir := cliCtx.String("proof.corpus"); dir != "" {
		want := map[types.Hash]struct{}{}
		if err := src.View(ctx, func(tx kv.Tx) error {
			for n := from; n <= to; n++ {
				h, e := rawdb.ReadCanonicalHash(tx, n)
				if e != nil {
					return e
				}
				hs, e := rawdb.ReadFrameBodyHashes(tx, h, n)
				if e != nil {
					return e
				}
				for _, fh := range hs {
					want[fh] = struct{}{}
				}
			}
			return nil
		}); err != nil {
			return err
		}
		fmt.Printf("frame blocks: %d distinct frames named by blocks %d..%d\n", len(want), from, to)
		if len(want) > 0 {
			if corpus, err = buildCorpusIndex(dir, want, 12); err != nil {
				return err
			}
			defer corpus.close()
		}
	}
	chk := newSerialProofChecker(func(n uint64) int { return block.DeferredDepthAt(n) })
	// Results of blocks below `from` (already in the fresh datadir) feed the
	// headers that name them.
	if from > 1 {
		if err := db.View(ctx, func(tx kv.Tx) error {
			for t := from - 1; t >= 1 && t+32 > from; t-- {
				h, e := rawdb.ReadCanonicalHash(tx, t)
				if e != nil {
					return e
				}
				if r, found, e := rawdb.ReadExecutedResult(tx, h); e == nil && found {
					chk.record(t, r)
				}
				if t == 1 {
					break
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}

	var (
		blocks, txs, minTx, maxTx uint64
		mism                      int
		checkedHdr, checkedSrc    uint64
		headerTargets             uint64 // headers that name an earlier block's result
		checkedRows, rowsTotal    uint64
		successful                uint64
		rowsOn                    = cliCtx.Bool("proof.rows")
		logEvery                  = cliCtx.Int("proof.log-every")
		t0                        = time.Now()
	)
	minTx = ^uint64(0)
	fail := func(n uint64, msg string) error {
		mism++
		fmt.Printf("MISMATCH at block %d (k=%d): %s\n", n, block.DeferredDepthAt(n), msg)
		return fmt.Errorf("first mismatch at block %d", n)
	}
	var runErr error
	var roots txRootKinds
	for n := from; n <= to; n++ {
		var blk *block.Block
		var hdrRes, srcRes rawdb.ExecutedResult
		var haveSrcRes bool
		var srcAcc, srcSto []string
		var unstage func() error
		if err := src.View(ctx, func(tx kv.Tx) error {
			var e error
			if corpus != nil {
				ch, e := rawdb.ReadCanonicalHash(tx, n)
				if e != nil {
					return e
				}
				hs, e := rawdb.ReadFrameBodyHashes(tx, ch, n)
				if e != nil {
					return e
				}
				if len(hs) > 0 {
					if unstage, e = corpus.stageFrames(ctx, hs); e != nil {
						return e
					}
				}
			}
			blk, e = rawdb.ReadBlockByNumber(tx, n)
			if e != nil || blk == nil {
				return fmt.Errorf("source block %d not readable: %v", n, e)
			}
			h := blk.Header().(*block.Header)
			hdrRes = rawdb.ExecutedResult{Root: h.Root, ReceiptHash: h.ReceiptHash, Bloom: h.Bloom, GasUsed: h.GasUsed}
			srcRes, haveSrcRes, e = rawdb.ReadExecutedResult(tx, blk.Hash())
			if e != nil {
				return e
			}
			if rowsOn {
				if srcAcc, e = changeSetRows(tx, modules.AccountChangeSet, n); e == nil {
					srcSto, e = changeSetRows(tx, modules.StorageChangeSet, n)
				}
				if e != nil {
					return fmt.Errorf("INCOMPLETE: the source's state changes of block %d are not readable: %w", n, e)
				}
			}
			return e
		}); err != nil {
			runErr = err
			break
		}
		if bc.HasAppliedBlock(blk.Hash(), n) {
			// The import would pass it without running it.
			runErr = fmt.Errorf("INCOMPLETE: the fresh datadir already holds block %d: nothing would be executed", n)
			break
		}
		if _, err := bc.InsertChainAuthorized([]block.IBlock{blk}); err != nil {
			runErr = fail(n, fmt.Sprintf("serial import rejected the block: %v", err))
			break
		}
		if !bc.HasAppliedBlock(blk.Hash(), n) {
			runErr = fail(n, "block imported but not applied")
			break
		}
		if unstage != nil {
			if err := unstage(); err != nil {
				runErr = err
				break
			}
		}
		var mine rawdb.ExecutedResult
		var myAcc, mySto []string
		if err := db.View(ctx, func(tx kv.Tx) error {
			r, found, e := rawdb.ReadExecutedResult(tx, blk.Hash())
			if e != nil {
				return e
			}
			if !found {
				return fmt.Errorf("fresh datadir holds no executed result of block %d", n)
			}
			mine = r
			// U1 amendment 5: count the payments that succeeded.
			receipts := rawdb.ReadRawReceipts(tx, n)
			if len(receipts) != len(blk.Transactions()) {
				return fmt.Errorf("block %d: %d receipts for %d transactions", n, len(receipts), len(blk.Transactions()))
			}
			for _, rc := range receipts {
				if rc.Status == block.ReceiptStatusSuccessful {
					successful++
				}
			}
			if rowsOn {
				myAcc, e = changeSetRows(tx, modules.AccountChangeSet, n)
				if e != nil {
					return e
				}
				mySto, e = changeSetRows(tx, modules.StorageChangeSet, n)
			}
			return e
		}); err != nil {
			runErr = err
			break
		}
		if err := roots.add(blk); err != nil {
			runErr = fail(n, err.Error())
			break
		}
		chk.record(n, mine)
		if t, ok := chk.target(n); ok && t != 0 {
			headerTargets++
		}
		// 1. the header that carries block t's result, t resolved per height.
		if t, d := chk.checkHeader(n, inject.applyResult("header", n, hdrRes)); d != "" {
			runErr = fail(n, d)
			break
		} else if t != 0 {
			checkedHdr++
		}
		// 2. the source node's own stored result of this block.
		if !haveSrcRes {
			runErr = fail(n, "the source holds no result of this block that this program can read")
			break
		}
		if d := diffExecuted(fmt.Sprintf("source stored result of block %d", n), inject.applyResult("srcexec", n, srcRes), mine); d != "" {
			runErr = fail(n, d)
			break
		}
		if srcRes.RequestsHash != mine.RequestsHash {
			runErr = fail(n, fmt.Sprintf("source stored result of block %d: requests hash %x != serial %x", n, srcRes.RequestsHash, mine.RequestsHash))
			break
		}
		checkedSrc++
		// 3. the rows the block wrote.
		if rowsOn {
			if inject.kind == "row" && inject.n == n && len(srcAcc) > 0 {
				srcAcc = srcAcc[1:]
			}
			if runErr = errors.Join(missingRows("account", n, srcAcc, myAcc), missingRows("storage", n, srcSto, mySto)); runErr != nil {
				break
			}
			if d := diffRows(fmt.Sprintf("block %d AccountChangeSet", n), srcAcc, myAcc); d != "" {
				runErr = fail(n, d)
				break
			}
			if d := diffRows(fmt.Sprintf("block %d StorageChangeSet", n), srcSto, mySto); d != "" {
				runErr = fail(n, d)
				break
			}
			checkedRows++
			rowsTotal += uint64(len(myAcc) + len(mySto))
		}
		nt := uint64(len(blk.Transactions()))
		blocks++
		txs += nt
		if nt < minTx {
			minTx = nt
		}
		if nt > maxTx {
			maxTx = nt
		}
		chk.trim(n)
		if logEvery > 0 && blocks%uint64(logEvery) == 0 {
			fmt.Printf("  block %d ok: %d blocks, %d txs, %s elapsed\n", n, blocks, txs, time.Since(t0).Round(time.Second))
		}
	}
	mean := 0.0
	if blocks > 0 {
		mean = float64(txs) / float64(blocks)
	}
	if blocks == 0 {
		minTx = 0
	}
	if runErr == nil {
		runErr = proofComplete(blocks, headerTargets, checkedHdr, checkedSrc, checkedRows, rowsOn)
	}
	if runErr == nil && inject.kind != "" {
		runErr = fmt.Errorf("the control %s:%d was not caught", inject.kind, inject.n)
	}
	verdict := "PASS"
	switch {
	case runErr != nil:
		verdict = "NO PASS"
	case !rowsOn:
		verdict = "PASS WITHOUT ROWS"
	}
	fmt.Printf("RESULT %s k=%d (from %d, prev %d): blocks=%d txs=%d txs/block min=%d mean=%.1f max=%d | header-checks=%d source-result-checks=%d row-checks=%d (%d rows) | mismatches=%d | successful=%d of %d | %s\n",
		verdict, k0, kFrom, kPrev, blocks, txs, minTx, mean, maxTx, checkedHdr, checkedSrc, checkedRows, rowsTotal, mism, successful, txs, time.Since(t0).Round(time.Second))
	fmt.Println(roots.label())
	return runErr
}

// changeSetRows returns every row of a change-set table for block n as
// "key=value" strings.
func changeSetRows(tx kv.Tx, table string, n uint64) ([]string, error) {
	var rows []string
	if table == modules.AccountChangeSet && changeset.Packed() {
		err := changeset.ForPrefix(tx, table, modules.EncodeBlockNumber(n), func(_ uint64, k, v []byte) error {
			rows = append(rows, fmt.Sprintf("%x=%x%x", modules.EncodeBlockNumber(n), k, v))
			return nil
		})
		return rows, err
	}
	if table == modules.AccountChangeSet { // storage changes have one form only
		if err := changeset.RefusePackedStore(tx); err != nil {
			return nil, err
		}
	}
	err := tx.ForPrefix(table, modules.EncodeBlockNumber(n), func(k, v []byte) error {
		rows = append(rows, fmt.Sprintf("%x=%x", k, v))
		return nil
	})
	return rows, err
}
