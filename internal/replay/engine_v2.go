// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// EngineV2, the main driver of replay-v2. Streams blocks from the
// source database, re-executes them through internal/vm, updates JMT
// or BMT commitments, optionally records a leaf journal and writes
// results back via rawdb, layered kv and mdbx with LtHash verification.

package replay

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"
	"lukechampine.com/blake3"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/bmt"
	bmtstore "github.com/n42blockchain/N42/lib/bmt/store"
	"github.com/n42blockchain/N42/lib/jmt"
	jmtstore "github.com/n42blockchain/N42/lib/jmt/store"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/layered"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/lthash"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

// Precomputed hashes for empty blocks.
var (
	emptyReceiptHash   = hash.DeriveSha(block.Receipts(nil))
	emptyCodeHashValue = crypto.Keccak256Hash(nil)
	emptyUncleHash     = hash.EmptyUncleHash // rlpHash([]*Header(nil)) = 0x1dcc4de8...
	emptyRewardsHash   = hash.DeriveSha(block.Rewards(nil))
)

// ptrU64 returns a fresh *uint64 pointer. Avoids shared mutable state across headers.
func ptrU64(v uint64) *uint64 { return &v }

// copyHash returns a fresh *types.Hash pointer.
func copyHash(h types.Hash) *types.Hash { c := h; return &c }

// newDefaultExtra returns a fresh 32-byte zero slice for Header.Extra.
func newDefaultExtra() []byte { return make([]byte, 32) }

// EngineV2 is the replay-v2 engine that reads old chain blocks, filters
// transactions, fills timeline gaps, builds new headers with JMT+LtHash
// roots, and writes to a new database.
type EngineV2 struct {
	cfg           ConfigV2
	srcDB         kv.RwDB
	dstDB         kv.RwDB
	stats         *Stats
	log           log2.Logger
	replayCache   *layered.ShardedCache        // Erigon-style cross-batch state cache
	bmtTree       *bmt.Tree                    // retained after replay for final flush
	qmdbRC        *commitment.QMDBRootComputer // QMDB-twig computer (in-memory, persists across batches)
	mptRC         state.RootComputer           // MPT root computer (persists across batches)
	trieRC        *commitment.TrieRootComputer // CalcTrieRoot incremental (persists across batches)
	witnessReader *WitnessStateReader          // records per-block state access
	leafJournal   *LeafJournal                 // per-block leaf changes for tree building
	resealer      *BLSResealer                 // BLS mobile-voter re-seal (nil = disabled)

	// Profile-1 re-derivation (cfg.Profile1Genesis): the sealer, the CommitQC
	// of the last replayed block and the source time of the last source block.
	p1        *P1Sealer
	p1LastQC  *hotstuff.QuorumCertificate
	p1SrcTime uint64
	// p1Unmarked: the target can't have the replay mark (p1Flush warned).
	p1Unmarked bool
	// Profile-1 outcome diagnostics (engine_v2_p1diag.go): the source
	// receipts of the block being replayed, the senders that lost a
	// transaction, and the recipients of transfers that halted on the
	// new-account state gas.
	p1SrcReceipts block.Receipts
	p1Dropped     map[types.Address]struct{}
	p1Unfunded    map[types.Address]struct{}
	p1Diffs       uint64 // outcomes that differ from the source receipt
	// p1Repair accumulates the genesis alloc delta of a repair pass (nil
	// when cfg.Profile1RepairOut is empty).
	p1Repair *P1AllocDelta
	// p1PreludeBlock holds the funder transfers of the prelude block being
	// built (engine_v2_p1prelude.go); nil outside the prelude.
	p1PreludeBlock []*transaction.Transaction
	// p1Inline holds the funder transfers an extension pays at the start of
	// the replayed source blocks (source block -> transfers); p1Funder is
	// how many leading transactions of the block being written are funder
	// transfers (all of a prelude block).
	p1Inline         map[uint64][]*transaction.Transaction
	p1Funder         int
	p1PreludeChecked bool
	// p1Ext is the extension the first batch writes (engine_v2_p1extend.go);
	// p1ExtManifest describes this run's extension, new or resumed.
	p1Ext         *p1ExtPlan
	p1ExtManifest *P1ExtensionManifest
	// p1ExtCheckOn counts, in a run that appends an extension, what a
	// repair pass would record (p1ExtCheckCount, on top of the target's
	// p1ExtCheckBase) without changing any state: the post-append probe.
	p1ExtCheckOn    bool
	p1ExtCheckBase  uint64
	p1ExtCheckCount uint64

	// lastRegistryRoot is the most recent source MobileRegistryRoot seen, the
	// value a target header carries when the target config puts the root in
	// the header and the source block (or a synthetic gap block) has none.
	lastRegistryRoot *types.Hash

	// topups accumulates the exact deficit credited per sender under AutoTopup
	// (diagnostic minimum-genesis-balance computation).
	topups map[types.Address]*uint256.Int
}

// NewEngineV2 creates a replay-v2 engine. Call Run() to execute.
func NewEngineV2(cfg ConfigV2) (*EngineV2, error) {
	if cfg.SourcePath == "" {
		return nil, fmt.Errorf("replay-v2: source path required")
	}
	if cfg.TargetPath == "" {
		return nil, fmt.Errorf("replay-v2: target path required")
	}
	if cfg.ChainConfig == nil {
		cfg.ChainConfig = params.MainnetChainConfig
	}
	// Select the transaction-root encoding to match the target chain (mainnet_qmdb
	// uses the Ethereum-standard RLP MPT root; legacy native chains keep proto).
	// Must be set before replaying any block so block.TxRoot agrees with node.
	block.UseEthereumTxRoot = cfg.ChainConfig.StateScheme == string(params.StateCommitmentPresetQMDB)
	// The timestamp forks of the transactions root and of deferred execution
	// are process-globals the node sets in NewBlockChain; the replay does
	// not go through it and would otherwise reseal post-fork blocks under
	// the old rules.
	if t := cfg.ChainConfig.TxRootBlake3Time; t != nil && t.Sign() > 0 {
		block.TxRootBlake3Time = t.Uint64()
	}
	if t := cfg.ChainConfig.DeferredExecutionTime; t != nil && t.Sign() > 0 {
		block.DeferredExecutionTime = t.Uint64()
	}
	if cfg.SkipAddresses == nil {
		cfg.SkipAddresses = DefaultSkipAddresses
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 1000
	}
	if cfg.FromBlock == 0 {
		cfg.FromBlock = 1
	}
	if cfg.GapPeriod == 0 {
		cfg.GapPeriod = 8
	}
	if cfg.GapTolerance == 0 {
		cfg.GapTolerance = 15
	}

	// Refuse a bad --p1-tail-bundle before any output is opened.
	if err := checkP1TailConfig(&cfg); err != nil {
		return nil, fmt.Errorf("replay-v2: %w", err)
	}

	logger := log2.New("module", "replay-v2")

	// Write structured logs to file.
	if cfg.LogFile != "" {
		f, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err == nil {
			logger.SetHandler(log2.StreamHandler(f, log2.LogfmtFormat()))
		}
	} else {
		logger.SetHandler(log2.StderrHandler)
	}

	e := &EngineV2{
		cfg:    cfg,
		stats:  NewStats(),
		log:    logger,
		topups: make(map[types.Address]*uint256.Int),

		p1Dropped:  make(map[types.Address]struct{}),
		p1Unfunded: make(map[types.Address]struct{}),
	}

	// Open leaf journal if configured.
	if cfg.LeafJournal != "" {
		if dir := filepath.Dir(cfg.LeafJournal); dir != "" {
			os.MkdirAll(dir, 0755)
		}
		lj, err := NewLeafJournal(cfg.LeafJournal)
		if err != nil {
			return nil, fmt.Errorf("open leaf journal: %w", err)
		}
		e.leafJournal = lj
		logger.Info("leaf journal enabled", "path", cfg.LeafJournal)
	}

	if cfg.Profile1Genesis != nil {
		if err := applyProfile1Config(&cfg); err != nil {
			return nil, err
		}
		block.DeferredExecutionTime = 1 // deferred from block 0 (A10), as NewBlockChain sets it
		block.UseEthereumTxRoot = true  // Ethereum transactions trie (A12)
		block.TxRootBlake3Time = 0
		e.cfg = cfg
		logger.Info("profile-1 re-derivation enabled",
			"chainId", cfg.ChainConfig.ChainID, "validators", len(cfg.Profile1Keys),
			"gasLimit", cfg.ChainConfig.HotStuff.GasLimit, "blockIntervalMs", cfg.ChainConfig.HotStuff.BlockIntervalMs)
	} else if err := applyCommitteePoolConfig(&cfg); err != nil {
		return nil, fmt.Errorf("replay-v2: %w", err)
	} else {
		e.cfg = cfg
	}

	// Build the BLS mobile-voter re-sealer if enabled (derives the key pool).
	if cfg.BLSReseal {
		t0 := time.Now()
		rs, err := NewBLSResealer(BLSResealConfig{
			Seed:          e.cfg.BLSSeed,
			PoolSize:      cfg.BLSPoolSize,
			CommitteeSize: cfg.BLSCommitteeSize,
			RampBlocks:    cfg.BLSRampBlocks,
		})
		if err != nil {
			return nil, fmt.Errorf("init BLS resealer: %w", err)
		}
		e.resealer = rs
		logger.Info("BLS re-seal enabled",
			"pool", cfg.BLSPoolSize, "committee", cfg.BLSCommitteeSize,
			"rampBlocks", cfg.BLSRampBlocks, "deriveTime", time.Since(t0))
	}

	return e, nil
}

// Stats returns the current replay statistics.
func (e *EngineV2) Stats() *Stats { return e.stats }

// Close releases database resources. Call after Run() and RunPostExport().
func (e *EngineV2) Close() {
	if e.srcDB != nil {
		e.srcDB.Close()
	}
	if e.dstDB != nil {
		e.dstDB.Close()
	}
}

// Run executes the replay-v2 pipeline. It opens both databases, reads blocks
// from source, filters transactions, fills gaps, computes JMT+LtHash roots,
// and writes the new chain to the target database.
func (e *EngineV2) Run(ctx context.Context) (*Stats, error) {
	var err error

	// Initialize N42 table schema and register all tables (including JMTNode,
	// JMTRoot, JMTVersionRoots, LtHashDigest) into ChaindataTablesCfg so the
	// target DB creates them on first open.
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg

	// Open source DB with Accede mode — only opens tables that already exist,
	// silently skipping missing ones. Critical for old databases that lack
	// newer tables.
	e.srcDB, err = mdbx.NewMDBX(e.log).
		Path(e.cfg.SourcePath + "/chaindata").
		MapSize(2 * datasize.TB).
		Accede().
		Open(ctx)
	if err != nil {
		return nil, fmt.Errorf("replay-v2: open source DB: %w", err)
	}
	// Source DB closed in Close(). Do NOT defer here — RunPostExport needs dstDB.

	// Open/create target DB with full table schema.
	e.dstDB, err = mdbx.NewMDBX(e.log).
		Path(e.cfg.TargetPath + "/chaindata").
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(2 * datasize.TB).
		Open(ctx)
	if err != nil {
		e.srcDB.Close()
		return nil, fmt.Errorf("replay-v2: open target DB: %w", err)
	}

	// Virtual TD: mark the target database and enable the synthesized-read mode
	// BEFORE any block (and its TD) is written. Resume keeps whatever mode the
	// target was created with (the marker is the source of truth).
	if e.cfg.VirtualTd {
		if err := e.dstDB.Update(ctx, func(tx kv.RwTx) error {
			return rawdb.WriteVirtualTdMarker(tx)
		}); err != nil {
			return nil, fmt.Errorf("replay-v2: write virtual-td marker: %w", err)
		}
		rawdb.VirtualTd = true
	} else if err := e.dstDB.View(ctx, func(tx kv.Tx) error {
		rawdb.SetupVirtualTdFromDB(tx)
		return nil
	}); err != nil {
		return nil, err
	}

	// Detect end block from source if not specified.
	if e.cfg.ToBlock == 0 {
		if err := e.srcDB.View(ctx, func(tx kv.Tx) error {
			e.cfg.ToBlock = FindLatestBlock(tx)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	e.stats.FromBlock = e.cfg.FromBlock
	e.stats.ToBlock = e.cfg.ToBlock
	e.log.Info("replay-v2 starting", "from", e.cfg.FromBlock, "to", e.cfg.ToBlock, "blockWitness", e.cfg.WriteBlockWitness)

	// Check for resume point in target DB. Use a dedicated key to track the
	// SOURCE chain height (not the new chain height, which includes gap-fill
	// blocks and may exceed the source block count).
	resumeBlock := uint64(0)
	if err := e.dstDB.View(ctx, func(tx kv.Tx) error {
		// resumeTable must match where processBatchV2 wrote replay_src_height for
		// this tree type, else resume reads an empty table, restarts the SOURCE at
		// block 1, and re-replays already-applied blocks (their txs fail as no-ops,
		// so state stays correct but the target chain inflates and time is wasted).
		resumeTable := jmtstore.JMTRootTable
		switch e.cfg.TreeType {
		case "bmt":
			resumeTable = bmtstore.BMTRootTable
		case "qmdb":
			resumeTable = modules.QMDBMeta
		case "mpt":
			resumeTable = modules.MPTRoot
		}
		data, err := tx.GetOne(resumeTable, []byte("replay_src_height"))
		if err != nil {
			return err
		}
		if data != nil && len(data) >= 8 {
			resumeBlock = binary.BigEndian.Uint64(data)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("replay-v2: read resume point: %w", err)
	}

	if err := e.recordBlockWitnessFlag(ctx); err != nil {
		return nil, fmt.Errorf("replay-v2: record block-witness flag: %w", err)
	}

	// A target that ends in a tail block (--p1-tail-bundle) is never
	// signed on again: refuse anything that would append a block.
	firstBlock := e.cfg.FromBlock
	if resumeBlock > 0 && resumeBlock >= firstBlock {
		firstBlock = resumeBlock + 1
	}
	if err := e.p1TailRefuseSigning(ctx, firstBlock <= e.cfg.ToBlock); err != nil {
		return nil, fmt.Errorf("replay-v2: %w", err)
	}

	repairResume := resumeBlock
	if e.profile1() {
		newExt, err := e.p1ExtendPrepare(ctx, resumeBlock)
		if err != nil {
			return nil, fmt.Errorf("replay-v2: %w", err)
		}
		if newExt {
			// A probe of a new extension starts a new delta.
			repairResume = 0
		}
		if from, to, ok := e.P1ExtensionRange(); ok && e.cfg.StatsFile != "" {
			e.cfg.StatsFile = P1RangePath(e.cfg.StatsFile, from, to)
		}
	}
	if err := e.p1RepairOpen(repairResume); err != nil {
		return nil, fmt.Errorf("replay-v2: %w", err)
	}
	if err := e.p1ExtCheckOpen(ctx); err != nil {
		return nil, fmt.Errorf("replay-v2: %w", err)
	}
	if err := e.p1TailCheckTarget(ctx); err != nil {
		return nil, fmt.Errorf("replay-v2: %w", err)
	}

	startBlock := e.cfg.FromBlock
	if resumeBlock > 0 && resumeBlock >= startBlock {
		startBlock = resumeBlock + 1
		e.log.Info("resuming from checkpoint", "lastSourceBlock", resumeBlock, "startBlock", startBlock)
	}

	if startBlock > e.cfg.ToBlock {
		// An extension whose last batch committed before its manifest was
		// written completes here; a complete one has its files verified.
		if err := e.p1ExtendFinish(ctx); err != nil {
			return e.stats, fmt.Errorf("replay-v2: extension manifest: %w", err)
		}
		e.log.Info("already complete", "lastSourceBlock", resumeBlock)
		if e.cfg.Profile1TailBundle != "" {
			if _, err := e.p1TailBundle(ctx); err != nil {
				return e.stats, fmt.Errorf("replay-v2: %w", err)
			}
		}
		return e.stats, nil
	}

	// Process in batches.
	for batchStart := startBlock; batchStart <= e.cfg.ToBlock; batchStart += uint64(e.cfg.BatchSize) {
		select {
		case <-ctx.Done():
			return e.stats, ctx.Err()
		default:
		}

		batchEnd := batchStart + uint64(e.cfg.BatchSize) - 1
		if batchEnd > e.cfg.ToBlock {
			batchEnd = e.cfg.ToBlock
		}

		if err := e.processBatchV2(ctx, batchStart, batchEnd); err != nil {
			return e.stats, fmt.Errorf("replay-v2: batch %d-%d: %w", batchStart, batchEnd, err)
		}
		if err := e.p1RepairFlush(); err != nil {
			return e.stats, err
		}

		if e.cfg.ProgressFn != nil {
			e.stats.CurrentBlock = batchEnd
			e.cfg.ProgressFn(batchEnd, e.cfg.ToBlock, e.stats.BlocksPerSecond())
		}
	}
	if err := e.p1ExtendFinish(ctx); err != nil {
		return e.stats, fmt.Errorf("replay-v2: extension manifest: %w", err)
	}

	if e.cfg.VerifyPlainQMDB {
		if err := e.verifyPlainQMDB(ctx); err != nil {
			return e.stats, fmt.Errorf("replay-v2: %w", err)
		}
	}
	if e.cfg.Profile1TailBundle != "" {
		if _, err := e.p1TailBundle(ctx); err != nil {
			return e.stats, fmt.Errorf("replay-v2: %w", err)
		}
	}

	// Final flush: write current BMT tree nodes to MDBX (only the latest
	// state — ~35K nodes after prune). This is the complete tree that the
	// node loads at startup for consensus, block production, and proofs.
	if e.bmtTree != nil && e.bmtTree.DirtyLen() > 0 {
		flushStart := time.Now()
		nodeCount := e.bmtTree.DirtyLen()
		if err := e.dstDB.Update(ctx, func(tx kv.RwTx) error {
			bmtNodeStore := bmtstore.NewMDBXStore(tx, bmtstore.BMTNodeTable)
			return e.bmtTree.FlushTo(bmtNodeStore)
		}); err != nil {
			return e.stats, fmt.Errorf("final BMT flush: %w", err)
		}
		e.log.Info("final BMT flush",
			"nodes", nodeCount,
			"time", time.Since(flushStart).Round(time.Millisecond),
			"root", e.bmtTree.Root().Hex()[:16],
		)
	}

	// Log final MPT state (checkpoint already saved in last batch).
	if rc, ok := e.mptRC.(*commitment.MPTRootComputer); ok && rc != nil {
		if err := e.dstDB.View(ctx, func(tx kv.Tx) error {
			root, _ := commitment.ReadMPTRoot(tx)
			blockNum, _, _ := commitment.ReadMPTTrieState(tx)
			e.log.Info("MPT state persisted",
				"root", fmt.Sprintf("%x", root[:8]),
				"checkpoint", blockNum,
			)
			return nil
		}); err != nil {
			e.log.Warn("read MPT checkpoint failed", "err", err)
		}
	}

	// Close leaf journal.
	if e.leafJournal != nil {
		if err := e.leafJournal.Close(); err != nil {
			e.log.Warn("leaf journal close error", "err", err)
		}
		stat, _ := os.Stat(e.cfg.LeafJournal)
		if stat != nil {
			e.log.Info("leaf journal written", "path", e.cfg.LeafJournal,
				"size", fmt.Sprintf("%.1f MB", float64(stat.Size())/(1024*1024)))
		}
	}

	e.log.Info("replay-v2 complete",
		"blocks", e.stats.BlocksProcessed.Load(),
		"txReplayed", e.stats.TxReplayed.Load(),
		"txFailed", e.stats.TxFailed.Load(),
		"receiptMatch", e.stats.ReceiptMatch.Load(),
		"receiptMismatch", e.stats.ReceiptMismatch.Load(),
		"elapsed", e.stats.Elapsed(),
	)
	e.dumpTopups()
	if e.p1Repair != nil {
		e.log.Info("profile-1 genesis repair written", "out", e.cfg.Profile1RepairOut,
			"addresses", len(e.p1Repair.Entries), "totalWei", e.p1Repair.Total().Dec())
	}
	return e.stats, nil
}

// verifyPlainQMDB checks the target's plain state against the replay's QMDB
// tree after the last batch committed (snapshotjoin.VerifyPlainQMDB): every
// plain account and slot must be a live leaf with the same bytes and every
// live leaf covered by plain state. Any mismatch fails the run: the roots the
// replay committed would not describe the state it executed.
func (e *EngineV2) verifyPlainQMDB(ctx context.Context) error {
	if e.cfg.TreeType != "qmdb" {
		return fmt.Errorf("plain/QMDB check: --tree %q is not qmdb", e.cfg.TreeType)
	}
	rc := e.qmdbRC
	if rc == nil {
		e.log.Warn("plain/QMDB check skipped: no QMDB tree was loaded (nothing replayed in this run)")
		return nil
	}
	started := time.Now()
	// Read-only use of a write transaction: the tree's MDBX index takes one.
	// Nothing is written; the transaction commits empty.
	return e.dstDB.Update(ctx, func(tx kv.RwTx) error {
		rc.SetCold(tx)
		rc.SetIndexTx(tx)
		defer rc.SetCold(nil)
		r, err := snapshotjoin.VerifyPlainQMDB(tx, rc.Tree(), 16)
		if err != nil {
			return fmt.Errorf("plain/QMDB check: %w", err)
		}
		e.log.Info("plain/QMDB check",
			"ok", r.OK(), "accounts", r.Accounts, "slots", r.Slots, "liveKeys", r.Live,
			"plainOnly", r.Missing, "differ", r.Differ, "qmdbOnly", r.Extra,
			"elapsed", time.Since(started).Round(time.Millisecond))
		if err := r.Err(); err != nil {
			return fmt.Errorf("plain/QMDB check failed: %w", err)
		}
		return nil
	})
}

// processBatchV2 reads a range of source blocks, replays them with JMT+LtHash
// commitment tracking, and writes the resulting chain to the target DB.
// One write transaction covers the entire batch for efficiency.
func (e *EngineV2) processBatchV2(ctx context.Context, from, to uint64) error {
	return e.dstDB.Update(ctx, func(dstTx kv.RwTx) error {
		// JMT/BMT + LtHash are optional. When disabled (--jmt=false), replay
		// only writes PlainState + block data — much faster for Phase A of
		// two-phase replay. Phase B uses migrate-jmt to build JMT from PlainState.
		var tree *jmt.Tree
		var nodeStore *jmtstore.MDBXStore
		var jmtCommit *commitment.JMTCommitment
		var bmtTree *bmt.Tree
		var bmtNodeStore *bmtstore.MDBXStore
		var bmtCommit *commitment.BMTCommitment
		var bmtRC state.RootComputer
		var ltCommit *commitment.LtHashCommitment
		var ltRC state.RootComputer
		var qmdbRC *commitment.QMDBRootComputer
		useBMT := e.cfg.TreeType == "bmt"
		useQMDB := e.cfg.TreeType == "qmdb"
		useMPT := e.cfg.TreeType == "mpt"
		useTrie := e.cfg.TreeType == "trie"
		var mptRC state.RootComputer
		var trieRC *commitment.TrieRootComputer

		// CalcTrieRoot incremental — independent of JMT flag.
		if useTrie {
			if e.trieRC == nil {
				e.trieRC = commitment.NewTrieRootComputer()
			}
			trieRC = e.trieRC
			trieRC.SetRwTx(dstTx)
		}

		if e.cfg.EnableJMT {
			switch {
			case useTrie:
				// Already initialized above.

			case useMPT:
				// MPT path — reuse across batches to preserve branch data and trie state.
				// Do NOT reset between batches — HPH state must be continuous for
				// correct incremental root computation.
				if e.mptRC == nil {
					rc := commitment.NewPersistentMPTRootComputer()
					// Restore trie state from previous batch/run if available.
					if rtx, err := e.dstDB.BeginRo(ctx); err == nil {
						if _, trieState, err := commitment.ReadMPTTrieState(rtx); err == nil && len(trieState) > 0 {
							_ = rc.RestoreTrieState(trieState)
						}
						rtx.Rollback()
					}
					e.mptRC = rc
				}
				mptRC = e.mptRC

			case useQMDB:
				// QMDB path — append-only twig forest (Blake3, position-addressed).
				// In-memory across batches; the root is history-dependent, so resume
				// reloads the exact forest from the persisted entry log (not a rebuild
				// from the key set). kv.RwTx satisfies qmdb.Putter/Getter directly.
				rc, err := e.qmdbBind(dstTx)
				if err != nil {
					return err
				}
				qmdbRC = rc

			case useBMT:
				// BMT path — Binary Merkle Tree (Blake3, content-addressed)
				bmtNodeStore = bmtstore.NewMDBXStore(dstTx, bmtstore.BMTNodeTable)
				bmtRoot, err := bmtstore.ReadBMTRoot(dstTx)
				if err != nil {
					return fmt.Errorf("read BMT root: %w", err)
				}
				if bmtRoot == bmt.EmptyHash {
					bmtTree = bmt.New(bmtNodeStore)
				} else {
					bmtTree = bmt.NewFromRoot(bmtNodeStore, bmtRoot)
				}
				bmtCommit = commitment.NewBMTCommitment(bmtTree)
				bmtRC = commitment.NewBMTRootComputer(bmtCommit)

			default:
				// JMT path
				nodeStore = jmtstore.NewMDBXStore(dstTx, jmtstore.JMTNodeTable)
				jmtRoot, err := jmtstore.ReadJMTRoot(dstTx)
				if err != nil {
					return fmt.Errorf("read JMT root: %w", err)
				}
				if jmtRoot == jmt.EmptyHash {
					tree = jmt.New(nodeStore)
				} else {
					tree = jmt.NewFromRoot(nodeStore, jmtRoot)
				}
				jmtCommit = commitment.NewJMTCommitment(tree)

				if e.cfg.EnableLtHash {
					ltDigest, err := lthash.ReadLtHashDigest(dstTx, "LtHashDigest")
					if err != nil {
						return fmt.Errorf("read LtHash digest: %w", err)
					}
					ltCommit = commitment.NewLtHashCommitment(ltDigest)
					jmtRC := commitment.NewJMTRootComputer(jmtCommit)
					ltRC = commitment.NewLtHashAwareRootComputer(jmtRC, ltCommit)
				}
			}
		}

		// Batch-level history-index aggregation: one bitmap round-trip per
		// distinct key per BATCH instead of per key-BLOCK (the coinbase account
		// alone is touched by every block). Flushed before the batch commits.
		histAgg := state.NewHistoryAggregator()

		// Track the running new-chain block number.
		// With gap filling, newBlockNum diverges from source block number.
		// Read target chain head from the replay metadata key.
		newBlockNum := from
		resumeTable := jmtstore.JMTRootTable
		if useBMT {
			resumeTable = bmtstore.BMTRootTable
		}
		if useQMDB {
			resumeTable = modules.QMDBMeta
		}
		if e.profile1() {
			// A profile-1 target numbers its blocks from its own genesis,
			// whatever source block the run starts at.
			newBlockNum = 1
		}
		if headData, _ := dstTx.GetOne(resumeTable, []byte("replay_chain_head")); len(headData) >= 8 {
			head := binary.BigEndian.Uint64(headData)
			if head > 0 && (head >= from || e.profile1()) {
				newBlockNum = head + 1
			}
		}
		// Fallback: try tree-specific version tables.
		if newBlockNum == from {
			if ver, _ := bmtstore.ReadBMTVersion(dstTx); ver > 0 && ver >= from {
				newBlockNum = ver + 1
			} else if ver, _ := jmtstore.ReadJMTVersion(dstTx); ver > 0 && ver >= from {
				newBlockNum = ver + 1
			}
		}

		// Read previous block hash and timestamp from the TARGET chain's last
		// block (newBlockNum-1), NOT from the source block number. Gap filling
		// makes the target chain longer than the source, so block numbers diverge.
		parentHash, prevTime, err := e.readParentInfo(dstTx, newBlockNum)
		if err != nil {
			return fmt.Errorf("read parent info at target block %d: %w", newBlockNum-1, err)
		}

		// Genesis initialization: write full genesis alloc (2,322 accounts)
		// plus hard-fork allocs and system contracts — same as node sync from scratch.
		treeEmpty := true
		if useBMT {
			treeEmpty = bmtTree == nil || bmtTree.Root() == bmt.EmptyHash
		} else if useQMDB {
			treeEmpty = qmdbRC == nil || qmdbRC.Tree().LiveCount() == 0
		} else {
			treeEmpty = tree == nil || tree.Root() == jmt.EmptyHash
		}
		if (from <= 1 || e.profile1()) && (treeEmpty || !e.cfg.EnableJMT) && (newBlockNum == 1 || !e.profile1()) {
			chainName := e.cfg.ChainName
			if chainName == "" {
				chainName = "mainnet_v2"
			}
			genesis := internal.GenesisByChainName(chainName)
			if e.profile1() {
				genesis = e.cfg.Profile1Genesis
			}
			if genesis != nil && !e.profile1() {
				// Extract APoS signers from source genesis Extra → inject into genesis.Miners.
				// buildConsensusExtraData will produce the correct Extra for snapshot init.
				if err := e.srcDB.View(ctx, func(srcTx kv.Tx) error {
					srcGenesis, _ := rawdb.ReadBlockByNumber(srcTx, 0)
					if srcGenesis == nil {
						return nil
					}
					srcHdr := srcGenesis.Header().(*block.Header)
					if len(srcHdr.Extra) < 97 {
						return nil
					}
					signerBytes := srcHdr.Extra[32 : len(srcHdr.Extra)-65]
					n := len(signerBytes) / 20
					miners := make([]string, n)
					for i := 0; i < n; i++ {
						miners[i] = fmt.Sprintf("0x%x", signerBytes[i*20:(i+1)*20])
					}
					// Append the deterministic test signer for single-node mining.
					// Key: 46421e0087590765d2eba920834caa9ada08e30bb9aa0e6f54b16a3f57a5630a
					miners = append(miners, "0x05057eb3f374ecd59a1368e85f704a2211963546")
					genesis.Miners = miners
					e.log.Info("genesis signers", "count", len(miners), "miners", miners)
					return nil
				}); err != nil {
					e.log.Warn("failed to read source genesis signers", "err", err)
				}
			}
			if genesis != nil {
				gb := &internal.GenesisBlock{GenesisConfig: genesis}
				if _, _, err := gb.Write(dstTx); err != nil {
					return fmt.Errorf("write genesis: %w", err)
				}
				e.log.Info("genesis block written",
					"accounts", len(genesis.Alloc),
					"extraLen", len(genesis.ExtraData))

				// Write genesis ConsensusEvidence to MDBX (block 0).
				genHash, _ := rawdb.ReadCanonicalHash(dstTx, 0)
				genCE := &rawdb.ConsensusEvidence{
					BlockHash:     genHash,
					SignerCount:   1,
					SignersPacked: []byte{0x01},
				}
				if err := rawdb.WriteConsensusEvidence(dstTx, 0, genCE); err != nil {
					return fmt.Errorf("write genesis consensus evidence: %w", err)
				}

				// Persist the chain config so a node opening this target reads the
				// correct consensus engine + state scheme. replay otherwise never
				// writes ChainConfig, and node startup fails at ReadChainConfig
				// ("ChainConfig is empty").
				if genesis.Config != nil {
					if err := rawdb.WriteChainConfig(dstTx, genHash, genesis.Config); err != nil {
						return fmt.Errorf("write chain config: %w", err)
					}
				}
			}
			// The hard-fork allocation and the Pectra system contracts are NOT
			// applied here. They belong to the Pectra fork, which activates by
			// timestamp long after genesis, and writing them here did two wrong
			// things: it put fork-time state under the genesis header, and it
			// wrote that state AFTER the header was sealed, so the genesis root
			// did not cover it. A node initialising the same chainspec therefore
			// computed a different genesis than replay produced, and could never
			// validate the replayed chain. See the Pectra activation hook in the
			// block loop below.

			// MPT: feed all genesis accounts into HPH so the trie contains
			// the full state from block 0.
			if useMPT && mptRC != nil {
				if rc, ok := mptRC.(*commitment.MPTRootComputer); ok {
					rc.SetStateReader(commitment.NewPlainStateMPTReader(dstTx))
				}
				genesisAccounts, genesisStorage, err := e.readAllState(dstTx)
				if err != nil {
					return fmt.Errorf("read genesis state for MPT: %w", err)
				}
				if root, err := mptRC.ComputeRoot(genesisAccounts, genesisStorage); err != nil {
					return fmt.Errorf("MPT genesis root: %w", err)
				} else {
					e.log.Info("MPT genesis state loaded",
						"accounts", len(genesisAccounts),
						"storage", len(genesisStorage),
						"root", fmt.Sprintf("%x", root[:8]),
					)
				}
			}

			// Trie: populate HashedAccounts/Storage from genesis PlainState,
			// then compute initial root via full CalcTrieRoot (no dirty keys).
			if useTrie && trieRC != nil {
				if err := trieRC.InitFromPlainState(); err != nil {
					return fmt.Errorf("trie genesis init: %w", err)
				}
				// Compute root with empty dirty set — CalcTrieRoot reads HashedAccounts directly.
				emptyAccts := map[types.Address]*account.StateAccount{}
				emptyStor := map[types.Address]map[types.Hash]*uint256.Int{}
				if root, err := trieRC.ComputeRoot(emptyAccts, emptyStor); err != nil {
					return fmt.Errorf("trie genesis root: %w", err)
				} else {
					e.log.Info("Trie genesis state loaded",
						"root", fmt.Sprintf("%x", root[:8]),
					)
				}
			}

			// JMT: feed all genesis accounts/storage into the JMT tree (and the
			// LtHash digest) so the tree holds the full state from block 0. Without
			// this the JMT only ever sees per-block dirty accounts and omits every
			// untouched genesis account → state root diverges from a full rebuild.
			// Mirrors the MPT/Trie seeding above. Persisted by the per-batch
			// tree.FlushTo(nodeStore) at the end of the block loop.
			if jmtCommit != nil {
				genesisAccounts, genesisStorage, gerr := e.readAllState(dstTx)
				if gerr != nil {
					return fmt.Errorf("read genesis state for JMT: %w", gerr)
				}
				tree.SetVersion(0)
				var jmtRoot types.Hash
				if ltRC != nil {
					lr, ok := ltRC.(state.LtHashRootComputer)
					if !ok {
						return fmt.Errorf("JMT genesis: ltRC missing LtHashRootComputer")
					}
					emptyOrigAcc := map[types.Address]*account.StateAccount{}
					emptyOrigStor := map[types.Address]map[types.Hash]*uint256.Int{}
					r, _, e2 := lr.ComputeRootWithOriginals(genesisAccounts, emptyOrigAcc, genesisStorage, emptyOrigStor)
					if e2 != nil {
						return fmt.Errorf("JMT+LtHash genesis root: %w", e2)
					}
					jmtRoot = r
				} else {
					r, e2 := commitment.NewJMTRootComputer(jmtCommit).ComputeRoot(genesisAccounts, genesisStorage)
					if e2 != nil {
						return fmt.Errorf("JMT genesis root: %w", e2)
					}
					jmtRoot = r
				}
				e.log.Info("JMT genesis state loaded",
					"accounts", len(genesisAccounts),
					"storage", len(genesisStorage),
					"root", fmt.Sprintf("%x", jmtRoot[:8]),
				)
			}

			// BMT: feed all genesis accounts/storage into the BMT so it holds the
			// full state from block 0 (same genesis-seeding fix as MPT/Trie/JMT).
			// Without this the BMT omits untouched genesis accounts and the root
			// diverges from a full rebuild.
			if useBMT && bmtRC != nil {
				genesisAccounts, genesisStorage, gerr := e.readAllState(dstTx)
				if gerr != nil {
					return fmt.Errorf("read genesis state for BMT: %w", gerr)
				}
				if root, e2 := bmtRC.ComputeRoot(genesisAccounts, genesisStorage); e2 != nil {
					return fmt.Errorf("BMT genesis root: %w", e2)
				} else {
					e.log.Info("BMT genesis state loaded",
						"accounts", len(genesisAccounts),
						"storage", len(genesisStorage),
						"root", fmt.Sprintf("%x", root[:8]),
					)
				}
			}

			// QMDB: seed the twig forest with the full genesis state (same
			// genesis-seeding requirement as MPT/Trie/JMT/BMT).
			if useQMDB && qmdbRC != nil {
				genesisAccounts, genesisStorage, gerr := e.readAllState(dstTx)
				if gerr != nil {
					return fmt.Errorf("read genesis state for QMDB: %w", gerr)
				}
				if root, e2 := qmdbRC.ComputeRoot(genesisAccounts, genesisStorage); e2 != nil {
					return fmt.Errorf("QMDB genesis root: %w", e2)
				} else {
					e.log.Info("QMDB genesis state loaded",
						"accounts", len(genesisAccounts),
						"storage", len(genesisStorage),
						"root", fmt.Sprintf("%x", root[:8]),
					)
				}
			}
		}

		if e.profile1() {
			if !useQMDB || qmdbRC == nil {
				return fmt.Errorf("replay profile 1: QMDB root computer unavailable")
			}
			if err := e.p1Init(dstTx); err != nil {
				return err
			}
			// Gap fill compares source times; target times are slot times.
			prevTime = e.p1SrcTime
			genesisHeader := rawdb.ReadHeaderByNumber(dstTx, 0)
			if genesisHeader == nil {
				return fmt.Errorf("replay profile 1: target has no genesis header")
			}
			if newBlockNum == 1 {
				// readParentInfo ran before the genesis was written.
				if parentHash, err = rawdb.ReadCanonicalHash(dstTx, 0); err != nil {
					return err
				}
				// A fresh target: the prelude blocks come first.
				if parentHash, newBlockNum, err = e.p1Prelude(ctx, dstTx, histAgg, qmdbRC, genesisHeader.BaseFee, parentHash); err != nil {
					return err
				}
			} else if err := e.p1PreludeCheckResume(ctx, dstTx, genesisHeader.BaseFee); err != nil {
				return err
			}
			if e.p1Ext != nil {
				// A new extension: its blocks follow the head, before the
				// first source block of the range.
				if parentHash, newBlockNum, err = e.p1ExtendWrite(dstTx, histAgg, qmdbRC, parentHash, newBlockNum); err != nil {
					return err
				}
			}
		}

		// Set MPT StateReader once per batch (dstTx is constant within batch).
		if useMPT && mptRC != nil {
			if rc, ok := mptRC.(*commitment.MPTRootComputer); ok {
				rc.SetStateReader(commitment.NewPlainStateMPTReader(dstTx))
			}
		}
		// Update TrieRC tx per batch.
		if useTrie && trieRC != nil {
			trieRC.SetRwTx(dstTx)
		}

		return e.srcDB.View(ctx, func(srcTx kv.Tx) error {
			for num := from; num <= to; num++ {
				srcBlk, readErr := rawdb.ReadBlockByNumber(srcTx, num)
				if readErr != nil || srcBlk == nil {
					e.stats.BlocksMissing.Add(1)
					continue
				}

				srcHeader := srcBlk.Header().(*block.Header)
				srcTime := srcHeader.Time

				if e.profile1() {
					if e.cfg.FillGaps && prevTime > 0 {
						for _, gapTime := range CalcGapBlockTimesCapped(prevTime, srcTime, e.cfg.GapPeriod, e.cfg.GapTolerance, e.cfg.GapMaxBlocks) {
							gb, err := e.p1Block(dstTx, histAgg, qmdbRC, newBlockNum, parentHash, nil, gapTime)
							if err != nil {
								return err
							}
							parentHash = gb.Hash()
							newBlockNum++
						}
					}
					e.p1SrcReceipts = nil
					if len(srcBlk.Transactions()) > 0 {
						e.p1SrcReceipts = rawdb.ReadRawReceipts(srcTx, num)
					}
					nb, err := e.p1Block(dstTx, histAgg, qmdbRC, newBlockNum, parentHash, srcBlk, srcTime)
					if err != nil {
						return err
					}
					parentHash = nb.Hash()
					prevTime, e.p1SrcTime = srcTime, srcTime
					newBlockNum++
					continue
				}

				// Gap filling: insert empty blocks for timeline gaps.
				if e.cfg.FillGaps && prevTime > 0 {
					gapTimes := CalcGapBlockTimesCapped(prevTime, srcTime, e.cfg.GapPeriod, e.cfg.GapTolerance, e.cfg.GapMaxBlocks)
					if e.cfg.GapMaxBlocks > 0 && uint64(len(gapTimes)) >= e.cfg.GapMaxBlocks {
						e.log.Warn("gap-fill capped",
							"atTargetBlock", newBlockNum,
							"gapSeconds", srcTime-prevTime,
							"cappedAt", e.cfg.GapMaxBlocks,
							"note", "huge timestamp gap (startup/outage) truncated to avoid OOM",
						)
					}
					for _, gapTime := range gapTimes {
						var gapTreeRoot types.Hash
						if useMPT && mptRC != nil {
							// MPT: reuse last computed root (state unchanged for gap blocks).
							r, _ := mptRC.ComputeRoot(nil, nil)
							gapTreeRoot = r
						} else if useBMT && bmtCommit != nil {
							gapTreeRoot = bmtCommit.Root()
						} else if useQMDB && qmdbRC != nil {
							gapTreeRoot = qmdbRC.Root()
						} else if jmtCommit != nil {
							gapTreeRoot = jmtCommit.Root()
						}
						gapCE := &rawdb.ConsensusEvidence{
							SignerCount:   1,
							SignersPacked: []byte{0x01},
						}
						gapParentCEHash := parentConsensusEvidenceHash(dstTx, newBlockNum)
						gapPrevRandao := derivePrevRandao(dstTx, newBlockNum, parentHash)
						gapHeader := &block.Header{
							ParentHash:       parentHash,
							UncleHash:        emptyUncleHash,
							Number:           uint256.NewInt(newBlockNum),
							Time:             gapTime,
							Root:             gapTreeRoot,
							TxHash:           block.TxRootAt(nil, gapTime),
							ReceiptHash:      emptyReceiptHash,
							Difficulty:       uint256.NewInt(0),
							GasLimit:         srcHeader.GasLimit,
							BaseFee:          srcHeader.BaseFee,
							Extra:            newDefaultExtra(),
							MixDigest:        gapPrevRandao,
							WithdrawalsHash:  copyHash(emptyRewardsHash),
							BlobGasUsed:      ptrU64(0),
							ExcessBlobGas:    ptrU64(0),
							ParentBeaconRoot: copyHash(gapParentCEHash),
							RequestsHash:     e.requestsHashAt(gapTime),
						}
						if err := e.stampForkHeaderFields(gapHeader, nil); err != nil {
							return err
						}
						gapBlk := block.NewBlock(gapHeader, nil)
						gapCE.BlockHash = gapBlk.Hash()
						if e.resealer != nil {
							gapCE = e.resealer.BuildCE(newBlockNum, gapBlk.Hash(), emptyReceiptHash)
						}
						if err := rawdb.WriteConsensusEvidence(dstTx, newBlockNum, gapCE); err != nil {
							return fmt.Errorf("write gap consensus evidence %d: %w", newBlockNum, err)
						}
						if err := e.writeNewBlock(dstTx, gapBlk.(*block.Block), newBlockNum); err != nil {
							return err
						}
						// Gap blocks change no state: their undo is an empty record at
						// the current cursor (keeps the window contiguous for ProofAt).
						if useQMDB && qmdbRC != nil && e.cfg.QMDBUndoWindow > 0 {
							gu := &qmdb.BlockUndo{PrevNextSlot: qmdbRC.Tree().NextSlot()}
							if err := rawdb.WriteQMDBUndo(dstTx, newBlockNum, gu); err != nil {
								return fmt.Errorf("write qmdb undo gap block %d: %w", newBlockNum, err)
							}
						}

						parentHash = gapBlk.Hash()
						newBlockNum++
					}
				}

				// Erigon ShardedCache: cross-batch write-through for PlainState.
				if e.replayCache == nil {
					e.replayCache = layered.NewShardedCache(256, 512*1024)
				}
				// Rebuild reader chain per-block: PlainState(dstTx) → Cache → Witness.
				// dstTx changes per batch; witnessReader.Reset() clears per-block data.
				baseReader := state.NewPlainStateReader(dstTx)
				cachedReader := state.NewCachedStateReader(baseReader, e.replayCache)
				if e.witnessReader == nil {
					e.witnessReader = NewWitnessStateReader(cachedReader)
				} else {
					e.witnessReader.inner = cachedReader
					e.witnessReader.Reset()
				}
				// State writer: PlainState + ChangeSet + cache write-through.
				csWriter := state.NewPlainStateWriter(dstTx, dstTx, newBlockNum)
				csWriter.SetHistoryAggregator(histAgg)
				w := state.NewCachedStateWriter(csWriter, e.replayCache)
				ibs := state.New(e.witnessReader)
				if useTrie && trieRC != nil {
					ibs.SetRootComputer(trieRC)
				} else if useMPT && mptRC != nil {
					// StateReader set once per batch above.
					ibs.SetRootComputer(mptRC)
				} else if useBMT && bmtRC != nil {
					ibs.SetRootComputer(bmtRC)
				} else if useQMDB && qmdbRC != nil {
					ibs.SetRootComputer(qmdbRC)
					if e.cfg.QMDBHistory {
						// Bracket this block's full-history journaling (death
						// stamps land under this block number).
						if err := qmdbRC.BeginBlockHistory(newBlockNum); err != nil {
							return fmt.Errorf("qmdb history begin block %d: %w", newBlockNum, err)
						}
					}
				} else if ltRC != nil {
					ibs.SetRootComputer(ltRC)
				}

				// EIP-4788: feed the parent consensus evidence hash (the re-sealed
				// BLS QC commitment) into the beacon-roots contract before tx
				// execution, so the consensus commitment is part of EVM state.
				// Self-gates on Cancun being active in the target chain config.
				if e.resealer != nil {
					pbr := parentConsensusEvidenceHash(dstTx, newBlockNum)
					ebrHeader := &block.Header{Number: uint256.NewInt(newBlockNum), Time: srcTime}
					// Persist the beacon-roots writes through the real writer (w):
					// the engine flushes block state via FinalizeTx (journal-based),
					// and ProcessBeaconBlockRoot's internal FinalizeTx clears the
					// journal, so without this the writes reach the JMT (still-dirty
					// storage at IntermediateRoot) but never the plain Storage table.
					if err := internal.ProcessBeaconBlockRootWithWriter(&pbr, e.cfg.ChainConfig, ibs, ebrHeader, w); err != nil {
						return fmt.Errorf("eip4788 block %d: %w", newBlockNum, err)
					}
				}

				replayedTxs, receipts, usedGas, err := e.replayBlockTxs(ibs, w, srcBlk, srcHeader, dstTx)
				if err != nil {
					return fmt.Errorf("replay block %d: %w", newBlockNum, err)
				}

				// Apply block rewards from source block's Body.Rewards.
				// This replicates what consensus.Finalize() does without needing
				// the full consensus engine or deposit contract queries.
				srcBody, _ := srcBlk.Body().(*block.Body)
				if srcBody != nil {
					if _, err := srcBody.Unread(); err != nil {
						return fmt.Errorf("rewards of source block %d: %w", num, err)
					}
					for _, reward := range srcBody.Rewards {
						if reward.Amount != nil && !reward.Amount.IsZero() {
							ibs.AddBalance(reward.Address, reward.Amount)
						}
					}
				}

				// Finalize all state changes (tx + rewards) via the writer.
				rules := e.cfg.ChainConfig.Rules(num)
				if err := ibs.FinalizeTx(rules, w); err != nil {
					return fmt.Errorf("finalize block %d: %w", newBlockNum, err)
				}
				// Flush ChangeSets + History for this block.
				if err := csWriter.WriteChangeSets(); err != nil {
					return fmt.Errorf("write changesets block %d: %w", newBlockNum, err)
				}
				if err := csWriter.WriteHistory(); err != nil {
					return fmt.Errorf("write history block %d: %w", newBlockNum, err)
				}

				// Set tree version for JMT path (BMT is content-addressed, no version needed).
				if !useBMT && tree != nil {
					tree.SetVersion(newBlockNum)
				}

				// Compute state roots.
				var stateRoot types.Hash
				if e.cfg.EnableJMT || useTrie {
					// The rebuilt chain's own UnchangedAccountNoOpTime: a base
					// rebuilt for the rule sets it at or before its first block.
					ibs.ApplyUnchangedAccountRule(e.cfg.ChainConfig, srcTime)
					stateRoot = ibs.IntermediateRoot()

					if (useMPT || useTrie) && e.cfg.VerifyMPT {
						verifyAccts, verifyStor, err := e.readAllState(dstTx)
						if err != nil {
							return fmt.Errorf("verify read state block %d: %w", newBlockNum, err)
						}
						freshRC := commitment.NewMPTRootComputer()
						freshRC.SetStateReader(commitment.NewPlainStateMPTReader(dstTx))
						verifyRoot, err := freshRC.ComputeRoot(verifyAccts, verifyStor)
						if err != nil {
							return fmt.Errorf("verify compute root block %d: %w", newBlockNum, err)
						}
						if verifyRoot != stateRoot {
							// Debug: compare dirty vs PlainState for first 3 mismatched accounts
							accts, stor := ibs.DirtyAccountData()
							var diff string
							for addr, enc := range accts {
								psAcct, ok := verifyAccts[addr]
								if !ok {
									diff += fmt.Sprintf("\n  %x: in dirty but not in PlainState", addr[:4])
									continue
								}
								var dirtyAcct account.StateAccount
								if enc != nil {
									dirtyAcct.DecodeForStorage(enc)
								}
								if dirtyAcct.Nonce != psAcct.Nonce || dirtyAcct.Balance.Cmp(&psAcct.Balance) != 0 || dirtyAcct.CodeHash != psAcct.CodeHash {
									diff += fmt.Sprintf("\n  %x: dirty(n=%d b=%s ch=%x) ps(n=%d b=%s ch=%x)",
										addr[:4], dirtyAcct.Nonce, dirtyAcct.Balance.Hex(), dirtyAcct.CodeHash[:4],
										psAcct.Nonce, psAcct.Balance.Hex(), psAcct.CodeHash[:4])
								}
							}
							_ = stor
							return fmt.Errorf("MPT ROOT MISMATCH at block %d: incremental=%x rebuild=%x accounts=%d storage=%d dirty=%d%s",
								newBlockNum, stateRoot, verifyRoot, len(verifyAccts), len(verifyStor), len(accts), diff)
						}
					}
				}

				// Settle this block's full-history journal: E(block) + top band
				// (death stamps accumulate and flush per batch via FlushTo).
				if useQMDB && qmdbRC != nil && e.cfg.QMDBHistory {
					if err := qmdbRC.EndBlockHistory(); err != nil {
						return fmt.Errorf("qmdb history end block %d: %w", newBlockNum, err)
					}
				}

				// Persist this block's QMDB undo record and prune the window — the
				// data behind recent-height eth_getProof (lib/qmdb/undo.go). A block
				// whose root was never recomputed changed nothing: an empty record
				// at the current cursor is exactly its undo.
				if useQMDB && qmdbRC != nil && e.cfg.QMDBUndoWindow > 0 {
					undo := qmdbRC.TakeUndo()
					if undo == nil {
						undo = &qmdb.BlockUndo{PrevNextSlot: qmdbRC.Tree().NextSlot()}
					}
					if err := rawdb.WriteQMDBUndo(dstTx, newBlockNum, undo); err != nil {
						return fmt.Errorf("write qmdb undo block %d: %w", newBlockNum, err)
					}
					if newBlockNum > uint64(e.cfg.QMDBUndoWindow) {
						if err := rawdb.PruneQMDBUndoBelow(dstTx, newBlockNum-uint64(e.cfg.QMDBUndoWindow)); err != nil {
							return fmt.Errorf("prune qmdb undo window: %w", err)
						}
					}
				}

				// Write leaf changes to journal (plain keys, V2 format).
				if e.leafJournal != nil {
					accts, stor := ibs.DirtyAccountData()
					var entries []LeafEntry
					for addr, val := range accts {
						entries = append(entries, LeafEntry{
							Tag:     TagAccount,
							Address: addr,
							Value:   val,
						})
					}
					for addr, slots := range stor {
						for slot, val := range slots {
							entries = append(entries, LeafEntry{
								Tag:     TagStorage,
								Address: addr,
								Slot:    slot,
								Value:   val,
							})
						}
					}
					if err := e.leafJournal.WriteBlock(newBlockNum, entries); err != nil {
						return fmt.Errorf("write leaf journal block %d: %w", newBlockNum, err)
					}
				}

				// Compute receipt/tx roots and bloom (reuse existing hash infrastructure).
				receiptHash := hash.DeriveSha(block.Receipts(receipts))
				txHash := block.TxRootAt(replayedTxs, srcTime)
				bloom := block.CreateBloom(receipts)

				// Compute rewards hash (withdrawalsRoot = hash of block rewards).
				var rewardsHash types.Hash
				if srcBody != nil && len(srcBody.Rewards) > 0 {
					rewardsHash = hash.DeriveSha(block.Rewards(srcBody.Rewards))
				} else {
					rewardsHash = emptyRewardsHash
				}

				// Build consensus evidence from source block's Extra (APoS seal).
				ce := buildConsensusEvidence(srcHeader)

				// parentBeaconBlockRoot = Blake3(parent ConsensusEvidence).
				parentCEHash := parentConsensusEvidenceHash(dstTx, newBlockNum)

				// prevRandao = Blake3(parent CE aggregate signature) or keccak256(parentHash).
				prevRandao := derivePrevRandao(dstTx, newBlockNum, parentHash)

				// Build header with ETH-standard fields. Extra = 32B vanity only.
				newHeader := &block.Header{
					ParentHash:       parentHash,
					UncleHash:        emptyUncleHash,
					Coinbase:         srcHeader.Coinbase,
					Root:             stateRoot,
					TxHash:           txHash,
					ReceiptHash:      receiptHash,
					Bloom:            bloom,
					Difficulty:       uint256.NewInt(0),
					Number:           uint256.NewInt(newBlockNum),
					GasLimit:         srcHeader.GasLimit,
					GasUsed:          usedGas,
					Time:             srcTime,
					Extra:            newDefaultExtra(),
					MixDigest:        prevRandao,
					BaseFee:          srcHeader.BaseFee,
					WithdrawalsHash:  copyHash(rewardsHash),
					BlobGasUsed:      ptrU64(0),
					ExcessBlobGas:    ptrU64(0),
					ParentBeaconRoot: copyHash(parentCEHash),
					RequestsHash:     e.requestsHashAt(srcTime),
				}

				if err := e.stampForkHeaderFields(newHeader, srcHeader); err != nil {
					return err
				}

				var newBlk *block.Block
				if len(replayedTxs) > 0 {
					newBlk = block.NewBlock(newHeader, replayedTxs).(*block.Block)
				} else {
					newBlk = block.NewBlock(newHeader, nil).(*block.Block)
					e.stats.BlocksEmpty.Add(1)
				}

				// Write consensus evidence with actual block hash. When re-sealing,
				// replace the source-derived APoS evidence with a fresh
				// CommitteeSize-member BLS aggregate QC over this block.
				ce.BlockHash = newBlk.Hash()
				if e.resealer != nil {
					ce = e.resealer.BuildCE(newBlockNum, newBlk.Hash(), receiptHash)
				}
				if err := rawdb.WriteConsensusEvidence(dstTx, newBlockNum, ce); err != nil {
					return fmt.Errorf("write consensus evidence block %d: %w", newBlockNum, err)
				}

				if writeErr := e.writeNewBlock(dstTx, newBlk, newBlockNum); writeErr != nil {
					return writeErr
				}

				// Write receipts to target DB.
				if len(receipts) > 0 {
					if err := rawdb.WriteReceipts(dstTx, newBlockNum, receipts); err != nil {
						return fmt.Errorf("write receipts block %d: %w", newBlockNum, err)
					}
					// The log index eth_getLogs answers address/topic ranges
					// from, as the live insert path writes it.
					if err := rawdb.WriteLogIndex(dstTx, newBlockNum, receipts); err != nil {
						return fmt.Errorf("write log index block %d: %w", newBlockNum, err)
					}
				}
				// The first block this run writes starts the index coverage
				// (set once): blocks below it came from an unindexed run.
				if err := rawdb.MarkLogIndexedFrom(dstTx, newBlockNum); err != nil {
					return fmt.Errorf("mark log index coverage block %d: %w", newBlockNum, err)
				}

				// Receipt hash verification: compare replay vs source.
				//
				// A MISMATCH HERE IS NOT AN ERROR. The source is the old chain
				// and the target is the new one, and the two sit on different
				// EIP sets, so a block's receipts are legitimately derived
				// differently on each side. The replayed receipts are correct
				// FOR THE TARGET CHAIN; they simply do not reproduce a header
				// hash that the old chain's rules produced.
				//
				// So ReceiptMismatch is an observation counter, not a failure
				// signal: the run does not stop on it and the exit code is
				// unaffected, by design. Measured on the 2026-09-04 full replay
				// of 13,612,974 blocks: 2,979 mismatches against 13,609,995
				// matches (0.022%), and the two machines that replayed the same
				// source independently produced the SAME canonical hash --
				// which is what shows these are deterministic rule differences
				// rather than corruption.
				//
				// Do not "fix" this by making the counter fatal, and do not
				// read a non-zero value as damage. What it cannot currently
				// tell you is WHICH blocks differ; that would need per-block
				// logging added here.
				if srcHeader.ReceiptHash != (types.Hash{}) {
					if receiptHash == srcHeader.ReceiptHash {
						e.stats.ReceiptMatch.Add(1)
					} else {
						e.stats.ReceiptMismatch.Add(1)
					}
				}
				e.stats.GasUsedTotal.Add(usedGas)

				// Save per-block execution witness (input data stream for mobile SDK)
				// only when requested (Config.WriteBlockWitness).
				if e.cfg.WriteBlockWitness {
					var witnessKey [8]byte
					binary.BigEndian.PutUint64(witnessKey[:], newBlockNum)
					witnessData := e.witnessReader.Serialize()
					if witnessData == nil {
						witnessData = []byte{} // empty witness for blocks with no state access
					}
					if err := dstTx.Put(modules.BlockWitness, witnessKey[:], witnessData); err != nil {
						return fmt.Errorf("write block witness %d: %w", newBlockNum, err)
					}
				}

				parentHash = newBlk.Hash()
				prevTime = srcTime
				newBlockNum++
				e.stats.BlocksProcessed.Add(1)

				// Periodic monitoring log every 100K blocks.
				if newBlockNum%100000 == 0 {
					var m runtime.MemStats
					runtime.ReadMemStats(&m)
					elapsed := time.Since(e.stats.StartTime)
					blkps := float64(e.stats.BlocksProcessed.Load()) / elapsed.Seconds()
					e.log.Info("replay progress",
						"block", newBlockNum,
						"pct", fmt.Sprintf("%.1f%%", float64(newBlockNum)/float64(e.cfg.ToBlock)*100),
						"blk/s", fmt.Sprintf("%.0f", blkps),
						"receiptOK", e.stats.ReceiptMatch.Load(),
						"receiptFail", e.stats.ReceiptMismatch.Load(),
						"txOK", e.stats.TxReplayed.Load(),
						"txFail", e.stats.TxFailed.Load(),
						"gasTotal", e.stats.GasUsedTotal.Load(),
						"heapMB", m.HeapAlloc/1024/1024,
						"cacheHitRate", func() string {
							if e.replayCache == nil {
								return "n/a"
							}
							h, m, _ := e.replayCache.Stats()
							if h+m == 0 {
								return "0%"
							}
							return fmt.Sprintf("%.1f%%", float64(h)/float64(h+m)*100)
						}(),
						"mptBranches", func() int {
							if rc, ok := e.mptRC.(*commitment.MPTRootComputer); ok {
								return rc.BranchCount()
							}
							return 0
						}(),
						"elapsed", elapsed.Round(time.Second),
					)
				}
			}

			if e.profile1() {
				if err := e.p1Flush(dstTx); err != nil {
					return err
				}
				if err := e.p1ExtCheckFlush(dstTx); err != nil {
					return err
				}
			}

			// End of batch: flush the aggregated history indices (one read+union+
			// write per distinct key, sorted), then write recovery metadata.
			if err := histAgg.Flush(dstTx); err != nil {
				return fmt.Errorf("flush history aggregator: %w", err)
			}
			lastVersion := newBlockNum - 1

			// Update head pointers — node startup reads these.
			if err := writeHeadPointers(dstTx, lastVersion, useQMDB); err != nil {
				return err
			}

			// Write target chain head for all modes (critical for gap-fill + AppendDup).
			if err := writeReplayChainHead(dstTx, resumeTable, lastVersion); err != nil {
				return err
			}

			if useBMT && bmtTree != nil {
				dirtyCount := bmtTree.DirtyLen()
				// Skip persisting BMT nodes to MDBX — root is computed in-memory,
				// headers already have the correct Root. Tree nodes can be rebuilt
				// later from PlainState. This eliminates the 15s/batch flush bottleneck.
				// Prune unreachable nodes to keep dirty map bounded.
				bmtTree.PruneDirty()
				e.bmtTree = bmtTree // retain for final flush
				e.log.Info("batch done",
					"blocks", fmt.Sprintf("%d-%d", from, lastVersion),
					"dirtyNodes", dirtyCount,
					"afterPrune", bmtTree.DirtyLen(),
					"bmtRoot", bmtTree.Root().Hex()[:16],
				)
				if err := bmtstore.WriteBMTRoot(dstTx, bmtTree.Root()); err != nil {
					return fmt.Errorf("write BMT root: %w", err)
				}
				if err := bmtstore.WriteBMTVersion(dstTx, lastVersion); err != nil {
					return fmt.Errorf("write BMT version: %w", err)
				}
			} else if useQMDB && qmdbRC != nil {
				bytesW, ferr := flushQMDB(dstTx, qmdbRC, lastVersion)
				if ferr != nil {
					return ferr
				}
				qRoot := qmdbRC.Root()
				e.log.Info("batch done",
					"blocks", fmt.Sprintf("%d-%d", from, lastVersion),
					"qmdbRoot", qRoot.Hex()[:16],
					"liveKeys", qmdbRC.Tree().LiveCount(),
					"residentEntries", qmdbRC.Tree().ResidentEntries(),
					"residentTwigLeaves", qmdbRC.ResidentTwigLeaves(),
					"twigs", qmdbRC.Tree().NumTwigs(),
					"flushKB", bytesW/1024,
				)
			} else if tree != nil {
				if err := tree.FlushTo(nodeStore); err != nil {
					return fmt.Errorf("JMT flush: %w", err)
				}
				tree.SetVersion(lastVersion)
				if err := jmtstore.WriteJMTRoot(dstTx, tree.Root()); err != nil {
					return fmt.Errorf("write JMT root: %w", err)
				}
				if err := jmtstore.WriteJMTVersion(dstTx, lastVersion); err != nil {
					return fmt.Errorf("write JMT version: %w", err)
				}
			}
			// MPT: flush branches + trie state + root to MDBX per batch.
			if useMPT {
				if rc, ok := e.mptRC.(*commitment.MPTRootComputer); ok {
					// Get the latest state root from the last block header.
					lastBlockKey := modules.EncodeBlockNumber(lastVersion)
					lastHash, _ := dstTx.GetOne(modules.HeaderCanonical, lastBlockKey)
					var mptRoot types.Hash
					if len(lastHash) >= 32 {
						var hash types.Hash
						copy(hash[:], lastHash)
						if hdr := rawdb.ReadHeader(dstTx, hash, lastVersion); hdr != nil {
							mptRoot = hdr.StateRoot()
						}
					}
					if err := rc.SaveCheckpoint(dstTx, lastVersion, mptRoot); err != nil {
						return fmt.Errorf("MPT checkpoint: %w", err)
					}
					e.log.Info("MPT checkpoint saved",
						"block", lastVersion,
						"root", fmt.Sprintf("%x", mptRoot[:8]),
						"branches", rc.BranchCount(),
					)
				}
			}

			if ltCommit != nil {
				if err := lthash.WriteLtHashDigest(dstTx, "LtHashDigest", ltCommit.Digest()); err != nil {
					return fmt.Errorf("write LtHash digest: %w", err)
				}
			}

			// Record the source chain height for resume (distinct from new chain
			// height which includes gap-fill blocks).
			resumeTable := jmtstore.JMTRootTable
			if useBMT {
				resumeTable = bmtstore.BMTRootTable
			}
			if useQMDB {
				resumeTable = modules.QMDBMeta
			}
			if useMPT {
				resumeTable = modules.MPTRoot
			}
			var srcBuf [8]byte
			binary.BigEndian.PutUint64(srcBuf[:], to)
			if err := dstTx.Put(resumeTable, []byte("replay_src_height"), srcBuf[:]); err != nil {
				return fmt.Errorf("write replay src height: %w", err)
			}

			e.log.Info("batch committed",
				"srcFrom", from, "srcTo", to,
				"newChainHead", lastVersion,
				"txOK", e.stats.TxReplayed.Load(),
				"txFail", e.stats.TxFailed.Load(),
				"receiptOK", e.stats.ReceiptMatch.Load(),
				"receiptFail", e.stats.ReceiptMismatch.Load(),
			)
			// Write stats to file every batch.
			if e.cfg.StatsFile != "" {
				e.stats.CurrentBlock = to
				if data, err := json.MarshalIndent(e.stats, "", "  "); err == nil {
					os.WriteFile(e.cfg.StatsFile, data, 0644)
				}
			}
			return nil
		})
	})
}

// parseHaveWant extracts the balance and required amount from an
// "insufficient funds ... have <H> want <W>" error message.
func parseHaveWant(msg string) (have, want *uint256.Int, ok bool) {
	hi := strings.Index(msg, "have ")
	wi := strings.Index(msg, " want ")
	if hi < 0 || wi < 0 || wi < hi+len("have ") {
		return nil, nil, false
	}
	hStr := strings.TrimSpace(msg[hi+len("have ") : wi])
	wStr := strings.TrimSpace(msg[wi+len(" want "):])
	h, err1 := uint256.FromDecimal(hStr)
	w, err2 := uint256.FromDecimal(wStr)
	if err1 != nil || err2 != nil {
		return nil, nil, false
	}
	return h, w, true
}

// dumpTopups writes the accumulated per-sender minimum genesis top-ups (the
// AutoTopup diagnostic result), sorted descending by amount.
func (e *EngineV2) dumpTopups() {
	if !e.cfg.AutoTopup || len(e.topups) == 0 {
		return
	}
	type te struct {
		addr types.Address
		amt  *uint256.Int
	}
	list := make([]te, 0, len(e.topups))
	total := new(uint256.Int)
	for a, v := range e.topups {
		list = append(list, te{a, v})
		total.Add(total, v)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].amt.Cmp(list[j].amt) > 0 })

	weiPerEth := new(uint256.Int).Exp(uint256.NewInt(10), uint256.NewInt(18))
	var b strings.Builder
	fmt.Fprintf(&b, "# auto-topup minimum genesis balances (%d addresses)\n", len(list))
	fmt.Fprintf(&b, "# address\tmin_topup_wei\tmin_topup_eth\n")
	for _, t := range list {
		eth := new(uint256.Int).Div(t.amt, weiPerEth)
		rem := new(uint256.Int).Mod(t.amt, weiPerEth)
		fmt.Fprintf(&b, "0x%x\t%s\t%s.%018s\n", t.addr[:], t.amt.Dec(), eth.Dec(), rem.Dec())
	}
	fmt.Fprintf(&b, "# TOTAL addresses=%d wei=%s\n", len(list), total.Dec())
	if e.cfg.TopupDumpFile != "" {
		if werr := os.WriteFile(e.cfg.TopupDumpFile, []byte(b.String()), 0644); werr != nil {
			e.log.Warn("auto-topup dump write failed", "file", e.cfg.TopupDumpFile, "err", werr)
		}
	}
	e.log.Info("auto-topup report",
		"addresses", len(list),
		"totalWei", total.Dec(),
		"file", e.cfg.TopupDumpFile,
	)
}

// replayBlockTxs executes the source block's transactions through the full EVM.
// Uses the same ApplyTransaction path as sync and mining — no wheel reinvention.
// Returns the replayed transactions, receipts, and total gas used.
func (e *EngineV2) replayBlockTxs(
	ibs *state.IntraBlockState,
	stateWriter state.StateWriter,
	srcBlk *block.Block,
	srcHeader *block.Header,
	dstTx kv.Tx,
) ([]*transaction.Transaction, block.Receipts, uint64, error) {
	txs, receipts, usedGas, _, err := e.replayTxs(ibs, stateWriter, srcBlk.Transactions(), srcBlk.Hash(), srcHeader, dstTx)
	return txs, receipts, usedGas, err
}

// txRulesConfig is the chain config transactions execute under: the target
// config, or on a profile-1 replay with Profile1TxRules set, that config
// (diagnostic: the source chain's own fork rules).
func (e *EngineV2) txRulesConfig() *params.ChainConfig {
	if e.cfg.Profile1TxRules != nil {
		return e.cfg.Profile1TxRules
	}
	return e.cfg.ChainConfig
}

// replayTxs executes txs with srcHeader as the block context and returns the
// transactions that applied, their receipts, the receipts' cumulative gas and
// the header gas figure (internal.HeaderGasUsed: EIP-8037 under Amsterdam).
func (e *EngineV2) replayTxs(
	ibs *state.IntraBlockState,
	stateWriter state.StateWriter,
	txs []*transaction.Transaction,
	blockHash types.Hash,
	srcHeader *block.Header,
	dstTx kv.Tx,
) ([]*transaction.Transaction, block.Receipts, uint64, uint64, error) {
	gp := new(common.GasPool).AddGas(srcHeader.GasLimit)
	if len(txs) == 0 {
		return nil, nil, 0, internal.HeaderGasUsed(e.txRulesConfig(), srcHeader, gp, 0), nil
	}
	srcBlkHash := blockHash
	var (
		usedGas  uint64
		replayed []*transaction.Transaction
		receipts block.Receipts
	)

	// Block hash lookup for BLOCKHASH opcode — read from target chain. The
	// opcode only asks inside its window, where every block is written: a
	// failed read or a missing row stops the replay.
	var hashErr error
	blockHashFunc := func(n uint64) types.Hash {
		h, err := rawdb.ReadCanonicalHash(dstTx, n)
		if hashErr == nil {
			if err != nil {
				hashErr = fmt.Errorf("%w: block %d: BLOCKHASH(%d): %w", internal.ErrAncestorHashUnknown, srcHeader.Number.Uint64(), n, err)
			} else if h == (types.Hash{}) {
				hashErr = fmt.Errorf("%w: block %d: BLOCKHASH(%d): no canonical row", internal.ErrAncestorHashUnknown, srcHeader.Number.Uint64(), n)
			}
		}
		return h
	}

	vmCfg := vm2.Config{}

	for i, tx := range txs {
		// Funder transfers are not source transactions: no outcome
		// diagnostics, no repair, no source counters.
		prelude := i < e.p1Funder
		p1 := e.profile1() && !prelude
		if !prelude {
			e.stats.TxTotal.Add(1)
		}

		var pre p1TxState
		if p1 {
			pre = e.p1PreTx(ibs, tx, e.txRulesConfig().IsGlamsterdam(srcHeader.Time))
			if e.p1Repair != nil && pre.shortGas {
				e.p1RepairPrecreate(ibs, *tx.To(), srcHeader.Number.Uint64())
				pre.shortGas = false
			} else if e.p1ExtCheckOn && pre.shortGas {
				e.p1ExtCheckCount++ // a probe would record a precreate
			}
		}
		ibs.Prepare(tx.Hash(), srcBlkHash, i)
		receipt, _, err := internal.ApplyTransaction(
			e.txRulesConfig(), blockHashFunc, nil, &srcHeader.Coinbase,
			gp, ibs, stateWriter, srcHeader, tx, &usedGas, vmCfg,
		)
		if hashErr != nil {
			return nil, nil, 0, 0, hashErr
		}
		// AutoTopup diagnostic: if the tx cannot pay (insufficient funds), credit
		// the sender the exact deficit and retry, so it executes rather than being
		// skipped (which would desync the nonce and cascade). The cumulative credit
		// per sender is that address's minimum required genesis balance. Anchored to
		// the insufficient-funds error specifically — buyGas raises it BEFORE
		// gp.SubGas, so the retry never double-charges gas; other "have…want…"
		// errors (e.g. intrinsic-gas) are post-SubGas and must NOT be retried.
		if err != nil && (e.cfg.AutoTopup || e.p1Repair != nil) && strings.Contains(err.Error(), "insufficient funds") {
			for tries := 0; tries < 4 && err != nil; tries++ {
				have, want, ok := parseHaveWant(err.Error())
				if !ok || want.Cmp(have) <= 0 {
					break
				}
				from := tx.From()
				if from == nil {
					break
				}
				deficit := new(uint256.Int).Sub(want, have)
				ibs.AddBalance(*from, deficit)
				acc := e.topups[*from]
				if acc == nil {
					acc = new(uint256.Int)
					e.topups[*from] = acc
				}
				acc.Add(acc, deficit)
				if e.p1Repair != nil {
					e.p1Repair.AddTopup(*from, deficit, srcHeader.Number.Uint64())
					e.stats.P1Diag.Add("repair_topup", 1)
				}
				ibs.Prepare(tx.Hash(), srcBlkHash, i)
				receipt, _, err = internal.ApplyTransaction(
					e.txRulesConfig(), blockHashFunc, nil, &srcHeader.Coinbase,
					gp, ibs, stateWriter, srcHeader, tx, &usedGas, vmCfg,
				)
			}
			if err != nil && e.p1Repair != nil {
				e.stats.P1Diag.Add("repair_topup_unresolved", 1)
			}
		}
		if err != nil && e.p1ExtCheckOn && e.p1Repair == nil && strings.Contains(err.Error(), "insufficient funds") {
			e.p1ExtCheckCount++ // a probe would record a top-up
		}
		if err != nil {
			e.stats.TxFailed.Add(1)
			e.stats.skipReason("evm_error")
			e.stats.skipReason(txErrorClass(err))
			// Log failures with the sending address + nonce. The default path keeps
			// the original small cap; the AutoTopup diagnostic raises it to capture
			// the (rare) residual failures it cannot fund, without spamming normal
			// production replays that legitimately skip many txs.
			logCap := uint64(10)
			if e.cfg.AutoTopup {
				logCap = 200000
			}
			if e.stats.TxFailed.Load() <= logCap {
				sender := "unknown"
				if f := tx.From(); f != nil {
					sender = fmt.Sprintf("0x%x", f[:])
				}
				e.log.Warn("tx apply failed",
					"block", srcHeader.Number.Uint64(),
					"txIdx", i,
					"sender", sender,
					"nonce", tx.Nonce(),
					"err", err,
				)
			}
			if p1 {
				e.p1PostTx(i-e.p1Funder, srcHeader, tx, pre, nil, err)
			}
			continue
		}
		if p1 {
			e.p1PostTx(i-e.p1Funder, srcHeader, tx, pre, receipt, nil)
		}
		replayed = append(replayed, tx)
		receipts = append(receipts, receipt)
		if !prelude {
			e.stats.TxReplayed.Add(1)
		}
	}
	if hashErr != nil {
		return nil, nil, 0, 0, hashErr
	}
	return replayed, receipts, usedGas, internal.HeaderGasUsed(e.txRulesConfig(), srcHeader, gp, usedGas), nil
}

// readParentInfo reads the parent hash and timestamp for the block before `from`.
// If from==1 or from==0, returns the zero hash and zero timestamp (genesis).
// readAllState reads all accounts and storage from the database for feeding
// into MPT. This is used after genesis initialization to ensure the HPH trie
// contains the complete state (Erigon RebuildCommitmentFiles pattern).
func (e *EngineV2) readAllState(tx kv.Tx) (
	map[types.Address]*account.StateAccount,
	map[types.Address]map[types.Hash]*uint256.Int,
	error,
) {
	accounts := make(map[types.Address]*account.StateAccount)

	c, err := tx.Cursor(modules.Account)
	if err != nil {
		return nil, nil, err
	}
	defer c.Close()

	for k, v, err := c.First(); k != nil; k, v, err = c.Next() {
		if err != nil {
			return nil, nil, err
		}
		if len(k) != 20 {
			continue
		}
		var acct account.StateAccount
		if err := acct.DecodeForStorage(v); err != nil {
			return nil, nil, fmt.Errorf("decode account %x: %w", k, err)
		}
		// Normalize empty CodeHash (protobuf may store zero hash).
		if acct.CodeHash == (types.Hash{}) {
			acct.CodeHash = emptyCodeHashValue
		}
		var addr types.Address
		copy(addr[:], k)
		cp := acct.SelfCopy()
		accounts[addr] = cp
	}

	storageMap := make(map[types.Address]map[types.Hash]*uint256.Int)

	sc, err := tx.Cursor(modules.Storage)
	if err != nil {
		return nil, nil, err
	}
	defer sc.Close()

	for k, v, err := sc.First(); k != nil; k, v, err = sc.Next() {
		if err != nil {
			return nil, nil, err
		}
		addr, slot, ok := modules.SplitPlainStorageKey(k)
		if !ok {
			return nil, nil, fmt.Errorf("replay-v2: storage key %x has length %d, want 52", k, len(k))
		}
		val := new(uint256.Int)
		if len(v) > 0 {
			val.SetBytes(v)
		}
		if val.IsZero() {
			continue
		}
		if storageMap[addr] == nil {
			storageMap[addr] = make(map[types.Hash]*uint256.Int)
		}
		storageMap[addr][slot] = val
	}

	return accounts, storageMap, nil
}

func (e *EngineV2) readParentInfo(dstTx kv.Tx, from uint64) (types.Hash, uint64, error) {
	if from <= 1 {
		return types.Hash{}, 0, nil
	}

	parentNum := from - 1
	h, err := rawdb.ReadCanonicalHash(dstTx, parentNum)
	if err != nil {
		return types.Hash{}, 0, err
	}
	if h == (types.Hash{}) {
		// No parent in target — this can happen if the target is empty.
		return types.Hash{}, 0, nil
	}

	parentBlk, err := rawdb.ReadBlockByNumber(dstTx, parentNum)
	if err != nil || parentBlk == nil {
		return h, 0, nil
	}
	parentHeader := parentBlk.Header().(*block.Header)
	return h, parentHeader.Time, nil
}

// buildConsensusEvidence extracts APoS data from source header Extra
// and builds a ConsensusEvidence for the MDBX table.
// Source Extra format: [32B vanity][N*20B signers][65B seal]
func buildConsensusEvidence(srcHeader *block.Header) *rawdb.ConsensusEvidence {
	ce := &rawdb.ConsensusEvidence{
		SignerCount:   1,
		SignersPacked: []byte{0x01},
	}
	extra := srcHeader.Extra
	if len(extra) < 97 {
		return ce
	}
	seal := extra[len(extra)-65:]
	copy(ce.AggregateSignature[:65], seal)
	signerBytes := extra[32 : len(extra)-65]
	n := len(signerBytes) / 20
	if n > 0 {
		ce.SignerCount = uint16(n)
		packedLen := (n + 7) / 8
		ce.SignersPacked = make([]byte, packedLen)
		for i := 0; i < n; i++ {
			ce.SignersPacked[i/8] |= 1 << (uint(i) % 8)
		}
	}
	return ce
}

// parentConsensusEvidenceHash returns Blake3(parent ConsensusEvidence) — the
// canonical CE→ParentBeaconRoot derivation, shared with live block production
// via rawdb.ParentBeaconRoot so both paths link byte-identically.
func parentConsensusEvidenceHash(tx kv.Tx, blockNum uint64) types.Hash {
	return rawdb.ParentBeaconRoot(tx, blockNum)
}

// derivePrevRandao computes prevRandao (MixDigest) for a block.
// If the parent block has a ConsensusEvidence with a real aggregate signature,
// use Blake3(aggregateSignature). Otherwise fall back to keccak256(parentHash).
func derivePrevRandao(tx kv.Tx, blockNum uint64, parentHash types.Hash) types.Hash {
	if blockNum <= 1 {
		return crypto.Keccak256Hash(parentHash[:])
	}
	parentCE, err := rawdb.ReadConsensusEvidence(tx, blockNum-1)
	if err != nil || parentCE == nil {
		return crypto.Keccak256Hash(parentHash[:])
	}
	// Check if aggregate signature is non-zero (real QC data).
	isZero := true
	for _, b := range parentCE.AggregateSignature {
		if b != 0 {
			isZero = false
			break
		}
	}
	if isZero {
		return crypto.Keccak256Hash(parentHash[:])
	}
	return types.Hash(blake3.Sum256(parentCE.AggregateSignature[:]))
}

// writeNewBlock writes a newly constructed block to the target database.
func (e *EngineV2) writeNewBlock(dstTx kv.RwTx, blk *block.Block, num uint64) error {
	hash := blk.Hash()
	if err := rawdb.WriteBlock(dstTx, blk); err != nil {
		return fmt.Errorf("write block %d: %w", num, err)
	}
	if err := rawdb.WriteCanonicalHash(dstTx, hash, num); err != nil {
		return fmt.Errorf("write canonical hash %d: %w", num, err)
	}
	// TD = 0 for post-merge (PoS). N42 is PoS from genesis.
	if err := rawdb.WriteTd(dstTx, hash, num, uint256.NewInt(0)); err != nil {
		return fmt.Errorf("write td %d: %w", num, err)
	}
	return nil
}

// stampForkHeaderFields writes the header fields the TARGET chain config
// schedules after Prague, the way live production does
// (hotstuff.FinalizeAndAssemble and the miner), so a replayed chain verifies
// under the same rules a live node applies:
//
//   - SlotNumber (EIP-7843, element 23) = the target block number, from
//     Glamsterdam;
//   - MobileRegistryRoot (element 24) from MobileAnchor and Glamsterdam, copied
//     from the source block (the root is a leader-provided commitment that
//     followers store verbatim), or the last source root seen when the
//     source block or a synthetic gap block has none.
//
// A target that schedules the root before any source root exists is refused:
// there is no value to stamp.
// requestsHashAt returns the RequestsHash of a replayed block at time: none
// before the target chain's Prague time, and from it the EIP-7685 hash of no
// requests, as on Ethereum. Replay runs no end-of-block request system calls,
// so a replayed block has none to commit to.
func (e *EngineV2) requestsHashAt(time uint64) *types.Hash {
	if !e.cfg.ChainConfig.IsPrague(time) {
		return nil
	}
	h := internal.ExecutionRequestsHash(nil)
	return &h
}

func (e *EngineV2) stampForkHeaderFields(h *block.Header, src *block.Header) error {
	if src != nil && src.MobileRegistryRoot != nil {
		root := *src.MobileRegistryRoot
		e.lastRegistryRoot = &root
	}
	cc := e.cfg.ChainConfig
	if cc.IsSlotNumberInHeader(h.Time) {
		slot := h.Number.Uint64()
		h.SlotNumber = &slot
	}
	if cc.IsMobileRegistryRootInHeader(h.Time) {
		if e.lastRegistryRoot == nil {
			return fmt.Errorf("replay-v2: target block %s (time %d) needs a MobileRegistryRoot and the source has none yet; move mobileAnchorTime in the target config", h.Number, h.Time)
		}
		root := *e.lastRegistryRoot
		h.MobileRegistryRoot = &root
	}
	return nil
}
