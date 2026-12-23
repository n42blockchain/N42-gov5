// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// ethexec re-executes Ethereum mainnet blocks from Geth ancient data
// to produce PlainState, changesets, and receipts.
//
// Usage:
//
//	ethexec --ancient <geth-ancient-dir> --datadir <output-dir> [--genesis <genesis.json>] [--start N] [--end N]

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/c2h5oh/datasize"
	"golang.org/x/crypto/sha3"

	"github.com/n42blockchain/N42/internal/offlineguard"
	"github.com/n42blockchain/N42/internal/cscompact"
	"github.com/n42blockchain/N42/internal/ethel"
	"github.com/n42blockchain/N42/internal/txlookup"
	"github.com/n42blockchain/N42/modules/changeset"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/mmap"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb/freezer"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
	"github.com/urfave/cli/v2"
)

// withShutdown creates a context that cancels on SIGINT/SIGTERM.
// A second signal forces immediate exit.
func withShutdown() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		log.Info("Shutdown signal received — finishing in-flight commit; press Ctrl+C again to force exit")
		cancel()
		<-sig
		log.Warn("Second signal received — forcing immediate exit; freezer/MDBX may be unflushed (recoverable on next start)")
		os.Exit(1)
	}()
	return ctx, cancel
}

func main() {
	modules.N42Init()
	// Merge (not replace) to preserve PlainState and history/index DupSort configs.
	for name, cfg := range modules.N42TableCfg {
		kv.ChaindataTablesCfg[name] = cfg
	}

	execFlags := []cli.Flag{
		&cli.StringFlag{Name: "ancient", Usage: "Path to Geth ancient chain directory"},
		&cli.StringFlag{Name: "datadir", Usage: "Path to output MDBX database"},
		&cli.StringFlag{Name: "genesis", Usage: "Path to Ethereum genesis.json (default: built-in mainnet)"},
		&cli.Uint64Flag{Name: "start", Usage: "Start block number", Value: 0},
		&cli.Uint64Flag{Name: "end", Usage: "End block number (0 = all available)", Value: 0},
		&cli.Uint64Flag{Name: "commit", Usage: "Commit interval (blocks)", Value: 10000},
		&cli.Uint64Flag{Name: "verify", Usage: "State root verification interval (0=disabled)", Value: 0},
		&cli.BoolFlag{Name: "skip-errors", Usage: "Log gas mismatches but continue execution"},
		&cli.BoolFlag{Name: "no-outputs", Usage: "Skip writing the output freezer entirely (acctcs, storcs, witness). Receipts are not written by the executor regardless of this flag — run receipt-copy separately to build receipts.cidx. Senders are an INPUT cache only."},
		&cli.BoolFlag{Name: "no-witness", Usage: "Skip ZK witness recording while still emitting acctcs + storcs. Removes one wrapper layer + per-state-read slice append from the hot path. Receipts are not written by the executor either way."},
		&cli.BoolFlag{Name: "pprof", Usage: "Enable mutex/block profiling for pprof flame graphs"},
		&cli.StringFlag{Name: "track-addr", Usage: "20-byte address (hex, no 0x) to emit targeted trace logs for"},
		&cli.BoolFlag{Name: "safe-durable", Usage: "Force MDBX default durability (fsync every commit). Default: off — ethexec uses SafeNoSync since the ethel progress marker + state commit atomically, so crash recovery resumes from the last durable checkpoint"},
		&cli.BoolFlag{Name: "writemap", Usage: "MDBX WriteMap mode (writes go through mmap instead of pwrite). On Linux this is ~15% faster; on Windows it forces every written page into the resident set, causing working-set growth proportional to MDBX file size (~80 GB at 16M blocks) and pagefile thrash. Default: off.", Value: false},
		&cli.IntFlag{Name: "gogc", Usage: "Go GC target percentage (higher = less frequent GC, more heap). Default 100 keeps heap close to live size. Larger values (200-400) reduce GC CPU but inflate Private memory by (1+gogc/100)x — at 64 GB LRU and gogc=400 the runtime over-commits 320 GB, triggering pagefile thrash on 128 GB hosts. Pair with --memory-limit-gb to give the runtime a hard ceiling.", Value: 100},
		&cli.Uint64Flag{Name: "memory-limit-gb", Usage: "Hard upper bound on Go heap (debug.SetMemoryLimit). 0 = no limit. Recommended: physical_RAM * 0.7 (e.g. 90 on 128 GB hosts). Combined with --gogc the runtime adapts: stays at gogc target normally, but tightens GC if heap approaches the limit. Prevents Private-memory blowout that GOGC alone cannot bound.", Value: 0},
		&cli.Uint64Flag{Name: "dirty-space-mb", Usage: "MDBX dirty page pool size in MB. Larger = fewer forced spills mid-commit; caps at ~commit_interval × per-block dirty size", Value: 2048},
		// S3-FIFO budgets are hard caps. 2/4/2 was tuned from the
		// 12h replay pprof: at >5 GB sto cache, hit rate plateaus at
		// ~93% and map probe cost (mapaccess2) crowds out savings.
		// Going beyond 4 GB sto traded MDBX cost for in-process map
		// cost 1:1. Override via flag for memory-rich hosts that
		// want maximum hit rate.
		&cli.Uint64Flag{Name: "cache-account-gb", Usage: "Account S3-FIFO cache budget (GB)", Value: 2},
		&cli.Uint64Flag{Name: "cache-storage-gb", Usage: "Storage S3-FIFO cache budget (GB)", Value: 4},
		&cli.Uint64Flag{Name: "cache-code-gb", Usage: "Code LRU cache budget (GB)", Value: 2},
		&cli.IntFlag{Name: "code-analysis-cache", Usage: "JUMPDEST analysis LRU capacity (entries). Avoids re-running O(n) bytecode scan per contract call", Value: 32768},
		&cli.BoolFlag{Name: "parallel-evm", Usage: "EXPERIMENTAL: use Block-STM parallel EVM for block tx execution. See docs/parallel_evm_plan.md. Default: off (sequential path, same as before). NOTE: intra-block parallelism only pays when execution is SINGLE-STREAM (live/tip-following, single sequential replay); do NOT combine with block-level parallel pipelines (e.g. witness-replay --workers N) that already saturate the cores — stacking the two oversubscribes and slows both"},
		&cli.IntFlag{Name: "parallel-workers", Usage: "Worker count for --parallel-evm. Default 8 (sweet spot per conflict-analyze data; values >= 16 can stall on heavy contention until Phase 5 adds condvar-based dependency blocking)", Value: 8},
		&cli.IntFlag{Name: "timing-interval", Usage: "Blocks between P50/P99 timing log lines. Default 10000", Value: 10000},
		&cli.BoolFlag{Name: "prefetch-speculative", Usage: "Use reth-style prewarm: speculatively execute block N's txs through a NoopWriter to warm the read LRU with everything internal CALL/SLOAD touches. Falls back to static AccessList path on small blocks (<5 txs) or missing senders. Default true", Value: true},
		&cli.BoolFlag{Name: "prefetch", Usage: "Master switch for the background prefetcher (both static-AL and speculative paths). Set to false to bisect prefetcher-induced LRU races. Default true", Value: true},
		&cli.BoolFlag{Name: "prewarm-al", Usage: "Main-thread synchronous AccessList prewarm at start of every block. Race-free replacement for the prefetcher's removed storage LRU writes. Default true.", Value: true},
	}

	// pprof server for flame graphs (always on, profiling hooks only with --pprof).
	go func() { http.ListenAndServe("localhost:6060", nil) }()

	app := &cli.App{
		Name:   "ethexec",
		Usage:  "Re-execute Ethereum mainnet blocks from Geth ancient data",
		Flags:  execFlags,
		Action: run,
		Commands: []*cli.Command{
			{
				Name:  "dumpgenesis",
				Usage: "Export the built-in Ethereum mainnet genesis JSON to stdout or file",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "output", Aliases: []string{"o"}, Usage: "Output file path (default: stdout)"},
				},
				Action: func(c *cli.Context) error {
					data := params.EthMainnetGenesisJSON()
					if out := c.String("output"); out != "" {
						if err := os.WriteFile(out, data, 0644); err != nil {
							return err
						}
						fmt.Printf("Genesis written to %s (%d bytes)\n", out, len(data))
						return nil
					}
					os.Stdout.Write(data)
					return nil
				},
			},
			{
				Name:  "compact",
				Usage: "Batch-compress all output freezer tables to a new directory",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "datadir", Usage: "Source data directory", Required: true},
					&cli.StringFlag{Name: "output", Usage: "Destination directory for compacted files", Required: true},
				},
				Action: runCompact,
			},
			{
				Name:  "bundle-hash",
				Usage: "Generate manifest for a minimal-client bundle (server side; publish after state-root verify). Default hash: blake3-256.",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "datadir", Usage: "Bundle root directory (e.g. dir containing chain/freezer/headerc.cidx, or a flat archive dir with --include-all)", Required: true},
					&cli.StringFlag{Name: "out", Usage: "Output manifest path (.json)", Required: true},
					&cli.Uint64Flag{Name: "chain-id", Usage: "Chain ID for manifest header", Value: 1},
					&cli.Uint64Flag{Name: "block-start", Usage: "Block range start", Value: 0},
					&cli.Uint64Flag{Name: "block-end", Usage: "Block range end (inclusive)", Value: 0},
					&cli.IntFlag{Name: "workers", Usage: "Concurrent file hashers (0=GOMAXPROCS)", Value: 0},
					&cli.StringFlag{Name: "algo", Usage: "Hash algorithm: blake3-256 (default) or blake2b-256 (legacy)", Value: ""},
					&cli.BoolFlag{Name: "include-all", Usage: "Match every regular file under root (drops the chain/freezer requirement). Use for flat archive dirs (snapshot/, history/) that don't follow the freezer layout."},
				},
				Action: runBundleHash,
			},
			{
				Name:  "bundle-verify",
				Usage: "Verify a downloaded bundle against its blake2b manifest (client side)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "datadir", Usage: "Bundle root directory", Required: true},
					&cli.StringFlag{Name: "manifest", Usage: "Path to manifest .json (typically alongside the bundle)", Required: true},
					&cli.IntFlag{Name: "workers", Usage: "Concurrent file verifiers (0=GOMAXPROCS)", Value: 0},
				},
				Action: runBundleVerify,
			},
			{
				Name:  "sender-recovery",
				Usage: "Extract senders from Geth ancient, N42 columnar bodyc, or Reth MDBX",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "ancient", Usage: "Path to Geth ancient chain directory"},
					&cli.StringFlag{Name: "bodyc", Usage: "Path to N42 columnar dir (has headerc.cidx + bodyc.cidx). Use when no geth ancient available — minimal-client bundle path."},
					&cli.StringFlag{Name: "erigon-db", Usage: "Path to Reth/Erigon MDBX (reads TransactionSenders)"},
					&cli.StringFlag{Name: "datadir", Usage: "Path to output directory", Required: true},
					&cli.IntFlag{Name: "workers", Usage: "Number of parallel workers (ecrecover mode only)", Value: 0},
					&cli.Uint64Flag{Name: "start", Usage: "Start block", Value: 0},
					&cli.Uint64Flag{Name: "end", Usage: "End block (0=all)", Value: 0},
				},
				Action: runSenderRecovery,
			},
			{
				Name:  "receipt-copy",
				Usage: "Parallel receipt copy from Geth ancient freezer (decode + compact + batch-64)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "ancient", Usage: "Path to Geth ancient chain directory", Required: true},
					&cli.StringFlag{Name: "datadir", Usage: "Path to output directory", Required: true},
					&cli.IntFlag{Name: "workers", Usage: "Number of parallel workers", Value: 0},
				},
				Action: runReceiptCopy,
			},
			{
				Name:  "header-compact",
				Usage: "Columnar-compress headers from Geth ancient (8192-block segments, delta+dict+zstd)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "ancient", Usage: "Path to Geth ancient chain directory", Required: true},
					&cli.StringFlag{Name: "datadir", Usage: "Path to output directory", Required: true},
					&cli.IntFlag{Name: "frame-blocks", Value: -1, Usage: "Blocks per sub-segment frame; -1 keeps the built-in default (256), 0 emits the legacy whole-segment layout"},
				},
				Action: runHeaderCompact,
			},
			{
				Name:  "body-compact",
				Usage: "Columnar-compress bodies from Geth ancient (8192-block segments, freezer-style multi-file)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "ancient", Usage: "Path to Geth ancient chain directory", Required: true},
					&cli.StringFlag{Name: "datadir", Usage: "Path to output directory", Required: true},
					&cli.IntFlag{Name: "frame-blocks", Value: -1, Usage: "Blocks per sub-segment frame; -1 keeps the built-in default (256), 0 emits the legacy whole-segment layout"},
				},
				Action: runBodyCompact,
			},
			{
				Name:  "verify-journal",
				Usage: "Replay leaves_journal to rebuild PlainState, verify state root against headers",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "ancient", Usage: "Path to Geth ancient chain directory", Required: true},
					&cli.StringFlag{Name: "datadir", Usage: "Path to temp MDBX (or rebuild target)", Required: true},
					&cli.StringFlag{Name: "leaves", Usage: "Path to leaves freezer dir (default: datadir/chain/freezer)"},
					&cli.StringFlag{Name: "genesis", Usage: "Path to Ethereum genesis.json", Required: true},
					&cli.Uint64Flag{Name: "verify", Usage: "Verify state root every N blocks (0=disabled)", Value: 100000},
					&cli.Uint64Flag{Name: "end", Usage: "End block (0=all)", Value: 0},
					&cli.BoolFlag{Name: "rebuild", Usage: "Write PlainState to datadir MDBX (not temp)"},
				},
				Action: runVerifyJournal,
			},
			{
				Name:  "rebuild-state",
				Usage: "Rebuild PlainState from leaves journal (genesis self-contained in block 0)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "ancient", Usage: "Path to Geth ancient chain directory (for header verification)", Required: true},
					&cli.StringFlag{Name: "datadir", Usage: "Path to output MDBX directory", Required: true},
					&cli.StringFlag{Name: "leaves", Usage: "Path to leaves freezer dir (default: <datadir>/chain/freezer)"},
					&cli.Uint64Flag{Name: "start", Usage: "Start block. Omit to auto-resume from DbInfo/ethel_progress. --start 0 explicitly clears existing PlainState and rebuilds from genesis.", Value: 0},
					&cli.Uint64Flag{Name: "end", Usage: "End block (0=all available)", Value: 0},
					&cli.Uint64Flag{Name: "verify", Usage: "Periodic state-root verify interval (0=verify only at end)", Value: 0},
					&cli.BoolFlag{Name: "evm-from-fallback", Usage: "After any EVM fallback, run EVM for every remaining block instead of trusting downstream freezer changesets"},
					&cli.BoolFlag{Name: "persist-trie", Usage: "After reaching end block, populate HashedAccounts/HashedStorage/TrieOfAccounts/TrieOfStorage so subsequent per-block verify (verify-incremental) runs in O(dirty)"},
					&cli.Uint64Flag{Name: "dirty-space-gb", Usage: "MDBX dirty-page pool size in GB. Default 2. Raise to 32+ for --persist-trie at 10M+ blocks; BootstrapHPH writes 100B+ rows in a single tx and the 2GB default overflows with MDBX_MAP_FULL", Value: 2},
					&cli.StringFlag{Name: "wipes-sidecar", Usage: "Optional freezer dir containing a wipes.cdat sidecar produced by storcs-extract-wipes. Required when rebuilding from witness-replay output, which lacks SELFDESTRUCT pre-wipe entries. Auto-detects <leaves>/wipes.cidx if not specified."},
				&cli.BoolFlag{Name: "skip-final-verify", Usage: "Skip the post-rebuild HPH state-root verify (~5h on 25M state). Trust shifts to upstream bundle hash (see minimal-client design — server runs verify once when producing bundle; multiple servers reproducing the same blake2b are the trustless anchor)."},
					// --track-addr is defined at the app level (execFlags); see run()
					// for the SetTrackedAddr wiring. urfave/cli treats app-level flags
					// as global so subcommands can read them via c.String("track-addr")
					// without a redeclaration here. (Note: rebuild-state's apply path
					// goes via leaves journal → direct MDBX writes, NOT through
					// BufferedPlainStateWriter / IBS, so [TRACK] hooks never fire.
					// Use the top-level forward-execution path to debug zombie bugs.)
				},
				Action: runRebuildState,
			},
			{
				Name:  "verify-root",
				Usage: "Verify PlainState's state root at a specific block without touching the state. One-shot, read-only. Use after rebuild-state to confirm a checkpoint.",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "ancient", Usage: "Path to Geth ancient chain directory", Required: true},
					&cli.StringFlag{Name: "datadir", Usage: "Path to MDBX with existing PlainState", Required: true},
					&cli.Uint64Flag{Name: "block", Usage: "Block number to verify against", Required: true},
					&cli.IntFlag{Name: "workers", Usage: "Parallel re-hash workers (per-worker RoTx over disjoint addr ranges); 0=NumCPU capped at 16, 1=sequential", Value: 0},
				},
				Action: runVerifyRoot,
			},
			{
				Name:  "db-stats",
				Usage: "Print MDBX table + freezer segment statistics (mirrors `reth db stats`)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "datadir", Usage: "Path to N42 MDBX directory", Required: true},
					&cli.StringFlag{Name: "freezer", Usage: "Override freezer path (default: <datadir>/chain/freezer)"},
					&cli.BoolFlag{Name: "no-mdbx", Usage: "Skip MDBX section"},
					&cli.BoolFlag{Name: "no-freezer", Usage: "Skip freezer section"},
					&cli.BoolFlag{Name: "no-progress", Usage: "Skip progress markers section"},
					&cli.BoolFlag{Name: "hide-empty", Usage: "Hide tables with 0 entries (both freezer and MDBX)"},
					&cli.StringFlag{Name: "sort", Usage: "Sort rows by: size | items | name", Value: "size"},
					&cli.BoolFlag{Name: "with-decoded", Usage: "Sample-estimate decoded element count for list-valued tables (e.g. senders → total tx count). Slower."},
				},
				Action: runDBStats,
			},
			{
				Name:  "verify-incremental",
				Usage: "Per-block HPH state-root verify (requires datadir bootstrapped via rebuild-state --persist-trie). Fast bisect: first MISMATCH block is the bug site.",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "ancient", Usage: "Path to Geth ancient chain directory (for header root comparison)", Required: true},
					&cli.StringFlag{Name: "datadir", Usage: "Path to HPH-bootstrapped MDBX", Required: true},
					&cli.StringFlag{Name: "leaves", Usage: "Path to changeset freezer dir (default: <datadir>/chain/freezer)"},
					&cli.Uint64Flag{Name: "start", Usage: "First block to verify (inclusive). Datadir state must reflect block start-1.", Required: true},
					&cli.Uint64Flag{Name: "end", Usage: "Last block to verify (inclusive)", Required: true},
					&cli.Uint64Flag{Name: "commit-every", Usage: "Commit to MDBX every N blocks", Value: 10000},
					&cli.BoolFlag{Name: "use-incremental", Usage: "EXPERIMENTAL: use incremental HPH (currently broken — produces wrong roots). Default path is legacy full-rebuild per block (correct but slow)."},
				},
				Action: runVerifyIncremental,
			},
			{
				Name:  "unwind",
				Usage: "Roll PlainState back to --target by applying OLD values from V2 changesets, then verify root",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "ancient", Usage: "Path to Geth ancient chain directory (for header verification)", Required: true},
					&cli.StringFlag{Name: "datadir", Usage: "Path to existing MDBX directory whose PlainState will be rolled back", Required: true},
					&cli.StringFlag{Name: "leaves", Usage: "Path to V2 changesets freezer dir (default: <datadir>/chain/freezer)"},
					&cli.Uint64Flag{Name: "target", Usage: "Target block (PlainState ends up at this height)", Required: true},
				},
				Action: runUnwind,
			},
			{
				Name:  "reset-progress",
				Usage: "Force-set the ethel progress marker without touching PlainState",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "datadir", Usage: "Path to MDBX directory", Required: true},
					&cli.Uint64Flag{Name: "target", Usage: "Block number to set as last-committed", Required: true},
				},
				Action: func(c *cli.Context) error {
					if err := refuseProfile1(c.String("datadir"), "ethexec reset-progress"); err != nil {
						return err
					}
					logger := log2.New()
					db, err := mdbx.NewMDBX(logger).
						Path(c.String("datadir")).
						Label(kv.ChainDB).
						Accede().
						DBVerbosity(kv.DBVerbosityLvl(2)).
						Open(context.Background())
					if err != nil {
						return fmt.Errorf("open mdbx: %w", err)
					}
					defer db.Close()
					tx, err := db.BeginRw(context.Background())
					if err != nil {
						return err
					}
					defer tx.Rollback()
					old := ethel.ReadProgress(tx)
					target := c.Uint64("target")
					if err := ethel.WriteProgress(tx, target); err != nil {
						return err
					}
					if err := tx.Commit(); err != nil {
						return err
					}
					log.Info("Progress reset", "old", old, "new", target)
					return nil
				},
			},
			{
				Name:  "verify-cs-root",
				Usage: "Rebuild PlainState from changesets to --block, verify state root (no EVM). Use for bisecting CS corruption.",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "ancient", Usage: "Path to Geth ancient chain directory (for header root)", Required: true},
					&cli.StringFlag{Name: "datadir", Usage: "Path to TEMP MDBX (will be created fresh)", Required: true},
					&cli.StringFlag{Name: "leaves", Usage: "Path to changeset freezer dir", Required: true},
					&cli.Uint64Flag{Name: "block", Usage: "Target block to verify root at", Required: true},
				},
				Action: runVerifyCSRoot,
			},
			{
				Name:  "clone-state",
				Usage: "Copy PlainState (Account/Storage/Code) + progress from --src datadir to a fresh --dst (2 TB MapSize). Escapes a stuck MapSize cap without rerunning the 1h+ changeset replay.",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "src", Usage: "Source datadir (read-only, inherits its existing MapSize)", Required: true},
					&cli.StringFlag{Name: "dst", Usage: "Destination datadir (must NOT exist — will be created fresh with 2 TB MapSize)", Required: true},
					&cli.IntFlag{Name: "batch", Usage: "Puts per dst tx commit. Default 500000", Value: 500000},
				},
				Action: runCloneState,
			},
			{
				Name:  "code-import",
				Usage: "Import Bytecodes from Reth MDBX into ethexec Code table + compressed freezer",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "reth-db", Usage: "Path to Reth MDBX (read-only)", Required: true},
					&cli.StringFlag{Name: "target", Usage: "Path to ethexec MDBX(s) to write Code table (comma-separated)", Required: true},
				},
				Action: runCodeImport,
			},
			{
				Name:  "exec-compare",
				Usage: "Offline: apply changesets to shadow MDBX, then compare with primary (no EVM). Run normal ethexec first.",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "primary", Usage: "Path to EVM-executed MDBX (has chain/freezer with changesets)", Required: true},
					&cli.StringFlag{Name: "shadow", Usage: "Path to shadow MDBX (starts at --from state)", Required: true},
					&cli.Uint64Flag{Name: "from", Usage: "First block of CS range to apply", Required: true},
					&cli.Uint64Flag{Name: "to", Usage: "Last block +1 (exclusive) of CS range", Required: true},
				},
				Action: runExecCompare,
			},
			{
				Name:  "scan-cs",
				Usage: "Scan changeset tables for corruption, report bad batch ranges",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "datadir", Usage: "Path to data directory with output freezer", Required: true},
					&cli.StringFlag{Name: "leaves", Usage: "Path to freezer dir (default: <datadir>/chain/freezer)"},
					&cli.Uint64Flag{Name: "start", Usage: "Start block", Value: 0},
					&cli.Uint64Flag{Name: "end", Usage: "End block (0=all)", Value: 0},
				},
				Action: runScanCS,
			},
			{
				Name:  "compare-root",
				Usage: "Compute state root at a given block via Traditional MPT and HPH, compare with header",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "datadir", Usage: "Path to MDBX with populated PlainState", Required: true},
					&cli.StringFlag{Name: "ancient", Usage: "Path to Geth ancient chain directory (for header root). Optional in --no-header mode."},
					&cli.Uint64Flag{Name: "block", Usage: "Block number to verify (cosmetic in --no-header mode)"},
					&cli.StringFlag{Name: "mode", Usage: "mpt | hph | both", Value: "both"},
					&cli.BoolFlag{Name: "concurrent", Usage: "Use ConcurrentMPTRootComputer (16-way parallel HPH) for the hph path", Value: false},
					&cli.StringFlag{Name: "tmpdir", Usage: "Directory for ETL sort-merge tmpfiles (mode=mpt). Default uses system TEMP — set this to a path on the same drive as --datadir if C:\\ has limited space (~17 GB needed at 17M-block scale)"},
					&cli.Uint64Flag{Name: "dirty-space-gb", Usage: "MDBX dirty-page pool size in GB. Default 32 (was 2). Bulk-load via ETL writes 240M+ entries in a single tx; 2 GB overflows with MDBX_MAP_FULL.", Value: 32},
					&cli.BoolFlag{Name: "no-header", Usage: "Skip the geth-ancient header lookup and the match-against-header check. Useful for one-shot HPH bulk-rebuilds (lazy CommitmentBranches population) when no geth ancient is available."},
				},
				Action: runCompareRoot,
			},
			{
				Name:  "verify-senders",
				Usage: "Spot-check pre-computed senders against ecrecover (random sampling)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "ancient", Usage: "Path to Geth ancient chain directory", Required: true},
					&cli.StringFlag{Name: "datadir", Usage: "Path to chain directory (with senders.cidx)", Required: true},
					&cli.IntFlag{Name: "samples", Usage: "Number of random blocks to check", Value: 200},
				},
				Action: func(c *cli.Context) error {
					ancientPath := c.String("ancient")
					chainDir := c.String("datadir") + "/chain"
					samples := c.Int("samples")
					chainCfg := params.MainnetChainConfig
					return verifySenders(chainDir, ancientPath, chainCfg, samples)
				},
			},
			{
				Name:  "mem-test",
				Usage: "Open MDBX, optionally clear tables, print memory (debug)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "datadir", Required: true},
					&cli.BoolFlag{Name: "clear", Usage: "Test ClearBucket on Account+Storage"},
				},
				Action: func(c *cli.Context) error {
					datadir := c.String("datadir")
					doClear := c.Bool("clear")
					logger := log2.New()
					db, err := mdbx.NewMDBX(logger).
						Path(datadir).Label(kv.ChainDB).
						PageSize(4096).
						MapSize(64 * datasize.GB).
						GrowthStep(1 * datasize.GB).
						DirtySpace(uint64(128 * datasize.MB)).
						DBVerbosity(kv.DBVerbosityLvl(2)).
						Open(context.Background())
					if err != nil {
						return err
					}
					defer db.Close()

					// Count entries.
					tx, _ := db.BeginRo(context.Background())
					for _, tbl := range []string{"Account", "Storage", "HashedAccounts", "HashedStorage"} {
						cursor, err := tx.Cursor(tbl)
						if err != nil { continue }
						k, _, _ := cursor.First()
						if k == nil {
							log.Info("Table empty", "table", tbl)
						} else {
							count, _ := cursor.Count()
							log.Info("Table", "name", tbl, "entries", count)
						}
						cursor.Close()
					}
					tx.Rollback()

					var m runtime.MemStats
					runtime.ReadMemStats(&m)
					log.Info("After open", "goAllocMB", m.Alloc/1e6)
					log.Info("Check Task Manager Commit Size NOW. Press Enter to continue...")
					fmt.Scanln()

					if doClear {
						for _, tbl := range []string{"Account", "Storage"} {
							log.Info("ClearBucket starting", "table", tbl)
							t0 := time.Now()
							tx2, _ := db.BeginRw(context.Background())
							if err := tx2.ClearBucket(tbl); err != nil {
								tx2.Rollback()
								log.Error("ClearBucket failed", "table", tbl, "err", err)
								continue
							}
							if err := tx2.Commit(); err != nil {
								log.Error("Commit failed", "table", tbl, "err", err)
								continue
							}
							log.Info("ClearBucket done", "table", tbl, "elapsed", time.Since(t0))
							runtime.ReadMemStats(&m)
							log.Info("After clear", "table", tbl, "goAllocMB", m.Alloc/1e6)
							log.Info("Check Task Manager Commit Size NOW. Press Enter to continue...")
							fmt.Scanln()
						}
					}

					log.Info("Done. Press Ctrl+C to exit")
					select {}
				},
			},
			{
				Name:  "txlookup-build",
				Usage: "Build RecSplit segments for tx hash → block number lookup",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "ancient", Usage: "Path to Geth ancient chain directory"},
					&cli.StringFlag{Name: "erigon-db", Usage: "Path to Reth/Erigon MDBX (reads TransactionHashNumbers)"},
					&cli.StringFlag{Name: "datadir", Usage: "Path to output directory", Required: true},
					&cli.Uint64Flag{Name: "start", Usage: "Start block", Value: 0},
					&cli.Uint64Flag{Name: "end", Usage: "End block (0=all)", Value: 0},
				},
				Action: runTxLookupBuild,
			},
			{
				Name:  "txlookup-query",
				Usage: "Query / self-verify txlookup segments (tx hash -> block number)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "dir", Usage: "Segment directory (holds txindex.cidx/cdat)", Required: true},
					&cli.StringFlag{Name: "tx", Usage: "Single tx hash (hex) to look up"},
					&cli.StringFlag{Name: "ancient", Usage: "Geth ancient dir: self-verify sampled txs against real bodies"},
					&cli.StringFlag{Name: "blocks", Usage: "Comma-separated block numbers to sample for self-verify"},
				},
				Action: runTxLookupQuery,
			},
			{
				Name:  "cs-analyze",
				Usage: "Analyze Erigon changeset tables for compression (READ-ONLY)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "erigon-db", Usage: "Path to Erigon chaindata directory", Required: true},
					&cli.Uint64Flag{Name: "sample", Usage: "Sample N blocks (0=all)", Value: 100000},
				},
				Action: runCSAnalyze,
			},
			{
				Name:  "cs-compact",
				Usage: "Compress Erigon changeset tables into columnar segments (READ-ONLY source)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "erigon-db", Usage: "Path to Erigon chaindata directory", Required: true},
					&cli.StringFlag{Name: "datadir", Usage: "Path to output directory", Required: true},
					&cli.Uint64Flag{Name: "start", Usage: "Start block", Value: 0},
					&cli.Uint64Flag{Name: "end", Usage: "End block (0=all in DB)", Value: 0},
				},
				Action: runCSCompact,
			},
			{
				Name:  "storcs-compact",
				Usage: "Compress only StorageChangeSets (skip AccountCS)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "erigon-db", Usage: "Path to Erigon/Reth MDBX", Required: true},
					&cli.StringFlag{Name: "datadir", Usage: "Path to output directory", Required: true},
					&cli.Uint64Flag{Name: "start", Usage: "Start block", Value: 0},
					&cli.Uint64Flag{Name: "end", Usage: "End block (0=all)", Value: 0},
				},
				Action: runStorCSCompact,
			},
			{
				Name:  "storhist-build",
				Usage: "Build only StorageHistory RecSplit segments",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "erigon-db", Usage: "Path to Erigon/Reth MDBX", Required: true},
					&cli.StringFlag{Name: "datadir", Usage: "Path to output directory", Required: true},
					&cli.Uint64Flag{Name: "start", Usage: "Start block", Value: 0},
					&cli.Uint64Flag{Name: "end", Usage: "End block (0=auto)", Value: 0},
				},
				Action: runStorHistBuild,
			},
			{
				Name:  "history-build",
				Usage: "Build RecSplit history segments from Erigon MDBX (READ-ONLY)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "erigon-db", Usage: "Path to Erigon chaindata directory", Required: true},
					&cli.StringFlag{Name: "datadir", Usage: "Path to output directory", Required: true},
					&cli.Uint64Flag{Name: "start", Usage: "Start block", Value: 0},
					&cli.Uint64Flag{Name: "end", Usage: "End block (0=auto)", Value: 0},
					&cli.BoolFlag{Name: "from-changesets", Usage: "Build from changeset tables (fast) instead of history bitmaps (slow)"},
				},
				Action: runHistoryBuild,
			},
		},
	}

	if err := app.Run(os.Args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(c *cli.Context) error {
	if c.Args().Len() > 0 {
		// Subcommand dispatched — urfave/cli v2 still calls the
		// top-level Action; bail out and let the subcommand run.
		return nil
	}
	ancientPath := c.String("ancient")
	datadir := c.String("datadir")
	if ancientPath == "" || datadir == "" {
		return fmt.Errorf("--ancient and --datadir are required")
	}
	if c.Bool("pprof") {
		runtime.SetMutexProfileFraction(5)
		runtime.SetBlockProfileRate(5)
	}
	genesisPath := c.String("genesis")
	startBlock := c.Uint64("start")
	endBlock := c.Uint64("end")
	commitInterval := c.Uint64("commit")
	verifyInterval := c.Uint64("verify")
	skipErrors := c.Bool("skip-errors")
	noOutputs := c.Bool("no-outputs")

	// Apply GOGC + GOMEMLIMIT early so Go runtime picks them up for all
	// subsequent allocations. GOGC sets the soft heap target (live × (1 +
	// gogc/100) before GC), GOMEMLIMIT is a hard upper bound that
	// tightens GC adaptively as heap approaches it. Use both together:
	// GOGC for steady-state efficiency, GOMEMLIMIT for OOM safety.
	if gogc := c.Int("gogc"); gogc > 0 {
		prev := debug.SetGCPercent(gogc)
		log.Info("Go GC target set", "gogc", gogc, "prev", prev)
	}
	if memLimitGB := c.Uint64("memory-limit-gb"); memLimitGB > 0 {
		limit := int64(memLimitGB) << 30
		debug.SetMemoryLimit(limit)
		log.Info("Go memory limit set", "limit_GB", memLimitGB)
	} else if phys := mmap.TotalMemory(); phys > 0 {
		// Auto-default heap target to 70% of phys RAM (leaves headroom for MDBX + OS).
		limit := int64(phys * 70 / 100)
		debug.SetMemoryLimit(limit)
		log.Info("Go memory limit auto-set", "limit_GB", uint64(limit)>>30, "phys_GB", phys>>30)
	}
	// Sanity-check cache budget vs effective heap target, log so the user
	// sees what they signed up for. Heap peak ≈ cache_total × (1 + gogc/100)
	// + ~2 GB runtime overhead. On a 128 GB host with 30-50 GB MDBX mmap
	// allow for, target peak ≤ 80 GB to leave OS headroom.
	{
		cacheTotal := c.Uint64("cache-account-gb") + c.Uint64("cache-storage-gb") + c.Uint64("cache-code-gb")
		gogc := c.Int("gogc")
		heapPeak := float64(cacheTotal) * (1.0 + float64(gogc)/100.0)
		log.Info("Memory budget",
			"cache_GB", cacheTotal,
			"gogc", gogc,
			"heap_peak_GB", fmt.Sprintf("%.0f", heapPeak),
			"memory_limit_GB", c.Uint64("memory-limit-gb"))
	}

	// Enable JUMPDEST analysis cache (Aptos AIP-107 style). Without this
	// every CALL to a contract runs O(n) bytecode scan; profile shows
	// ~4-5% CPU on codeBitmap in forward-replay. 32768-entry LRU covers
	// the active contract working set and caches ~128 MB of bitmaps.
	if cap := c.Int("code-analysis-cache"); cap > 0 {
		vm2.GlobalCodeAnalysisCache = vm2.NewCodeAnalysisCache(cap)
		log.Info("Code analysis cache enabled", "capacity", cap)
	}

	if trackHex := c.String("track-addr"); trackHex != "" {
		trackHex = strings.TrimPrefix(trackHex, "0x")
		raw, err := hex.DecodeString(trackHex)
		if err != nil || len(raw) != 20 {
			return fmt.Errorf("--track-addr must be 20B hex: %v", err)
		}
		var addr types.Address
		copy(addr[:], raw)
		state.SetTrackedAddr(&addr)
		log.Info("Targeted trace enabled", "addr", trackHex)
	}

	// Open input source. Two layouts supported:
	//
	//   - Geth ancient (raw RLP, headers.NNNN.cdat / bodies.NNNN.cdat
	//     with 64-block batches). freezer.New auto-downgrades to RO if
	//     the dir looks like geth's chaindata.
	//   - N42 columnar (headerc.NNNN.cdat / bodyc.NNNN.cdat with 8192-block
	//     segments). Detected by headerc.cidx; opened via compact readers
	//     and wired into the executor as the primary header/body source.
	//
	// Both paths still open freezer.New so receipts.cdat can be read for
	// the gas-mismatch diagnostic dump. With N42 columnar, the open is
	// best-effort: if headers.cidx isn't there, freezer.New still opens
	// available extended tables and returns; we just use compact readers
	// for headers/bodies.
	// HARD RULE: --ancient is INPUT data — open read-only. Even if the
	// dir is N42's own format, RW open triggers freezer.New's table-
	// alignment truncate path, which wiped a 144 MB senders.cidx down
	// to 24 KB on 2026-05-05. Anything that needs to write goes to
	// --datadir, never --ancient.
	log.Info("Opening input data (read-only)", "path", ancientPath)
	f, err := freezer.NewReadOnly(ancientPath)
	if err != nil {
		return fmt.Errorf("open freezer: %w", err)
	}
	defer f.Close()

	var compactHR *ethel.HeaderCompactReader
	var compactBR *ethel.BodyCompactReader
	var compactHRPrefetch *ethel.HeaderCompactReader
	var compactBRPrefetch *ethel.BodyCompactReader
	if _, err := os.Stat(filepath.Join(ancientPath, "headerc.cidx")); err == nil {
		hr, err := ethel.OpenHeaderCompact(ancientPath)
		if err != nil {
			return fmt.Errorf("open headerc: %w", err)
		}
		br, err := ethel.OpenBodyCompact(ancientPath)
		if err != nil {
			hr.Close()
			return fmt.Errorf("open bodyc: %w", err)
		}
		compactHR = hr
		compactBR = br
		defer compactHR.Close()
		defer compactBR.Close()
		// Separate reader instances for the prefetcher. The compact
		// readers cache the most-recently-decoded segment in a single
		// non-thread-safe field, so the executor and prefetcher fighting
		// over the same instance triggers a decode-per-read on every
		// access (~500 ms each → 1.6 blk/s). Two instances cost an
		// extra fd + ~100 KB cache but eliminate the contention.
		hr2, err := ethel.OpenHeaderCompact(ancientPath)
		if err == nil {
			br2, err2 := ethel.OpenBodyCompact(ancientPath)
			if err2 == nil {
				compactHRPrefetch = hr2
				compactBRPrefetch = br2
				defer compactHRPrefetch.Close()
				defer compactBRPrefetch.Close()
			} else {
				hr2.Close()
			}
		}
		log.Info("Input headers/bodies", "format", "n42-columnar",
			"path", ancientPath, "max_block", compactHR.MaxBlock())
	} else {
		log.Info("Input headers/bodies", "format", "geth-ancient",
			"path", ancientPath, "frozen", f.Frozen())
	}

	// Open MDBX with optimized parameters for ETH EL execution.
	// MapSize = 2 TB matches Erigon's default: Windows only MEM_RESERVE
	// the range (no commit charge) since WriteMap is OFF — the actual
	// committed memory follows the real file size.
	// RpAugmentLimit 256*1024 is Reth's fixed value: bounds the
	// reclaimed-list scan depth so GC stays predictable on chain-scale DBs.
	// MergeThreshold 2*8192 matches Erigon default — 4*8192 caused
	// more dirty-page churn per commit.
	// (Coalesce is no longer a flag in libmdbx ≥0.12 — coalescing is
	// automatic in the engine.)
	log.Info("Opening MDBX database", "path", datadir)
	if err := os.MkdirAll(datadir, 0755); err != nil {
		return err
	}
	logger := log2.New()
	dirtySpaceMB := c.Uint64("dirty-space-mb")
	mdbxOpts := mdbx.NewMDBX(logger).
		Path(datadir).
		Label(kv.ChainDB).
		PageSize(4096).
		MapSize(2 * datasize.TB).
		GrowthStep(2 * datasize.GB).
		WriteMergeThreshold(2 * 8192).
		RpAugmentLimit(256 * 1024).
		LifoReclaim().
		DirtySpace(uint64(datasize.ByteSize(dirtySpaceMB) * datasize.MB)).
		DBVerbosity(kv.DBVerbosityLvl(2))
	useWriteMap, useSafeNoSync, flagsLog := selectMDBXFlags(c.Bool("writemap"), c.Bool("safe-durable"))
	if useSafeNoSync {
		mdbxOpts = mdbxOpts.SafeNoSync()
	}
	if useWriteMap {
		mdbxOpts = mdbxOpts.WriteMap()
	}
	log.Info("MDBX flags", "flags", flagsLog, "dirty_MB", dirtySpaceMB)
	db, err := mdbxOpts.Open(context.Background())
	if err != nil {
		return fmt.Errorf("open mdbx: %w", err)
	}
	defer db.Close()

	// Load genesis state.
	{
		tx, err := db.BeginRw(context.Background())
		if err != nil {
			return err
		}
		var count int
		if genesisPath != "" {
			log.Info("Loading Ethereum genesis state", "path", genesisPath)
			count, err = ethel.InitEthGenesisState(tx, genesisPath)
		} else {
			log.Info("Loading Ethereum genesis state (built-in mainnet)")
			count, err = ethel.InitEthGenesisStateFromBytes(tx, params.EthMainnetGenesisJSON())
		}
		if err != nil {
			tx.Rollback()
			return fmt.Errorf("init genesis: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit genesis: %w", err)
		}
		log.Info("Genesis state loaded", "accounts", count)
	}

	// Open output freezer in chain/ directory.
	// Uses empty coreTableSpecs — no auto-create/truncate of headers/bodies.
	// All tables are opened on-demand via EnsureTableCompressed.
	// Output freezer in chain/freezer/ — isolated from compact files in chain/.
	outFreezerPath := filepath.Join(datadir, "chain", "freezer")
	if err := os.MkdirAll(outFreezerPath, 0755); err != nil {
		return err
	}
	outFreezer, err := freezer.New(outFreezerPath, 0)
	if err != nil {
		return fmt.Errorf("open output freezer: %w", err)
	}
	defer outFreezer.Close()
	log.Info("Output freezer opened", "path", outFreezerPath)

	// Set up executor.
	chainCfg := params.EthereumMainnetChainConfig
	engine := ethel.NewEthReplayEngine(chainCfg)

	cfg := ethel.ExecutorConfig{
		StartBlock:      startBlock,
		EndBlock:        endBlock,
		CommitInterval:  commitInterval,
		VerifyInterval:  verifyInterval,
		SkipErrors:      skipErrors,
		NoOutputs:       noOutputs,
		NoWitness:       c.Bool("no-witness"),
		ParallelEVM:         c.Bool("parallel-evm"),
		ParallelWorkers:     c.Int("parallel-workers"),
		TimingInterval:      c.Int("timing-interval"),
		PrefetchSpeculative: c.Bool("prefetch-speculative"),
		PrefetchEnabled:     c.Bool("prefetch"),
		PrewarmAccessList:   c.Bool("prewarm-al"),
	}
	if cfg.ParallelEVM {
		log.Warn("EXPERIMENTAL: --parallel-evm enabled (Phase 5 MVP). "+
			"Output freezer writes (receipts/senders/changesets) are SKIPPED "+
			"in this path. See docs/parallel_evm_plan.md",
			"workers", cfg.ParallelWorkers)
	}

	executor := ethel.NewExecutor(f, db, chainCfg, engine, cfg, outFreezer)
	if compactHR != nil && compactBR != nil {
		executor.SetCompactReaders(compactHR, compactBR)
		if compactHRPrefetch != nil && compactBRPrefetch != nil {
			executor.SetPrefetchCompactReaders(compactHRPrefetch, compactBRPrefetch)
		}
	}

	// Apply tunable read-cache budget. Defaults (4/32/2 GB acct/sto/code)
	// are calibrated for a 128 GB host doing forward-replay past block 13M
	// where the storage working set is the dominant read cost.
	acctGB := c.Uint64("cache-account-gb")
	stoGB := c.Uint64("cache-storage-gb")
	codeGB := c.Uint64("cache-code-gb")
	executor.SetCacheBudget(state.CacheBudget{
		AccountBytes: int64(acctGB) << 30,
		StorageBytes: int64(stoGB) << 30,
		CodeBytes:    int64(codeGB) << 30,
	})
	log.Info("Cache budget", "acct_GB", acctGB, "sto_GB", stoGB, "code_GB", codeGB)

	// Pre-computed senders (input data). Auto-detect:
	// 1. Freezer table format (senders.cidx in output freezer) — from sender-recovery --ancient
	// 2. SegmentStore format (chain/senders.cidx) — from sender-recovery --erigon-db
	senderFound := false
	// Check if the output freezer already has a senders table (same Freezer instance, no re-open).
	if tbl := outFreezer.Table("senders"); tbl != nil && tbl.Items() > 0 {
		executor.SetSenderFreezer(outFreezer)
		log.Info("Pre-computed senders loaded (freezer)", "path", outFreezerPath, "items", tbl.Items())
		senderFound = true
	}
	// Fallback: SegmentStore format. Check the canonical chain/freezer/
	// location first (commit cd0b0d87 moved all freezer-format output here),
	// then chain/ for any legacy datadirs, then the input ancient as a final
	// fallback.
	if !senderFound {
		for _, dir := range []string{filepath.Join(datadir, "chain", "freezer"), filepath.Join(datadir, "chain"), ancientPath} {
			sr, sErr := ethel.OpenSenderStore(dir)
			if sErr != nil || sr == nil {
				continue
			}
			executor.SetSenderStore(sr)
			log.Info("Pre-computed senders loaded (segment)", "path", dir, "maxBlock", sr.MaxBlock())
			senderFound = true
			break
		}
	}
	// Fallback: senders as a freezer table at the input dir (the format
	// produced by `ethexec sender-recovery --ancient`). Common when the
	// input dir holds N42 columnar headers/bodies plus a sibling
	// senders.cidx + senders.NNNN.cdat in standard freezer-batch format.
	if !senderFound {
		if tbl := f.Table("senders"); tbl != nil && tbl.Items() > 0 {
			executor.SetSenderFreezer(f)
			log.Info("Pre-computed senders loaded (input freezer)", "path", ancientPath, "items", tbl.Items())
			senderFound = true
		}
	}
	if !senderFound {
		log.Info("No pre-computed senders, using ecrecover from signatures")
	}

	// Auto-wire codes.cdat as a bytecode source. Probed in two places
	// in preference order: the configured ancient/input dir (where a
	// bundle ships codes.cidx alongside headerc/bodyc) and the output
	// freezer dir (legacy: code-import2fz wrote into <datadir>/chain/
	// freezer/codes.cidx). First hit wins.
	codesProbes := []string{ancientPath, outFreezerPath}
	for _, dir := range codesProbes {
		if dir == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, "codes.cidx")); err != nil {
			continue
		}
		r, err := ethel.NewCodesFreezerReader(dir)
		if err != nil {
			log.Warn("codes.cidx present but failed to open", "dir", dir, "err", err)
			break
		}
		executor.SetCodesFreezer(r)
		log.Info("Codes freezer loaded — MDBX Code table will be consulted only on miss",
			"dir", dir, "contracts", r.Items())
		break
	}

	// (Compact reader auto-wiring moved up next to freezer.New so it
	// runs before any code path that might depend on Frozen() / Ancient
	// from a partial geth ancient.)

	ctx, cancel := withShutdown()
	defer cancel()
	return executor.Run(ctx)
}

// selectMDBXFlags maps the CLI choices to the concrete MDBX flag set
// applied at env-open time. Pure function; the goal is to pin the
// default policy in tests so a future "let's flip WriteMap back on"
// edit lights up the regression that caused the Windows OOM at 16M
// blocks (mmap'd dirty pages reluctant to be reclaimed by the kernel
// → WS grew to MDBX-file-size, ~80 GB).
func selectMDBXFlags(writeMap, safeDurable bool) (useWriteMap, useSafeNoSync bool, label string) {
	label = "LifoReclaim"
	useSafeNoSync = !safeDurable
	if useSafeNoSync {
		label = "SafeNoSync+" + label
	}
	useWriteMap = writeMap
	if useWriteMap {
		label = "WriteMap+" + label
	}
	return
}

func runVerifyJournal(c *cli.Context) error {
	ancientPath := c.String("ancient")
	datadir := c.String("datadir")
	genesisPath := c.String("genesis")
	verifyInterval := c.Uint64("verify")
	endBlock := c.Uint64("end")

	// Open Geth input freezer (headers).
	inputF, err := freezer.NewReadOnly(ancientPath)
	if err != nil {
		return fmt.Errorf("open input freezer: %w", err)
	}
	defer inputF.Close()

	// Open leaves freezer.
	leavesDir := c.String("leaves")
	if leavesDir == "" {
		leavesDir = filepath.Join(datadir, "chain", "freezer")
	}
	log.Info("Opening leaves freezer", "path", leavesDir)
	outF, err := freezer.New(leavesDir, 0)
	if err != nil {
		return fmt.Errorf("open leaves freezer: %w", err)
	}
	defer outF.Close()

	rebuild := c.Bool("rebuild")
	var dbPath string
	if rebuild {
		dbPath = datadir
		log.Info("REBUILD mode: writing PlainState to datadir MDBX", "path", dbPath)
	} else {
		var err2 error
		dbPath, err2 = os.MkdirTemp("", "ethexec-verify-*")
		if err2 != nil {
			return fmt.Errorf("create temp dir: %w", err2)
		}
		defer os.RemoveAll(dbPath)
		log.Info("Using temp MDBX", "path", dbPath)
	}
	logger := log2.New()
	db, err := mdbx.NewMDBX(logger).
		Path(dbPath).
		Label(kv.ChainDB).
		PageSize(4096).
		MapSize(4 * datasize.GB).
		GrowthStep(1 * datasize.GB).
		DirtySpace(uint64(256 * datasize.MB)).
		DBVerbosity(kv.DBVerbosityLvl(2)).
		Open(context.Background())
	if err != nil {
		return fmt.Errorf("open mdbx: %w", err)
	}
	defer db.Close()

	// Load genesis state.
	tx, err := db.BeginRw(context.Background())
	if err != nil {
		return err
	}
	var count int
	if genesisPath != "" {
		log.Info("Loading genesis state", "path", genesisPath)
		count, err = ethel.InitEthGenesisState(tx, genesisPath)
	} else {
		log.Info("Loading genesis state (built-in mainnet)")
		count, err = ethel.InitEthGenesisStateFromBytes(tx, params.EthMainnetGenesisJSON())
	}
	if err != nil {
		tx.Rollback()
		return fmt.Errorf("init genesis: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit genesis: %w", err)
	}
	log.Info("Genesis loaded", "accounts", count)

	verifier := ethel.NewJournalVerifier(db, inputF, outF, verifyInterval, endBlock)

	ctx, cancel := withShutdown()
	defer cancel()
	return verifier.Run(ctx)
}

func runCSAnalyze(c *cli.Context) error {
	erigonDB := c.String("erigon-db")
	sampleBlocks := c.Uint64("sample")

	// Open Erigon MDBX READ-ONLY (Accede = open existing, no create/modify).
	logger := log2.New()
	db, err := mdbx.NewMDBX(logger).
		Path(erigonDB).
		Label(kv.ChainDB).
		Readonly(). // CRITICAL: read-only access to protect source data
		Accede().   // accept existing DB parameters
		DBVerbosity(kv.DBVerbosityLvl(2)).
		Open(context.Background())
	if err != nil {
		return fmt.Errorf("open erigon mdbx: %w", err)
	}
	defer db.Close()

	tx, err := db.BeginRo(context.Background())
	if err != nil {
		return fmt.Errorf("begin ro tx: %w", err)
	}
	defer tx.Rollback()

	result, err := cscompact.AnalyzeChangesets(tx, sampleBlocks)
	if err != nil {
		return err
	}

	log.Info("=== Analysis Summary ===")
	log.Info("AccountCS",
		"entries", result.AccTotalEntries,
		"uniqueAddrs", result.AccUniqueAddrs,
		"avgVal", fmt.Sprintf("%.1fB", result.AccAvgValLen),
		"zeroVals", result.AccZeroValues)
	for i, a := range result.TopAccAddrs {
		log.Info(fmt.Sprintf("  Top Account #%d", i+1),
			"addr", fmt.Sprintf("%x", a.Addr[:6]),
			"count", a.Count)
	}
	log.Info("StorageCS",
		"entries", result.StoTotalEntries,
		"uniqueAddrs", result.StoUniqueAddrs,
		"avgVal", fmt.Sprintf("%.1fB", result.StoAvgValLen),
		"zeroVals", result.StoZeroValues)
	for i, a := range result.TopStoAddrs {
		log.Info(fmt.Sprintf("  Top Storage #%d", i+1),
			"addr", fmt.Sprintf("%x", a.Addr[:6]),
			"count", a.Count)
	}
	return nil
}

func runCSCompact(c *cli.Context) error {
	erigonDB := c.String("erigon-db")
	datadir := c.String("datadir")
	startBlock := c.Uint64("start")
	endBlock := c.Uint64("end")

	// Open Erigon MDBX READ-ONLY.
	logger := log2.New()
	db, err := mdbx.NewMDBX(logger).
		Path(erigonDB).
		Label(kv.ChainDB).
		Readonly().
		Accede().
		DBVerbosity(kv.DBVerbosityLvl(2)).
		Open(context.Background())
	if err != nil {
		return fmt.Errorf("open erigon mdbx: %w", err)
	}
	defer db.Close()
	log.Info("Erigon MDBX opened READ-ONLY", "path", erigonDB)

	// Determine end block from changeset tables (NOT history — history
	// uses 0xFFFFFFFF shard markers that overflow).
	if err := db.View(context.Background(), changeset.RefusePackedStore); err != nil {
		return err
	}
	if endBlock == 0 {
		tx, err := db.BeginRo(context.Background())
		if err != nil {
			return err
		}
		// Try Reth names first (with 's'), then Erigon (no 's').
		for _, tbl := range []string{
			"AccountChangeSets", "StorageChangeSets",
			"AccountChangeSet", "StorageChangeSet",
		} {
			cursor, err := tx.Cursor(tbl)
			if err != nil {
				continue
			}
			k, v, err := cursor.Last()
			cursor.Close()
			if err != nil || k == nil || len(k) < 8 {
				continue
			}
			// Skip root DBI fallback (large blob values, not real changesets).
			if len(v) > 64 {
				continue
			}
			bn := cscompact.DetectBlockNum(k)
			log.Info("Table last key", "table", tbl, "keyLen", len(k), "blockNum", bn)
			if bn > 0 && bn < 1<<32 && bn+1 > endBlock {
				endBlock = bn + 1
			}
		}
		tx.Rollback()
		if endBlock == 0 {
			return fmt.Errorf("cannot determine end block from changeset tables")
		}
		log.Info("Detected end block", "endBlock", endBlock)
	}

	outputDir := filepath.Join(datadir, "chain", "freezer")

	ctx, cancel := withShutdown()
	defer cancel()

	// Detect table names (Erigon vs Reth).
	acctTable := detectRealTable(db, "AccountChangeSets", "AccountChangeSet")
	storTable := detectRealTable(db, "StorageChangeSets", "StorageChangeSet")

	log.Info("=== AccountCS compression ===", "table", acctTable)
	accComp := cscompact.NewAccountCSCompactor(db, outputDir)
	accComp.SetTableName(acctTable)
	if err := accComp.Run(ctx, startBlock, endBlock); err != nil {
		return fmt.Errorf("account cs: %w", err)
	}

	log.Info("=== StorageCS compression ===", "table", storTable)
	stoComp := cscompact.NewStorageCSCompactor(db, outputDir)
	stoComp.SetTableName(storTable)
	return stoComp.Run(ctx, startBlock, endBlock)
}

// openErigonDB opens an Erigon/Reth MDBX database in read-only Accede mode.
func openErigonDB(path string) (kv.RwDB, error) {
	logger := log2.New()
	db, err := mdbx.NewMDBX(logger).
		Path(path).Label(kv.ChainDB).Readonly().Accede().
		DBVerbosity(kv.DBVerbosityLvl(2)).
		Open(context.Background())
	if err != nil {
		return nil, fmt.Errorf("open erigon mdbx: %w", err)
	}
	log.Info("Erigon MDBX opened READ-ONLY", "path", path)
	return db, nil
}

// detectEndBlock probes the given table names and returns the highest block+1.
func detectEndBlock(db kv.RwDB, tables ...string) (uint64, error) {
	tx, err := db.BeginRo(context.Background())
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var endBlock uint64
	for _, tbl := range tables {
		cursor, err := tx.Cursor(tbl)
		if err != nil {
			continue
		}
		k, v, _ := cursor.Last()
		cursor.Close()
		if len(k) < 8 || len(v) > 64 {
			continue
		}
		bn := cscompact.DetectBlockNum(k)
		if bn > 0 && bn < 1<<32 && bn+1 > endBlock {
			endBlock = bn + 1
		}
	}
	if endBlock == 0 {
		return 0, fmt.Errorf("cannot determine end block from tables %v", tables)
	}
	log.Info("Detected end block", "endBlock", endBlock)
	return endBlock, nil
}

func runStorCSCompact(c *cli.Context) error {
	db, err := openErigonDB(c.String("erigon-db"))
	if err != nil {
		return err
	}
	defer db.Close()

	startBlock := c.Uint64("start")
	endBlock := c.Uint64("end")
	if endBlock == 0 {
		endBlock, err = detectEndBlock(db, "StorageChangeSets", "StorageChangeSet")
		if err != nil {
			return err
		}
	}

	ctx, cancel := withShutdown()
	defer cancel()

	storTable := detectRealTable(db, "StorageChangeSets", "StorageChangeSet")
	log.Info("=== StorageCS compression ===", "table", storTable)
	stoComp := cscompact.NewStorageCSCompactor(db, filepath.Join(c.String("datadir"), "chain"))
	stoComp.SetTableName(storTable)
	return stoComp.Run(ctx, startBlock, endBlock)
}

func runStorHistBuild(c *cli.Context) error {
	db, err := openErigonDB(c.String("erigon-db"))
	if err != nil {
		return err
	}
	defer db.Close()

	startBlock := c.Uint64("start")
	endBlock := c.Uint64("end")
	if endBlock == 0 {
		endBlock, err = detectEndBlock(db, "StorageChangeSets", "StorageChangeSet")
		if err != nil {
			return err
		}
	}

	ctx, cancel := withShutdown()
	defer cancel()

	stoBuilder := cscompact.NewStorageHistoryBuilder(db, filepath.Join(c.String("datadir"), "chain"))
	return stoBuilder.BuildFromChangesets(ctx, startBlock, endBlock)
}

func runHistoryBuild(c *cli.Context) error {
	erigonDB := c.String("erigon-db")
	datadir := c.String("datadir")
	startBlock := c.Uint64("start")
	endBlock := c.Uint64("end")

	logger := log2.New()
	db, err := mdbx.NewMDBX(logger).
		Path(erigonDB).Label(kv.ChainDB).Readonly().Accede().
		DBVerbosity(kv.DBVerbosityLvl(2)).
		Open(context.Background())
	if err != nil {
		return fmt.Errorf("open erigon mdbx: %w", err)
	}
	defer db.Close()
	log.Info("Erigon MDBX opened READ-ONLY", "path", erigonDB)
	if err := db.View(context.Background(), changeset.RefusePackedStore); err != nil {
		return err
	}

	if endBlock == 0 {
		tx, _ := db.BeginRo(context.Background())
		for _, tbl := range []string{
			"AccountChangeSets", "StorageChangeSets",
			"AccountChangeSet", "StorageChangeSet",
		} {
			cursor, err := tx.Cursor(tbl)
			if err != nil {
				continue
			}
			k, v, _ := cursor.Last()
			cursor.Close()
			if len(k) < 8 || len(v) > 64 {
				continue
			}
			bn := cscompact.DetectBlockNum(k)
			if bn > 0 && bn < 1<<32 && bn+1 > endBlock {
				endBlock = bn + 1
			}
		}
		tx.Rollback()
		if endBlock == 0 {
			return fmt.Errorf("cannot determine end block from changeset tables")
		}
		log.Info("Detected end block", "endBlock", endBlock)
	}

	ctx, cancel := withShutdown()
	defer cancel()

	histDir := filepath.Join(datadir, "chain", "freezer")

	fromCS := c.Bool("from-changesets")

	log.Info("=== Account History ===", "fromChangesets", fromCS)
	accBuilder := cscompact.NewAccountHistoryBuilder(db, histDir)
	if fromCS {
		if err := accBuilder.BuildFromChangesets(ctx, startBlock, endBlock); err != nil {
			return fmt.Errorf("account history: %w", err)
		}
	} else {
		if err := accBuilder.BuildRange(ctx, startBlock, endBlock); err != nil {
			return fmt.Errorf("account history: %w", err)
		}
	}

	log.Info("=== Storage History ===", "fromChangesets", fromCS)
	stoBuilder := cscompact.NewStorageHistoryBuilder(db, histDir)
	if fromCS {
		return stoBuilder.BuildFromChangesets(ctx, startBlock, endBlock)
	}
	return stoBuilder.BuildRange(ctx, startBlock, endBlock)
}

// runTxLookupQuery looks up a single tx hash, or self-verifies the segments:
// for each sampled block it decodes the real body from the geth ancient
// freezer, hashes first/middle/last tx, and checks Lookup returns exactly that
// block; plus a random-hash negative probe. Exits non-zero on any mismatch.
func runTxLookupQuery(c *cli.Context) error {
	dir := c.String("dir")
	svc, err := txlookup.NewService(dir)
	if err != nil {
		return fmt.Errorf("open segments: %w", err)
	}

	if txHex := c.String("tx"); txHex != "" {
		h := types.HexToHash(txHex)
		blk, err := svc.Lookup(nil, h)
		if err != nil {
			return err
		}
		if blk == nil {
			fmt.Printf("%s -> NOT FOUND\n", h.Hex())
		} else {
			fmt.Printf("%s -> block %d\n", h.Hex(), *blk)
		}
		return nil
	}

	ancientPath := c.String("ancient")
	if ancientPath == "" {
		return fmt.Errorf("--tx or --ancient required")
	}
	f, err := freezer.NewReadOnly(ancientPath)
	if err != nil {
		return fmt.Errorf("open input freezer: %w", err)
	}
	defer f.Close()

	// The segments are effectively no-LFP (recsplit only materializes the
	// existence fingerprint when Enums is on), so a bare Lookup phantom-hits
	// the newest segment for any foreign hash. Production wiring therefore
	// REQUIRES the verifier: confirm each candidate block really contains the
	// hash, else keep probing older segments. Mirror that here.
	svc.SetVerifier(func(blockNum uint64, txHash types.Hash) (uint64, bool) {
		bodyData, err := f.Ancient(freezer.TableBodies, blockNum)
		if err != nil {
			return 0, false
		}
		body, err := ethel.DecodeGethBody(bodyData)
		if err != nil {
			return 0, false
		}
		for i, tx := range body.Transactions {
			if tx.Hash() == txHash {
				return uint64(i), true
			}
		}
		return 0, false
	})

	var blocks []uint64
	for _, s := range strings.Split(c.String("blocks"), ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return fmt.Errorf("bad block %q: %w", s, err)
		}
		blocks = append(blocks, n)
	}
	if len(blocks) == 0 {
		return fmt.Errorf("--blocks required with --ancient")
	}

	failed := 0
	checked := 0
	for _, blockNum := range blocks {
		bodyData, err := f.Ancient(freezer.TableBodies, blockNum)
		if err != nil {
			return fmt.Errorf("read body %d: %w", blockNum, err)
		}
		body, err := ethel.DecodeGethBody(bodyData)
		if err != nil {
			return fmt.Errorf("decode body %d: %w", blockNum, err)
		}
		if len(body.Transactions) == 0 {
			fmt.Printf("block %d: empty, skipped\n", blockNum)
			continue
		}
		samples := []int{0, len(body.Transactions) / 2, len(body.Transactions) - 1}
		for _, i := range samples {
			h := body.Transactions[i].Hash()
			got, err := svc.Lookup(nil, h)
			checked++
			switch {
			case err != nil:
				fmt.Printf("FAIL block %d tx[%d] %s: %v\n", blockNum, i, h.Hex(), err)
				failed++
			case got == nil:
				fmt.Printf("FAIL block %d tx[%d] %s: not found\n", blockNum, i, h.Hex())
				failed++
			case *got != blockNum:
				fmt.Printf("FAIL block %d tx[%d] %s: resolved to block %d\n", blockNum, i, h.Hex(), *got)
				failed++
			default:
				fmt.Printf("ok   block %d tx[%d] %s\n", blockNum, i, h.Hex())
			}
		}
	}

	// Negative probe: a hash that cannot exist must not resolve.
	var bogus types.Hash
	copy(bogus[:], []byte("txlookup-negative-probe-hash!!!!"))
	if got, err := svc.Lookup(nil, bogus); err != nil {
		fmt.Printf("FAIL negative probe: %v\n", err)
		failed++
	} else if got != nil {
		fmt.Printf("FAIL negative probe resolved to block %d (phantom)\n", *got)
		failed++
	} else {
		fmt.Printf("ok   negative probe not found\n")
	}
	checked++

	fmt.Printf("txlookup-query: %d checked, %d failed\n", checked, failed)
	if failed > 0 {
		return fmt.Errorf("%d verification failures", failed)
	}
	return nil
}

func runTxLookupBuild(c *cli.Context) error {
	ancientPath := c.String("ancient")
	erigonDB := c.String("erigon-db")
	datadir := c.String("datadir")
	startBlock := c.Uint64("start")
	endBlock := c.Uint64("end")

	outputDir := filepath.Join(datadir, "chain", "freezer")
	ctx, cancel := withShutdown()
	defer cancel()

	// Reth/Erigon MDBX path — read from TransactionHashNumbers + TransactionBlocks.
	if erigonDB != "" {
		logger := log2.New()
		db, err := mdbx.NewMDBX(logger).
			Path(erigonDB).Label(kv.ChainDB).Readonly().Accede().
			DBVerbosity(kv.DBVerbosityLvl(2)).
			Open(context.Background())
		if err != nil {
			return fmt.Errorf("open mdbx: %w", err)
		}
		defer db.Close()
		log.Info("MDBX opened READ-ONLY for txindex", "path", erigonDB)

		if endBlock == 0 {
			endBlock = detectRethEndBlock(db)
			if endBlock == 0 {
				return fmt.Errorf("cannot detect end block from MDBX")
			}
			log.Info("Detected end block", "endBlock", endBlock)
		}

		builder := txlookup.NewRethBuilder(db, outputDir)
		return builder.BuildRange(ctx, startBlock, endBlock)
	}

	// Geth ancient freezer path.
	if ancientPath == "" {
		return fmt.Errorf("--ancient or --erigon-db is required")
	}
	f, err := freezer.NewReadOnly(ancientPath)
	if err != nil {
		return fmt.Errorf("open input freezer: %w", err)
	}
	defer f.Close()
	log.Info("Input freezer opened", "frozen", f.Frozen())

	if endBlock == 0 {
		endBlock = f.Frozen()
	}

	builder := txlookup.NewSegmentBuilder(f, outputDir, ethelBodyTxHashes)
	return builder.BuildRange(ctx, startBlock, endBlock)
}

func runBodyCompact(c *cli.Context) error {
	ancientPath := c.String("ancient")
	datadir := c.String("datadir")

	f, err := freezer.NewReadOnly(ancientPath)
	if err != nil {
		return fmt.Errorf("open input freezer: %w", err)
	}
	defer f.Close()
	log.Info("Input freezer opened", "frozen", f.Frozen())

	outputDir := filepath.Join(datadir, "chain", "freezer")
	stage := ethel.NewBodyCompactStage(f, outputDir)
	// Log what layout this run actually produced: a regenerated set and a
	// legacy set are indistinguishable by filename.
	if fb := c.Int("frame-blocks"); fb >= 0 {
		stage.SetFrameSize(fb)
	}
	log.Info("Segment framing", "frameBlocks", stage.FrameSize())

	ctx, cancel := withShutdown()
	defer cancel()
	return stage.Run(ctx)
}

func runHeaderCompact(c *cli.Context) error {
	ancientPath := c.String("ancient")
	datadir := c.String("datadir")

	f, err := freezer.NewReadOnly(ancientPath)
	if err != nil {
		return fmt.Errorf("open input freezer: %w", err)
	}
	defer f.Close()
	log.Info("Input freezer opened", "frozen", f.Frozen())

	outputDir := filepath.Join(datadir, "chain", "freezer")

	stage := ethel.NewHeaderCompactStage(f, outputDir)
	// Log what layout this run actually produced: a regenerated set and a
	// legacy set are indistinguishable by filename.
	if fb := c.Int("frame-blocks"); fb >= 0 {
		stage.SetFrameSize(fb)
	}
	log.Info("Segment framing", "frameBlocks", stage.FrameSize())

	ctx, cancel := withShutdown()
	defer cancel()
	return stage.Run(ctx)
}

func runCompact(c *cli.Context) error {
	srcDir := filepath.Join(c.String("datadir"), "ancient")
	dstDir := filepath.Join(c.String("output"), "ancient")

	log.Info("Compacting freezer tables", "src", srcDir, "dst", dstDir)
	if err := freezer.CompactAll(srcDir, dstDir); err != nil {
		return err
	}
	log.Info("Compaction complete")
	return nil
}

func runReceiptCopy(c *cli.Context) error {
	ancientPath := c.String("ancient")
	datadir := c.String("datadir")
	workers := c.Int("workers")

	// Open Geth input freezer (read-only).
	f, err := freezer.NewReadOnly(ancientPath)
	if err != nil {
		return fmt.Errorf("open input freezer: %w", err)
	}
	defer f.Close()
	log.Info("Input freezer opened", "frozen", f.Frozen())

	// Write receipts to the output ancient directory.
	ancientOut := filepath.Join(datadir, "chain", "freezer")
	if err := os.MkdirAll(ancientOut, 0755); err != nil {
		return err
	}
	of, err := freezer.New(ancientOut, 0)
	if err != nil {
		return fmt.Errorf("open output freezer: %w", err)
	}
	defer of.Close()

	stage := ethel.NewReceiptStage(f, of, workers)

	ctx, cancel := withShutdown()
	defer cancel()
	return stage.Run(ctx)
}

func runSenderRecovery(c *cli.Context) error {
	ancientPath := c.String("ancient")
	bodycPath := c.String("bodyc")
	erigonDB := c.String("erigon-db")
	datadir := c.String("datadir")
	startBlock := c.Uint64("start")
	endBlock := c.Uint64("end")

	ctx, cancel := withShutdown()
	defer cancel()

	// Reth MDBX path — read from TransactionSenders.
	if erigonDB != "" {
		logger := log2.New()
		db, err := mdbx.NewMDBX(logger).
			Path(erigonDB).Label(kv.ChainDB).Readonly().Accede().
			DBVerbosity(kv.DBVerbosityLvl(2)).
			Open(context.Background())
		if err != nil {
			return fmt.Errorf("open mdbx: %w", err)
		}
		defer db.Close()
		log.Info("MDBX opened READ-ONLY for senders", "path", erigonDB)

		if endBlock == 0 {
			endBlock = detectRethEndBlock(db)
			if endBlock == 0 {
				return fmt.Errorf("cannot detect end block from MDBX")
			}
			log.Info("Detected end block", "endBlock", endBlock)
		}

		outputDir := filepath.Join(datadir, "chain", "freezer")
		exporter := ethel.NewRethSenderExporter(db, outputDir)
		return exporter.Export(ctx, startBlock, endBlock)
	}

	// Pick header/body source: geth ancient OR N42 columnar bodyc.
	// Both routed through OpenHeadersBodiesSource which auto-detects by
	// probing for headerc.cidx (N42 columnar marker).
	if ancientPath == "" && bodycPath == "" {
		return fmt.Errorf("one of --ancient, --bodyc, or --erigon-db is required")
	}
	if ancientPath != "" && bodycPath != "" {
		return fmt.Errorf("--ancient and --bodyc are mutually exclusive")
	}
	inputPath := ancientPath
	if bodycPath != "" {
		inputPath = bodycPath
	}
	workers := c.Int("workers")
	inputSrc, err := ethel.OpenHeadersBodiesSource(inputPath)
	if err != nil {
		return fmt.Errorf("open input source %s: %w", inputPath, err)
	}
	defer inputSrc.Close()
	log.Info("Sender recovery input source", "path", inputPath, "maxBlock", inputSrc.MaxBlock())

	ancientOut := filepath.Join(datadir, "chain", "freezer")
	if err := os.MkdirAll(ancientOut, 0755); err != nil {
		return err
	}
	of, err := freezer.New(ancientOut, 0)
	if err != nil {
		return fmt.Errorf("open output freezer: %w", err)
	}
	defer of.Close()

	stage := ethel.NewSenderStage(inputSrc, of, params.EthereumMainnetChainConfig, workers)
	if c.IsSet("start") || c.IsSet("end") {
		stage.SetRange(startBlock, endBlock)
	}
	return stage.Run(ctx)
}

func runRebuildState(c *cli.Context) error {
	ancientPath := c.String("ancient")
	datadir := c.String("datadir")
	leavesDir := c.String("leaves")
	startBlock := c.Uint64("start")
	endBlock := c.Uint64("end")
	verifyInterval := c.Uint64("verify")
	evmFromFallback := c.Bool("evm-from-fallback")
	persistTrie := c.Bool("persist-trie")
	startWasSet := c.IsSet("start")
	dirtySpaceGB := c.Uint64("dirty-space-gb")
	if dirtySpaceGB == 0 {
		dirtySpaceGB = 2
	}

	// Optional [TRACK] address. Forwards to modules/state which gates
	// per-address debug prints in PlainStateBuffer / BufferedPlainState
	// reader+writer + ApplyTo.sweep. Validated as 20-byte hex; empty
	// flag = no tracking.
	if rawAddr := c.String("track-addr"); rawAddr != "" {
		s := strings.TrimPrefix(rawAddr, "0x")
		s = strings.TrimPrefix(s, "0X")
		raw, err := hex.DecodeString(s)
		if err != nil || len(raw) != 20 {
			return fmt.Errorf("--track-addr must be 20-byte hex (got len=%d, err=%v)", len(raw), err)
		}
		var a types.Address
		copy(a[:], raw)
		state.SetTrackedAddr(&a)
		log.Info("rebuild-state: TRACK enabled", "addr", a)
	}

	if leavesDir == "" {
		leavesDir = filepath.Join(datadir, "chain", "freezer")
	}

	logger := log2.New()
	// Auto-detect: if MDBX exists at datadir, use Accede (preserve geometry);
	// otherwise create with default geometry (rebuild from scratch).
	hasMDBX := false
	if fi, err := os.Stat(filepath.Join(datadir, "mdbx.dat")); err == nil && fi.Size() > 0 {
		hasMDBX = true
	}
	mdbxBuilder := mdbx.NewMDBX(logger).
		Path(datadir).
		Label(kv.ChainDB).
		PageSize(4096).
		MapSize(2 * datasize.TB).
		GrowthStep(4 * datasize.GB).
		DirtySpace(dirtySpaceGB * uint64(datasize.GB)).
		DBVerbosity(kv.DBVerbosityLvl(2))
	if hasMDBX {
		mdbxBuilder = mdbxBuilder.Accede()
	}
	db, err := mdbxBuilder.Open(context.Background())
	if err != nil {
		return fmt.Errorf("open mdbx: %w", err)
	}
	defer db.Close()

	// Auto-resume: if --start wasn't provided and the datadir has a
	// recorded ethel_progress, start from that block + 1 instead of 0.
	// Saves the user from having to remember the exact checkpoint height
	// between runs. --start 0 explicitly still clears and rebuilds from
	// genesis.
	//
	// Two progress markers can exist:
	//   DbInfo/ethel_progress              — set ONLY at RebuildState
	//                                        end; STALE if rebuild crashed
	//                                        mid-run. Observed on
	//                                        D:/N42-eth1177 reading 12.5M
	//                                        when the executor had
	//                                        actually pushed PlainState to
	//                                        25.1M via SyncStageProgress.
	//   SyncStageProgress/ethel-last-block — set per-batch by
	//                                        ethel.WriteProgress
	//                                        (progress.go:34) — AUTHORITATIVE.
	// We read BOTH and use max(). If they disagree, log loudly so the
	// operator notices the inconsistency.
	if !startWasSet && hasMDBX {
		roTx, rerr := db.BeginRo(context.Background())
		if rerr == nil {
			var dbInfoProgress, syncProgress uint64
			if v, _ := roTx.GetOne("DbInfo", []byte("ethel_progress")); len(v) == 8 {
				dbInfoProgress = binary.BigEndian.Uint64(v)
			}
			if v, _ := roTx.GetOne(kv.SyncStageProgress, []byte("ethel-last-block")); len(v) == 8 {
				syncProgress = binary.BigEndian.Uint64(v)
			}
			roTx.Rollback()
			progress := dbInfoProgress
			source := "DbInfo/ethel_progress"
			if syncProgress > dbInfoProgress {
				progress = syncProgress
				source = "SyncStageProgress/ethel-last-block"
			}
			if syncProgress != 0 && dbInfoProgress != syncProgress {
				log.Warn("Progress markers disagree — using max (authoritative)",
					"db_info", dbInfoProgress, "sync_stage", syncProgress, "chosen_source", source)
			}
			if progress > 0 {
				startBlock = progress + 1
				log.Info("Auto-resuming",
					"progress", progress, "startBlock", startBlock, "source", source)
			}
		}
	}

	ctx, cancel := withShutdown()
	defer cancel()

	// Open Geth input freezer up front for periodic verify and final verify.
	inputF, err := freezer.NewReadOnly(ancientPath)
	if err != nil {
		return fmt.Errorf("open geth ancient: %w", err)
	}
	defer inputF.Close()

	// Resolve wipes sidecar: explicit flag wins; otherwise auto-detect
	// <leavesDir>/wipes.cidx and use that dir when present.
	wipesSidecar := c.String("wipes-sidecar")
	if wipesSidecar == "" {
		if _, statErr := os.Stat(filepath.Join(leavesDir, freezer.TableWipes+".cidx")); statErr == nil {
			wipesSidecar = leavesDir
			log.Info("Wipes sidecar auto-detected", "dir", wipesSidecar)
		}
	}

	opts := ethel.RebuildOptions{
		StartBlock:      startBlock,
		VerifyInterval:  verifyInterval,
		InputFreezer:    inputF,
		ChainConfig:     params.EthereumMainnetChainConfig,
		GethFreezer:     inputF,
		EVMFromFallback: evmFromFallback,
		PersistTrie:     persistTrie,
		WipesSidecarDir: wipesSidecar,
	}
	if err := ethel.RebuildStateWith(ctx, db, leavesDir, endBlock, opts); err != nil {
		return err
	}
	if c.Bool("skip-final-verify") {
		log.Info("Skipping post-rebuild HPH state-root verify (--skip-final-verify). Trust shifts to upstream bundle hash.")
		return nil
	}
	// Clamp endBlock to the leaves freezer's item count — the rebuild
	// stopped there, so VerifyRebuildRoot must compare OUR state at
	// min(endBlock, freezer.items)-1 against geth's header at that same
	// block. Without this, --end X where X > freezer.items gives a false
	// MISMATCH: our state is at freezer.items-1 but we'd verify at X-1.
	verifyEnd := endBlock
	if t, terr := freezer.NewFreezerTableReadOnly(leavesDir, freezer.TableAccountChanges, "c"); terr == nil {
		if items := t.Items(); verifyEnd == 0 || items < verifyEnd {
			verifyEnd = items
		}
		t.Close()
	}
	ethel.VerifyRebuildRoot(ctx, db, inputF, verifyEnd, min(runtime.NumCPU(), 16))
	return nil
}

func runVerifyRoot(c *cli.Context) error {
	ancientPath := c.String("ancient")
	datadir := c.String("datadir")
	blockNum := c.Uint64("block")

	logger := log2.New()
	// MapSize 4 TB so RebuildHashedStateETL can append HashedAccounts +
	// HashedStorage (10M+ accounts × 32M+ storage rows past block 12M)
	// without MDBX_MAP_FULL. NOTE: Accede() short-circuits SetGeometry
	// in lib/kv/mdbx, so MapSize would be ignored if combined; we open
	// as exclusive primary to ensure the geometry is applied. Verify-root
	// is single-shot read+temp-write, fine to hold the DB exclusively.
	db, err := mdbx.NewMDBX(logger).
		Path(datadir).
		Label(kv.ChainDB).
		MapSize(4 * datasize.TB).
		GrowthStep(2 * datasize.GB).
		Open(context.Background())
	if err != nil {
		return fmt.Errorf("open mdbx: %w", err)
	}
	defer db.Close()

	inputF, err := freezer.NewReadOnly(ancientPath)
	if err != nil {
		return fmt.Errorf("open geth ancient: %w", err)
	}
	defer inputF.Close()

	workers := c.Int("workers")
	if workers <= 0 {
		workers = min(runtime.NumCPU(), 16)
	}
	// VerifyRebuildRoot takes endBlock (exclusive), verifies at endBlock-1.
	// Pass blockNum+1 so it verifies AT blockNum.
	ethel.VerifyRebuildRoot(context.Background(), db, inputF, blockNum+1, workers)
	return nil
}

func runVerifyIncremental(c *cli.Context) error {
	ancientPath := c.String("ancient")
	datadir := c.String("datadir")
	leavesDir := c.String("leaves")
	startBlock := c.Uint64("start")
	endBlock := c.Uint64("end")
	commitEvery := c.Uint64("commit-every")

	if err := refuseProfile1(datadir, "ethexec unwind"); err != nil {
		return err
	}
	if leavesDir == "" {
		leavesDir = filepath.Join(datadir, "chain", "freezer")
	}

	logger := log2.New()
	db, err := mdbx.NewMDBX(logger).
		Path(datadir).
		Label(kv.ChainDB).
		Accede().
		Open(context.Background())
	if err != nil {
		return fmt.Errorf("open mdbx: %w", err)
	}
	defer db.Close()

	ctx, cancel := withShutdown()
	defer cancel()

	inputF, err := freezer.NewReadOnly(ancientPath)
	if err != nil {
		return fmt.Errorf("open geth ancient: %w", err)
	}
	defer inputF.Close()

	opts := ethel.VerifyIncrementalOptions{
		StartBlock:     startBlock,
		EndBlock:       endBlock,
		LeavesDir:      leavesDir,
		InputFreezer:   inputF,
		CommitEvery:    commitEvery,
		UseIncremental: c.Bool("use-incremental"),
	}
	return ethel.VerifyIncremental(ctx, db, opts)
}

func runUnwind(c *cli.Context) error {
	ancientPath := c.String("ancient")
	datadir := c.String("datadir")
	leavesDir := c.String("leaves")
	targetBlock := c.Uint64("target")

	if leavesDir == "" {
		leavesDir = filepath.Join(datadir, "chain", "freezer")
	}

	logger := log2.New()
	db, err := mdbx.NewMDBX(logger).
		Path(datadir).
		Label(kv.ChainDB).
		Accede().
		DBVerbosity(kv.DBVerbosityLvl(2)).
		Open(context.Background())
	if err != nil {
		return fmt.Errorf("open mdbx: %w", err)
	}
	defer db.Close()

	_, cancel := withShutdown()
	defer cancel()

	// Open output freezer (acctcs/storcs) — Reorg reads OLD values from here.
	outFreezer, err := freezer.New(leavesDir, 0)
	if err != nil {
		return fmt.Errorf("open output freezer: %w", err)
	}
	defer outFreezer.Close()

	inputF, err := freezer.NewReadOnly(ancientPath)
	if err != nil {
		return fmt.Errorf("open geth ancient: %w", err)
	}
	defer inputF.Close()

	if err := ethel.Reorg(db, outFreezer, targetBlock); err != nil {
		return fmt.Errorf("reorg: %w", err)
	}
	// Skip verify (too slow for debugging). Use compare-root separately if needed.
	log.Info("Unwind complete (verify skipped)", "target", targetBlock)
	return nil
}

// detectRealTable returns the first table name that has real DupSort data
// (small values), distinguishing from root DBI fallback (large blobs).
func detectRealTable(db kv.RoDB, candidates ...string) string {
	tx, err := db.BeginRo(context.Background())
	if err != nil {
		return candidates[0]
	}
	defer tx.Rollback()
	for _, tbl := range candidates {
		cursor, err := tx.Cursor(tbl)
		if err != nil {
			continue
		}
		k, v, _ := cursor.First()
		cursor.Close()
		if k != nil && len(k) >= 8 && len(v) <= 64 {
			return tbl
		}
	}
	return candidates[0]
}

// detectRethEndBlock finds the highest block number from Reth's TransactionBlocks
// table (last value = last blockNum). Works for both Reth and Erigon MDBX.
func detectRethEndBlock(db kv.RoDB) uint64 {
	tx, err := db.BeginRo(context.Background())
	if err != nil {
		return 0
	}
	defer tx.Rollback()

	// Best source: TransactionBlocks last entry's value = highest blockNum.
	cursor, err := tx.Cursor("TransactionBlocks")
	if err == nil {
		_, v, _ := cursor.Last()
		cursor.Close()
		if len(v) >= 8 {
			bn := binary.LittleEndian.Uint64(v) // Reth stores values in LE
			if bn > 0 && bn < 1<<32 {
				return bn + 1
			}
		}
	}

	// Fallback: scan changeset tables.
	for _, tbl := range []string{
		"AccountChangeSets", "StorageChangeSets",
		"AccountChangeSet", "StorageChangeSet",
	} {
		cursor, err := tx.Cursor(tbl)
		if err != nil {
			continue
		}
		k, _, _ := cursor.Last()
		cursor.Close()
		if len(k) < 8 {
			continue
		}
		bn := cscompact.DetectBlockNum(k)
		if bn > 0 && bn < 1<<32 {
			return bn + 1
		}
	}
	return 0
}

func runScanCS(c *cli.Context) error {
	datadir := c.String("datadir")
	leavesDir := c.String("leaves")
	startBlock := c.Uint64("start")
	endBlock := c.Uint64("end")

	if leavesDir == "" {
		leavesDir = filepath.Join(datadir, "chain", "freezer")
	}

	type tableInfo struct {
		name string
		tbl  *freezer.FreezerTable
		decode func([]byte) error
	}

	acctTbl, err := freezer.NewFreezerTableReadOnly(leavesDir, "acctcs", "c")
	if err != nil {
		return fmt.Errorf("open acctcs: %w", err)
	}
	defer acctTbl.Close()
	acctTbl.ForceBatchSize(freezer.BatchSize)
	acctTbl.SetCompressed(true)

	stoTbl, err := freezer.NewFreezerTableReadOnly(leavesDir, "storcs", "c")
	if err != nil {
		return fmt.Errorf("open storcs: %w", err)
	}
	defer stoTbl.Close()
	stoTbl.ForceBatchSize(freezer.BatchSize)
	stoTbl.SetCompressed(true)

	tables := []tableInfo{
		{"acctcs", acctTbl, func(data []byte) error {
			if len(data) == 0 { return nil }
			_, err := ethel.DecodeAccountChanges(data)
			return err
		}},
		{"storcs", stoTbl, func(data []byte) error {
			if len(data) == 0 { return nil }
			_, err := ethel.DecodeStorageChanges(data)
			return err
		}},
	}

	for _, ti := range tables {
		items := ti.tbl.Items()
		end := endBlock
		if end == 0 || end > items {
			end = items
		}
		start := startBlock
		fmt.Printf("\n=== %s: items=%d scan=%d..%d ===\n", ti.name, items, start, end)

		inBad := false
		badStart := uint64(0)
		badCount := 0
		goodCount := 0
		lastGood := uint64(0)

		// Scan every block individually
		for blk := start; blk < end; blk++ {
			data, err := ti.tbl.Retrieve(blk)
			blockOK := err == nil
			if blockOK {
				blockOK = ti.decode(data) == nil
			}

			if !blockOK {
				if !inBad {
					inBad = true
					badStart = blk
					badCount++
				}
			} else {
				if inBad {
					fmt.Printf("  BAD: blocks %d - %d (%d blocks)\n", badStart, blk-1, blk-badStart)
					inBad = false
				}
				goodCount++
				lastGood = blk
			}
			if blk > 0 && blk%5000000 == 0 {
				fmt.Printf("  ... scanned %d/%d\n", blk, end)
			}
		}
		if inBad {
			fmt.Printf("  BAD: blocks %d - %d (to end)\n", badStart, end-1)
		}
		fmt.Printf("  good batches: %d, bad regions: %d, lastGoodBlock: %d\n", goodCount, badCount, lastGood)
	}
	return nil
}

// runCloneState copies PlainState + progress from src to a freshly
// created dst datadir with 2 TB MapSize. Escapes MapSize cap
// inheritance without rerunning the multi-hour changeset replay.
func runCloneState(c *cli.Context) error {
	srcPath := c.String("src")
	dstPath := c.String("dst")
	batchN := c.Int("batch")
	if batchN <= 0 {
		batchN = 500_000
	}

	// Refuse to write into an existing dst — clone must land fresh so
	// the 2 TB MapSize actually takes effect via SetGeometry.
	if fi, err := os.Stat(filepath.Join(dstPath, "mdbx.dat")); err == nil && fi.Size() > 0 {
		return fmt.Errorf("--dst %s already contains an mdbx.dat (size=%d); delete it first so SetGeometry(2TB) applies to a fresh file",
			dstPath, fi.Size())
	}

	logger := log2.New()

	// Open src read-only, Accede so we inherit whatever geometry it has.
	srcDB, err := mdbx.NewMDBX(logger).
		Path(srcPath).
		Label(kv.ChainDB).
		Accede().
		Readonly().
		Open(context.Background())
	if err != nil {
		return fmt.Errorf("open src %s: %w", srcPath, err)
	}
	defer srcDB.Close()

	// Open dst fresh with full 2 TB MapSize + matching page/growth params.
	if err := os.MkdirAll(dstPath, 0755); err != nil {
		return fmt.Errorf("mkdir dst: %w", err)
	}
	dstDB, err := mdbx.NewMDBX(logger).
		Path(dstPath).
		Label(kv.ChainDB).
		PageSize(4096).
		MapSize(2 * datasize.TB).
		GrowthStep(4 * datasize.GB).
		DirtySpace(uint64(2 * datasize.GB)).
		Open(context.Background())
	if err != nil {
		return fmt.Errorf("open dst %s: %w", dstPath, err)
	}
	defer dstDB.Close()

	ctx, cancel := withShutdown()
	defer cancel()

	log.Info("Cloning PlainState", "src", srcPath, "dst", dstPath, "batch", batchN)
	if err := ethel.CloneState(ctx, srcDB, dstDB, ethel.CloneStateOptions{BatchN: batchN}); err != nil {
		return err
	}
	log.Info("Clone complete. Next step: rebuild-state --datadir "+dstPath+" --persist-trie (auto-resume skips replay)", "dst", dstPath)
	return nil
}

// runVerifyCSRoot: rebuild PlainState from changesets to a given block,
// then compute state root (MPT) and compare against the header.
// No EVM execution. For bisecting changeset corruption.
func runVerifyCSRoot(c *cli.Context) error {
	ancientPath := c.String("ancient")
	datadir := c.String("datadir")
	leavesDir := c.String("leaves")
	targetBlock := c.Uint64("block")

	// 1. Create fresh MDBX.
	if err := os.MkdirAll(datadir, 0755); err != nil {
		return err
	}
	logger := log2.New()
	db, err := mdbx.NewMDBX(logger).
		Path(datadir).
		Label(kv.ChainDB).
		PageSize(4096).
		MapSize(64 * datasize.GB).
		GrowthStep(2 * datasize.GB).
		DirtySpace(uint64(512 * datasize.MB)).
		DBVerbosity(kv.DBVerbosityLvl(2)).
		Open(context.Background())
	if err != nil {
		return fmt.Errorf("open mdbx: %w", err)
	}
	defer db.Close()

	ctx, cancel := withShutdown()
	defer cancel()

	// 2. Open Geth ancient for header verification.
	inputF, err := freezer.NewReadOnly(ancientPath)
	if err != nil {
		return fmt.Errorf("open geth ancient: %w", err)
	}
	defer inputF.Close()

	// 3. Check current progress — resume from there if already partially built.
	var startBlock uint64
	{
		rtx, err := db.BeginRo(ctx)
		if err != nil {
			return err
		}
		saved := ethel.ReadProgress(rtx)
		rtx.Rollback()
		if saved > 0 && saved < targetBlock {
			startBlock = saved + 1
			log.Info("Resuming rebuild from existing state", "progress", saved, "target", targetBlock)
		} else if saved >= targetBlock {
			log.Info("MDBX already at or past target, skipping rebuild", "progress", saved, "target", targetBlock)
			ethel.VerifyRebuildRoot(ctx, db, inputF, targetBlock+1, min(runtime.NumCPU(), 16))
			return nil
		}
	}

	// Rebuild PlainState from changesets (no EVM, no verify during rebuild).
	endBlock := targetBlock + 1 // RebuildStateWith uses exclusive end
	opts := ethel.RebuildOptions{
		StartBlock:   startBlock,
		InputFreezer: inputF,
		ChainConfig:  params.EthereumMainnetChainConfig,
		GethFreezer:  inputF,
	}
	if err := ethel.RebuildStateWith(ctx, db, leavesDir, endBlock, opts); err != nil {
		return fmt.Errorf("rebuild to block %d: %w", targetBlock, err)
	}

	// Write progress so next run can resume — under BOTH marker keys.
	// rebuild-state's auto-resume reads DbInfo/ethel_progress; forward
	// replay reads SyncStageProgress/ethel-last-block. Skipping either
	// one triggered the "block 0 genesis snapshot exceeds uint16 count"
	// crash on d:\N42-eth1456 / d:\N42-eth1177.
	{
		wtx, err := db.BeginRw(ctx)
		if err != nil {
			return err
		}
		if err := ethel.WriteProgress(wtx, targetBlock); err != nil {
			wtx.Rollback()
			return err
		}
		var pbuf [8]byte
		binary.BigEndian.PutUint64(pbuf[:], targetBlock)
		if err := wtx.Put("DbInfo", []byte("ethel_progress"), pbuf[:]); err != nil {
			wtx.Rollback()
			return err
		}
		if err := wtx.Commit(); err != nil {
			return err
		}
	}

	// 4. Verify state root at targetBlock via MPT.
	ethel.VerifyRebuildRoot(ctx, db, inputF, endBlock, min(runtime.NumCPU(), 16))
	return nil
}

// keccak256 returns the legacy-Keccak256 hash of b (32 bytes). Code-import
// uses it to verify codeHash == keccak(decoded_bytecode) before writing.
func keccak256(b []byte) []byte {
	h := sha3.NewLegacyKeccak256()
	h.Write(b)
	return h.Sum(nil)
}

// unwrapRethBytecode decodes reth's stored Bytecodes value into the raw
// EVM bytecode that hashes to key (the codeHash).
//
// Reth stores LegacyAnalyzedBytecode for ordinary contracts; the on-disk
// payload is [4B BE length] [N bytes bytecode + 33B revm padding] [jump
// table bitmap]. Writing the raw stored bytes into N42's Code table
// produces entries whose keccak256(value) != key, which witness-replay
// catches and refuses (correctly — EVM would see EOA-mode and drift).
//
// Strategy mirrors cmd/code-fix: probe candidate slice lengths near the
// length hint at v[0:4], then expand. Returns nil when no slice in v
// hashes to key (caller should skip the entry rather than corrupt the
// target Code table).
func unwrapRethBytecode(v, key []byte) []byte {
	// Fast path: value is already the raw bytecode.
	if bytes.Equal(keccak256(v), key) {
		return v
	}
	if len(v) < 4 {
		return nil
	}
	l32 := int(binary.BigEndian.Uint32(v[:4]))
	// Strategy 1: lengths within 33 bytes of the BE uint32 hint.
	for _, off := range []int{0, -1, 1, -33, -32, -34, 33, -43, 43} {
		n := l32 + off
		if n > 0 && 4+n <= len(v) {
			slice := v[4 : 4+n]
			if bytes.Equal(keccak256(slice), key) {
				return slice
			}
		}
	}
	// Strategy 2: expand search around l32 by ±256.
	for off := 2; off <= 256; off++ {
		for _, sign := range []int{-1, 1} {
			n := l32 + off*sign
			if n > 0 && 4+n <= len(v) {
				slice := v[4 : 4+n]
				if bytes.Equal(keccak256(slice), key) {
					return slice
				}
			}
		}
	}
	// Strategy 3: bounded full sweep at offset 4 for stragglers.
	maxLen := len(v) - 4
	if maxLen > 4096 {
		maxLen = 4096
	}
	for n := 1; n <= maxLen; n++ {
		diff := n - l32
		if diff < 0 {
			diff = -diff
		}
		if diff <= 266 {
			continue // already tried
		}
		slice := v[4 : 4+n]
		if bytes.Equal(keccak256(slice), key) {
			return slice
		}
	}
	// Strategy 4: small prefix offsets when length hint isn't at v[0:4].
	for _, prefix := range []int{1, 2, 3, 5, 8} {
		if prefix >= len(v) {
			continue
		}
		slice := v[prefix:]
		if bytes.Equal(keccak256(slice), key) {
			return slice
		}
	}
	return nil
}

// runCodeImport copies Reth Bytecodes table into one or more ethexec MDBX
// Code tables. Supports comma-separated target paths to populate both
// primary and shadow in one pass.
func runCodeImport(c *cli.Context) error {
	rethPath := c.String("reth-db")
	targets := strings.Split(c.String("target"), ",")

	// Open Reth readonly.
	logger := log2.New()
	rethDB, err := mdbx.NewMDBX(logger).
		Path(rethPath).
		Label(kv.ChainDB).
		MapSize(4 * datasize.TB).
		Readonly().
		WithTableCfg(func(d kv.TableCfg) kv.TableCfg {
			d["Bytecodes"] = kv.TableCfgItem{}
			return d
		}).
		Open(context.Background())
	if err != nil {
		return fmt.Errorf("open reth: %w", err)
	}
	defer rethDB.Close()

	rtx, err := rethDB.BeginRo(context.Background())
	if err != nil {
		return err
	}
	defer rtx.Rollback()

	// Count first.
	cursor, err := rtx.Cursor("Bytecodes")
	if err != nil {
		return err
	}
	var total uint64
	for k, _, e := cursor.First(); k != nil && e == nil; k, _, e = cursor.Next() {
		total++
	}
	cursor.Close()
	log.Info("Reth Bytecodes counted", "entries", total)

	// Open all target MDBX databases.
	var dbs []kv.RwDB
	for _, p := range targets {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if err := os.MkdirAll(p, 0755); err != nil {
			return err
		}
		d, err := mdbx.NewMDBX(logger).
			Path(p).
			Label(kv.ChainDB).
			PageSize(4096).
			MapSize(64 * datasize.GB).
			GrowthStep(2 * datasize.GB).
			DirtySpace(uint64(512 * datasize.MB)).
			DBVerbosity(kv.DBVerbosityLvl(2)).
			Open(context.Background())
		if err != nil {
			return fmt.Errorf("open target %s: %w", p, err)
		}
		dbs = append(dbs, d)
		defer d.Close()
	}

	// Begin write txs on all targets.
	var wtxs []kv.RwTx
	for _, d := range dbs {
		wt, err := d.BeginRw(context.Background())
		if err != nil {
			for _, prev := range wtxs {
				prev.Rollback()
			}
			return err
		}
		wtxs = append(wtxs, wt)
	}

	// Stream copy: Reth Bytecodes → all target Code tables.
	cursor, err = rtx.Cursor("Bytecodes")
	if err != nil {
		for _, wt := range wtxs {
			wt.Rollback()
		}
		return err
	}

	var n, nUnwrapped, nSkipped uint64
	var totalBytes uint64
	var lastKey []byte
	for k, v, e := cursor.First(); k != nil && e == nil; k, v, e = cursor.Next() {
		// Reth wraps EVM bytecode in LegacyAnalyzedBytecode (4B length +
		// bytecode + padding + jump table); writing the raw value would
		// produce entries whose keccak(value) != key. Decode first and
		// verify; skip rather than corrupt the target on undecodable
		// entries (rare — typically EIP-7702 delegations or future formats).
		bc := unwrapRethBytecode(v, k)
		if bc == nil {
			nSkipped++
			if nSkipped <= 10 {
				log.Warn("code-import: undecodable reth bytecode, skipping",
					"key", fmt.Sprintf("%x", k), "v_len", len(v))
			}
			lastKey = append(lastKey[:0], k...)
			n++
			continue
		}
		if len(bc) != len(v) {
			nUnwrapped++
		}
		for _, wt := range wtxs {
			if err := wt.Put("Code", k, bc); err != nil {
				cursor.Close()
				for _, w := range wtxs {
					w.Rollback()
				}
				return fmt.Errorf("put Code: %w", err)
			}
		}
		lastKey = append(lastKey[:0], k...)
		n++
		totalBytes += uint64(len(k) + len(bc))
		if n%100_000 == 0 {
			log.Info("  importing", "progress", n, "total", total,
				"unwrapped", nUnwrapped, "skipped", nSkipped,
				"dataMB", totalBytes>>20)
		}
		// Commit every 500K to avoid oversized txs.
		if n%500_000 == 0 {
			cursor.Close()
			for _, wt := range wtxs {
				if err := wt.Commit(); err != nil {
					return fmt.Errorf("commit at %d: %w", n, err)
				}
			}
			wtxs = wtxs[:0]
			for _, d := range dbs {
				wt, err := d.BeginRw(context.Background())
				if err != nil {
					return err
				}
				wtxs = append(wtxs, wt)
			}
			// Reopen cursor and seek past last processed key.
			cursor, err = rtx.Cursor("Bytecodes")
			if err != nil {
				for _, wt := range wtxs {
					wt.Rollback()
				}
				return err
			}
			k, v, e = cursor.Seek(lastKey)
			if k != nil && e == nil && bytes.Equal(k, lastKey) {
				k, v, e = cursor.Next() // skip the one we already wrote
			}
			if k == nil {
				break
			}
			continue // re-enter loop with this k,v
		}
	}
	cursor.Close()

	// Final commit.
	for i, wt := range wtxs {
		if err := wt.Commit(); err != nil {
			return fmt.Errorf("final commit target %d: %w", i, err)
		}
	}

	log.Info("Code import complete",
		"entries", n,
		"unwrapped", nUnwrapped,
		"skipped", nSkipped,
		"dataMB", totalBytes>>20,
		"targets", len(dbs))
	return nil
}

// runExecCompare: EVM execution on primary MDBX + shadow CS rebuild on
// secondary MDBX. At each compare interval, applies changesets to shadow
// and does byte-exact comparison of Account/Storage tables.
// runExecCompare: offline tool — no EVM execution.
// Reads changesets from primary's output freezer, applies to shadow,
// then compares Account/Storage tables. Run AFTER normal ethexec.
//
// Usage:
//   1. ethexec --ancient ... --datadir D:/N42-ethcs1 --verify 1000000  (normal EVM run)
//   2. ethexec exec-compare --primary D:/N42-ethcs1 --shadow D:/N42-ethcs01 --from 6000000 --to 7000000
func runExecCompare(c *cli.Context) error {
	primaryDir := c.String("primary")
	shadowDir := c.String("shadow")
	fromBlock := c.Uint64("from")
	toBlock := c.Uint64("to")

	if primaryDir == "" || shadowDir == "" || toBlock == 0 {
		return fmt.Errorf("--primary, --shadow, --to are required")
	}

	log.Info("exec-compare (offline)", "primary", primaryDir,
		"shadow", shadowDir, "from", fromBlock, "to", toBlock)

	ctx, cancel := withShutdown()
	defer cancel()

	// Step 1: Open shadow writable, apply changesets from primary's freezer.
	freezerPath := filepath.Join(primaryDir, "chain", "freezer")
	log.Info("Applying changesets to shadow", "freezer", freezerPath, "from", fromBlock, "to", toBlock)
	{
		sdb, err := mdbx.NewMDBX(log2.New()).
			Path(shadowDir).Label(kv.ChainDB).
			PageSize(4096).MapSize(2 * datasize.TB).
			GrowthStep(2 * datasize.GB).
			DirtySpace(uint64(256 * datasize.MB)).
			DBVerbosity(kv.DBVerbosityLvl(2)).
			Open(context.Background())
		if err != nil {
			return fmt.Errorf("open shadow: %w", err)
		}
		if err := ethel.ApplyChangesetsToMDBX(ctx, sdb, freezerPath, fromBlock, toBlock); err != nil {
			sdb.Close()
			return fmt.Errorf("apply cs: %w", err)
		}
		sdb.Close()
		log.Info("Changesets applied, shadow closed")
	}

	// Step 2: Open both readonly, compare.
	log.Info("Comparing tables")
	pdb, err := mdbx.NewMDBX(log2.New()).
		Path(primaryDir).Label(kv.ChainDB).
		Readonly().Accede().
		DBVerbosity(kv.DBVerbosityLvl(2)).
		Open(context.Background())
	if err != nil {
		return fmt.Errorf("open primary RO: %w", err)
	}
	defer pdb.Close()

	sdb, err := mdbx.NewMDBX(log2.New()).
		Path(shadowDir).Label(kv.ChainDB).
		Readonly().Accede().
		DBVerbosity(kv.DBVerbosityLvl(2)).
		Open(context.Background())
	if err != nil {
		return fmt.Errorf("open shadow RO: %w", err)
	}
	defer sdb.Close()

	ptx, err := pdb.BeginRo(ctx)
	if err != nil {
		return err
	}
	defer ptx.Rollback()

	stx, err := sdb.BeginRo(ctx)
	if err != nil {
		return err
	}
	defer stx.Rollback()

	results, err := ethel.CompareMDBXTables(ptx, stx, 20)
	if err != nil {
		return fmt.Errorf("compare: %w", err)
	}
	for _, r := range results {
		if !r.OK {
			return fmt.Errorf("MISMATCH: %s first=%s mismatches=%d onlyPrimary=%d onlyShadow=%d",
				r.Table, r.FirstDiff, r.Mismatches, r.OnlyInA, r.OnlyInB)
		}
	}
	log.Info("ALL TABLES MATCH", "block", toBlock-1)
	return nil
}

// cloneTables copies Account, Storage and Code tables from src to dst
// with batched commits to stay within MDBX dirty-space limits.
func cloneTables(src kv.RwDB, dst kv.RwDB, progressBlock uint64) error {
	srcTx, err := src.BeginRo(context.Background())
	if err != nil {
		return err
	}
	defer srcTx.Rollback()

	const batchSize = 2_000_000

	for _, table := range []string{"Account", "Storage", "Code"} {
		log.Info("Cloning table (this may take a while for Storage)...", "table", table)
		t0 := time.Now()

		dstTx, err := dst.BeginRw(context.Background())
		if err != nil {
			return err
		}
		cursor, err := srcTx.Cursor(table)
		if err != nil {
			dstTx.Rollback()
			return err
		}

		var count uint64
		var lastKey []byte
		for k, v, cerr := cursor.First(); k != nil && cerr == nil; k, v, cerr = cursor.Next() {
			if err := dstTx.Put(table, k, v); err != nil {
				cursor.Close()
				dstTx.Rollback()
				return fmt.Errorf("put %s: %w", table, err)
			}
			lastKey = append(lastKey[:0], k...)
			count++
			if count%2_000_000 == 0 {
				log.Info("  cloning", "table", table, "entries", count,
					"elapsed", time.Since(t0).Truncate(time.Second))
			}
			if count%batchSize == 0 {
				cursor.Close()
				if err := dstTx.Commit(); err != nil {
					return fmt.Errorf("commit %s at %d: %w", table, count, err)
				}
				dstTx, err = dst.BeginRw(context.Background())
				if err != nil {
					return err
				}
				cursor, err = srcTx.Cursor(table)
				if err != nil {
					dstTx.Rollback()
					return err
				}
				k, v, cerr = cursor.Seek(lastKey)
				if k != nil && cerr == nil && bytes.Equal(k, lastKey) {
					k, v, cerr = cursor.Next()
				}
				if k == nil {
					break
				}
				// Re-enter the loop body for this new k,v.
				if err := dstTx.Put(table, k, v); err != nil {
					cursor.Close()
					dstTx.Rollback()
					return err
				}
				lastKey = append(lastKey[:0], k...)
				count++
			}
		}
		cursor.Close()

		if err := dstTx.Commit(); err != nil {
			return fmt.Errorf("final commit %s: %w", table, err)
		}
		log.Info("  table cloned", "table", table, "entries", count,
			"elapsed", time.Since(t0).Truncate(time.Second))
	}

	// Write progress marker.
	wt, err := dst.BeginRw(context.Background())
	if err != nil {
		return err
	}
	ethel.WriteProgress(wt, progressBlock)
	return wt.Commit()
}

// ethelBodyTxHashes decodes a geth-format stored body into its transaction
// hashes. Supplied to the txindex builder by the caller so internal/txlookup
// does not have to import internal/ethel (which would close an import cycle
// with the root internal package's live index).
func ethelBodyTxHashes(bodyData []byte) ([]types.Hash, error) {
	body, err := ethel.DecodeGethBody(bodyData)
	if err != nil {
		return nil, err
	}
	out := make([]types.Hash, len(body.Transactions))
	for i, tx := range body.Transactions {
		out[i] = tx.Hash()
	}
	return out, nil
}

// refuseProfile1 is the AM41 offline-rollback guard; it runs before any write.
func refuseProfile1(dir, tool string) error {
	return offlineguard.RefuseOnProfile1(dir, tool)
}
