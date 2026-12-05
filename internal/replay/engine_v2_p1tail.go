// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile-1 tail bundle (--p1-tail-bundle). A snapshot bundle of pivot P
// needs header(P+1) (deferred execution depth 1: its Root is the state after
// P) and a commit QC reaching P+1 (snapshotjoin.ExportBundle). A replayed
// target ends at its head H with neither, so the bundle of H used to need
// live validators on a copy until H+1 was committed.
//
// With the option, once the run has committed its range, the engine exports
// the bundle of H itself: after the exporter has read the state of H, one
// empty "tail" block H+1 is appended to the target exactly as a gap block
// (no source block, the next slot on the genesis grid, block-start system
// calls and rewards), sealed and committed by the replay's sealer, and
// persisted the way a batch ends (continuation consensus state locked on
// QC(H+1), history, head pointers, QMDB applied marker and forest, replay
// chain head). The exporter then finds header(H+1) and QC(H+1) and writes
// the bundle with pivot H. The target's head is H+1 afterwards; a later
// resumed run continues after it as after any gap block.

package replay

import (
	"context"
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
)

// checkP1TailConfig refuses --p1-tail-bundle outside a plain profile-1 run.
func checkP1TailConfig(cfg *ConfigV2) error {
	if cfg.Profile1TailBundle == "" {
		return nil
	}
	if cfg.Profile1Genesis == nil || cfg.TreeType != "qmdb" {
		return errors.New("--p1-tail-bundle needs a profile-1 run (--p1-genesis, QMDB tree)")
	}
	if cfg.Profile1Extend {
		// A complete extension records the target head it ended at, and
		// later runs check the head against that record: a tail block
		// after it would make the record fail.
		return errors.New("--p1-tail-bundle cannot run with --p1-extend: the extension record names the head before the tail block; export from a separate run after the extension completes")
	}
	return snapshotjoin.CheckExportDir(cfg.Profile1TailBundle)
}

// p1TailCheckTarget refuses a target whose extension record would no longer
// match its head once the tail block is appended (p1CheckRecord).
func (e *EngineV2) p1TailCheckTarget(ctx context.Context) error {
	if e.cfg.Profile1TailBundle == "" {
		return nil
	}
	if e.p1ExtManifest != nil {
		return errors.New("--p1-tail-bundle: this run completes a profile-1 extension whose record names the head before the tail block")
	}
	return e.dstDB.View(ctx, func(tx kv.Tx) error {
		rec, err := p1ReadExtRecord(tx)
		if err != nil {
			return err
		}
		if rec != nil {
			return fmt.Errorf("--p1-tail-bundle: the target holds the record of extension %d..%d, which names the head before the tail block", rec.From+1, rec.To)
		}
		return nil
	})
}

// p1TailBundle appends the tail block and writes the bundle of the head
// before it into cfg.Profile1TailBundle.
func (e *EngineV2) p1TailBundle(ctx context.Context) (*snapshotjoin.Manifest, error) {
	dir := e.cfg.Profile1TailBundle
	var tailErr error
	var tailNumber uint64
	var tailHash types.Hash
	m, err := snapshotjoin.ExportBundle(ctx, e.dstDB, dir, snapshotjoin.ExportOptions{
		ChainID: e.cfg.ChainConfig.ChainID.Uint64(),
		Logger:  e.log,
		OnStateRead: func(pivot uint64, hash types.Hash) {
			tailNumber, tailHash, tailErr = e.p1WriteTail(ctx, pivot, hash)
		},
	})
	if tailErr != nil {
		return nil, fmt.Errorf("--p1-tail-bundle: tail block: %w", tailErr)
	}
	if err != nil {
		if tailNumber != 0 {
			return nil, fmt.Errorf("--p1-tail-bundle: the tail block %d %x is committed but the bundle export failed: %w", tailNumber, tailHash, err)
		}
		return nil, fmt.Errorf("--p1-tail-bundle: %w", err)
	}
	e.log.Info("profile-1 tail bundle written", "dir", dir, "pivot", m.PivotNumber, "pivotHash", m.PivotHash,
		"postStateRoot", m.PostStateRoot, "anchorBlock", m.AnchorNumber, "anchorView", m.AnchorQCView,
		"anchorLow", m.AnchorLow, "accounts", m.Accounts, "storageSlots", m.StorageSlots, "liveLeaves", m.LiveLeaves,
		"tailBlock", tailNumber, "tailHash", tailHash)
	return m, nil
}

// p1WriteTail appends the tail block head+1 to the target in its own write
// transaction and commits it. pivot and pivotHash are the head the exporter
// read; they must be the replay head and the QMDB applied block.
func (e *EngineV2) p1WriteTail(ctx context.Context, pivot uint64, pivotHash types.Hash) (uint64, types.Hash, error) {
	var tail uint64
	var tailHash types.Hash
	err := e.dstDB.Update(ctx, func(tx kv.RwTx) error {
		qmdbRC, err := e.qmdbBind(tx)
		if err != nil {
			return err
		}
		if err := e.p1Init(tx); err != nil {
			return err
		}
		head := p1xMetaU64(tx, "replay_chain_head")
		hash, err := rawdb.ReadCanonicalHash(tx, head)
		if err != nil {
			return err
		}
		if head != pivot || hash != pivotHash {
			return fmt.Errorf("the exporter read block %d %x, the replay head is %d %x", pivot, pivotHash, head, hash)
		}
		if n, h, ok, err := rawdb.ReadQMDBApplied(tx); err != nil || !ok || n != head || h != hash {
			return fmt.Errorf("the QMDB applied marker (%d %x, present %v, err %v) is not the replay head %d", n, h, ok, err, head)
		}
		if e.p1LastQC == nil || e.p1LastQC.BlockHash != hash {
			return fmt.Errorf("the sealer's last CommitQC does not name the head %d", head)
		}
		parent := rawdb.ReadHeader(tx, hash, head)
		if parent == nil {
			return fmt.Errorf("head header %d %x is absent", head, hash)
		}
		// The registry root a gap block carries: the last one seen. A run
		// that replayed nothing (or resumed) has seen none; the head carries
		// it.
		if e.lastRegistryRoot == nil && parent.MobileRegistryRoot != nil {
			root := *parent.MobileRegistryRoot
			e.lastRegistryRoot = &root
		}
		tail = head + 1
		histAgg := state.NewHistoryAggregator()
		// The next slot after the head's (SlotTime: the first grid slot
		// after the parent's that is not before srcTime).
		blk, err := e.p1Block(tx, histAgg, qmdbRC, tail, hash, nil, parent.Time+e.p1.interval)
		if err != nil {
			return err
		}
		tailHash = blk.Hash()
		// The end of a batch, for a batch of this one block.
		if err := e.p1Flush(tx); err != nil {
			return err
		}
		if err := e.p1ExtCheckFlush(tx); err != nil {
			return err
		}
		if err := histAgg.Flush(tx); err != nil {
			return fmt.Errorf("flush history aggregator: %w", err)
		}
		if err := writeHeadPointers(tx, tail, true); err != nil {
			return err
		}
		if err := writeReplayChainHead(tx, modules.QMDBMeta, tail); err != nil {
			return err
		}
		if _, err := flushQMDB(tx, qmdbRC, tail); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return 0, types.Hash{}, err
	}
	// The validator keys signed view tail (the CommitQC, every key; the
	// seal, the leader's): a node continuing with these keys must not vote
	// at or below it.
	e.log.Info("profile-1 tail block committed", "number", tail, "hash", tailHash,
		"commitQCView", e.p1LastQC.View, "highestSignedView", tail,
		"continuationView", tail+1, "minVoteFloor", tail,
		"bundleImportMinVoteFloor", hotstuff.CP1MinFloor(tail, hotstuff.EnterRuleForChain(e.cfg.ChainConfig)))
	return tail, tailHash, nil
}
