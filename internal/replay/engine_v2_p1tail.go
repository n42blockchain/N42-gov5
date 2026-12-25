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
// the bundle of H itself. It stages the state of H (JSONL, portable QMDB
// snapshot, header and block H) in <target>/p1-tail-bundle-<H>/, then
// appends one empty "tail" block H+1 exactly as a gap block (no source
// block, the next slot on the genesis grid, block-start system calls and
// rewards), sealed and committed by the replay's sealer, and persisted the
// way a batch ends (continuation consensus state locked on QC(H+1),
// history, head pointers, QMDB applied marker and forest, replay chain
// head), together with the tail marker (QMDBMeta "p1_tail"). The bundle is
// then completed from the stage with header(H+1) and QC(H+1).
//
// The keys sign view H+1 exactly once per target. With the marker present
// replay v2 refuses every run that would append a block (source blocks
// left to replay, --p1-extend), and --p1-tail-bundle only completes the
// recorded stage again, into an empty directory: same bytes, nothing
// signed. A failed export is retried that way.

package replay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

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

// p1TailKey (QMDBMeta) is the tail marker (p1TailMarker JSON), written in
// the transaction that commits the tail block. A target that holds it is
// never signed on again by replay v2.
var p1TailKey = []byte("p1_tail")

// p1TailMarker records the tail block and the pivot its bundle is of, and
// the stage directory (relative to the target) holding the pivot's state.
type p1TailMarker struct {
	Pivot     uint64     `json:"pivot"`
	PivotHash types.Hash `json:"pivotHash"`
	Tail      uint64     `json:"tail"`
	TailHash  types.Hash `json:"tailHash"`
	Stage     string     `json:"stage"`
}

// p1ReadTailMarker returns the target's tail marker, nil when it has none.
func p1ReadTailMarker(tx kv.Getter) (*p1TailMarker, error) {
	v, err := tx.GetOne(modules.QMDBMeta, p1TailKey)
	if err != nil || len(v) == 0 {
		return nil, err
	}
	m := new(p1TailMarker)
	if err := json.Unmarshal(v, m); err != nil {
		return nil, fmt.Errorf("tail marker %q: %w", p1TailKey, err)
	}
	return m, nil
}

// p1TailRefuseSigning refuses a run that would sign or append a block on a
// tailed target: one with source blocks left to replay (replay or repair,
// any --to above the checkpoint) or --p1-extend.
func (e *EngineV2) p1TailRefuseSigning(ctx context.Context, replays bool) error {
	var m *p1TailMarker
	if err := e.dstDB.View(ctx, func(tx kv.Tx) error {
		var err error
		m, err = p1ReadTailMarker(tx)
		return err
	}); err != nil {
		return err
	}
	if m == nil {
		return nil
	}
	what := ""
	switch {
	case e.cfg.Profile1Extend:
		what = "--p1-extend"
	case replays:
		what = fmt.Sprintf("replaying source blocks up to --to %d", e.cfg.ToBlock)
	default:
		return nil
	}
	return fmt.Errorf("the target ends in the tail block %d %x of the snapshot bundle of pivot %d (QMDBMeta %q): %s would sign block %d with the same keys; refused (re-export with --p1-tail-bundle only)",
		m.Tail, m.TailHash, m.Pivot, p1TailKey, what, m.Tail+1)
}

// p1TailBundle writes the bundle of the replay head H into
// cfg.Profile1TailBundle. On an untailed target it stages the state of H in
// the target directory, appends and commits the tail block H+1 with the
// tail marker, then completes the bundle from the stage. On a tailed target
// it signs nothing: it completes the bundle from the recorded stage again,
// which yields the same bytes (same stage, same header(H+1) and QC(H+1)).
func (e *EngineV2) p1TailBundle(ctx context.Context) (*snapshotjoin.Manifest, error) {
	dir := e.cfg.Profile1TailBundle
	opts := snapshotjoin.ExportOptions{ChainID: e.cfg.ChainConfig.ChainID.Uint64(), Logger: e.log}
	var marker *p1TailMarker
	var head uint64
	if err := e.dstDB.View(ctx, func(tx kv.Tx) error {
		var err error
		marker, err = p1ReadTailMarker(tx)
		head = p1xMetaU64(tx, "replay_chain_head")
		return err
	}); err != nil {
		return nil, err
	}
	if err := snapshotjoin.CheckExportDir(dir); err != nil {
		return nil, fmt.Errorf("--p1-tail-bundle: %w", err)
	}
	if marker != nil {
		if head != marker.Tail {
			return nil, fmt.Errorf("--p1-tail-bundle: the target head %d is not the recorded tail block %d", head, marker.Tail)
		}
		stage := filepath.Join(e.cfg.TargetPath, marker.Stage)
		st, err := snapshotjoin.ReadStagedState(stage)
		if err != nil {
			return nil, fmt.Errorf("--p1-tail-bundle: the target is tailed (QMDBMeta %q, pivot %d, tail %d) but its staged pivot state is unusable, and a new tail is never signed: %w", p1TailKey, marker.Pivot, marker.Tail, err)
		}
		if st.PivotNumber != marker.Pivot || st.PivotHash != marker.PivotHash {
			return nil, fmt.Errorf("--p1-tail-bundle: the stage %s holds pivot %d %x, the tail marker names %d %x", stage, st.PivotNumber, st.PivotHash, marker.Pivot, marker.PivotHash)
		}
		// The stage was made for one format; its bundle has that one.
		opts.Format = st.Format
		m, err := snapshotjoin.FinishBundle(ctx, e.dstDB, stage, dir, opts)
		if err != nil {
			return nil, fmt.Errorf("--p1-tail-bundle: re-export of pivot %d from the stage %s: %w", marker.Pivot, stage, err)
		}
		e.p1TailLog(dir, m, marker)
		return m, nil
	}

	// The stage of H; any earlier one is unreferenced (no marker).
	name := fmt.Sprintf("p1-tail-bundle-%d", head)
	stage := filepath.Join(e.cfg.TargetPath, name)
	if err := os.RemoveAll(stage); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(stage, 0o755); err != nil {
		return nil, err
	}
	st, err := snapshotjoin.StageState(ctx, e.dstDB, stage, opts)
	if err != nil {
		return nil, fmt.Errorf("--p1-tail-bundle: stage the state of %d: %w", head, err)
	}
	// StageState synced the stage's files and its own directory; the stage's
	// entry in the target directory must be durable too before the tail
	// commits, or a power loss could keep the tail (and its marker) but lose
	// the stage, and the bundle of the pivot could never be exported.
	if err := snapshotjoin.SyncDir(e.cfg.TargetPath); err != nil {
		return nil, fmt.Errorf("--p1-tail-bundle: sync %s: %w", e.cfg.TargetPath, err)
	}
	marker = &p1TailMarker{Pivot: st.PivotNumber, PivotHash: st.PivotHash, Stage: name}
	if marker.Tail, marker.TailHash, err = e.p1WriteTail(ctx, marker); err != nil {
		return nil, fmt.Errorf("--p1-tail-bundle: tail block: %w", err)
	}
	m, err := snapshotjoin.FinishBundle(ctx, e.dstDB, stage, dir, opts)
	if err != nil {
		return nil, fmt.Errorf("--p1-tail-bundle: the tail block %d %x is committed but the bundle export failed (retry with --p1-tail-bundle and an empty directory; it re-exports pivot %d from %s): %w",
			marker.Tail, marker.TailHash, marker.Pivot, stage, err)
	}
	e.p1TailLog(dir, m, marker)
	return m, nil
}

func (e *EngineV2) p1TailLog(dir string, m *snapshotjoin.Manifest, t *p1TailMarker) {
	e.log.Info("profile-1 tail bundle written", "dir", dir, "pivot", m.PivotNumber, "pivotHash", m.PivotHash,
		"postStateRoot", m.PostStateRoot, "anchorBlock", m.AnchorNumber, "anchorView", m.AnchorQCView,
		"anchorLow", m.AnchorLow, "accounts", m.Accounts, "storageSlots", m.StorageSlots, "liveLeaves", m.LiveLeaves, "emptyAccounts", m.EmptyAccounts, "emptyAccountsWithStorage", m.EmptyWithStorage, "retainedEmpty", m.RetainedEmpty,
		"tailBlock", t.Tail, "tailHash", t.TailHash)
}

// p1WriteTail appends the tail block pivot+1 to the target in its own write
// transaction, with the tail marker, and commits it. The pivot must be the
// replay head and the QMDB applied block.
func (e *EngineV2) p1WriteTail(ctx context.Context, marker *p1TailMarker) (uint64, types.Hash, error) {
	pivot, pivotHash := marker.Pivot, marker.PivotHash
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
		marker.Tail, marker.TailHash = tail, tailHash
		enc, err := json.Marshal(marker)
		if err != nil {
			return err
		}
		return tx.Put(modules.QMDBMeta, p1TailKey, enc)
	})
	if err != nil {
		return 0, types.Hash{}, err
	}
	// The validator keys signed view tail (the CommitQC, every key; the
	// seal, the leader's): a node continuing with these keys must not vote
	// at or below it. Without a vote record it refuses a floor that is not
	// above the highest stored view, which is tail.
	e.log.Info("profile-1 tail block committed", "number", tail, "hash", tailHash,
		"commitQCView", e.p1LastQC.View, "highestSignedView", tail,
		"continuationView", tail+1, "minVoteFloor", tail+1,
		"bundleImportMinVoteFloor", hotstuff.CP1MinFloor(tail, hotstuff.EnterRuleForChain(e.cfg.ChainConfig)))
	return tail, tailHash, nil
}
