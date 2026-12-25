// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

func p1tOpen(t *testing.T, dir string) kv.RwDB {
	t.Helper()
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db, err := mdbx.NewMDBX(log2.New()).Path(dir).
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(1 * datasize.GB).Open(context.Background())
	require.NoError(t, err)
	return db
}

// TestP1TailBundle replays a small profile-1 range with --p1-tail-bundle:
// the run appends one tail block H+1 after its head H and writes the
// bundle of pivot H, anchored by QC(H+1), that a fresh datadir imports.
func TestP1TailBundle(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))

	// The same run without the option: its head is H.
	control := t.TempDir()
	_, err := env.run(t, p1xRun{dst: control, to: 6})
	require.NoError(t, err)
	h0 := p1xReadHead(t, control)
	H := h0.chainHead
	require.NotZero(t, H)

	target, bundle := t.TempDir(), filepath.Join(t.TempDir(), "bundle")
	_, err = env.run(t, p1xRun{dst: target, to: 6, tailBundle: bundle})
	require.NoError(t, err)
	h1 := p1xReadHead(t, target)
	require.Equal(t, H+1, h1.chainHead, "the target head is the tail block")
	require.Equal(t, h0.srcHeight, h1.srcHeight, "the tail block replays no source block")

	// The replay audit passes over the whole chain, tail block included.
	p1xAudit(t, target, env.g)

	b, err := snapshotjoin.ReadBundle(bundle, true)
	require.NoError(t, err)
	m := b.Manifest
	require.Equal(t, H, m.PivotNumber)
	require.Equal(t, h0.hash.Hex(), m.PivotHash, "blocks up to H are the run's without the option")
	require.Equal(t, H+1, m.AnchorNumber)
	require.Equal(t, H+1, m.AnchorQCView)
	require.Equal(t, h1.hash.Hex(), m.AnchorHash)

	anchor, err := snapshotjoin.DecodeAnchor(b.Anchor)
	require.NoError(t, err)
	require.Equal(t, h1.hash, anchor.QC.BlockHash)
	require.EqualValues(t, H+1, anchor.QC.View)
	next := new(block.Header)
	require.NoError(t, rlp.DecodeBytes(b.NextHeader, next))
	require.Equal(t, h1.hash, next.Hash())
	require.Equal(t, next.Root.Hex(), m.PostStateRoot, "post-state root is header(H+1).Root")
	require.Equal(t, h0.root, next.Root, "header(H+1).Root is the executed root of H")

	db := p1tOpen(t, filepath.Join(target, "chaindata"))
	var genesisHash types.Hash
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		genesisHash, _ = rawdb.ReadCanonicalHash(tx, 0)
		// The tail block has its executed result and the applied marker.
		_, ok, err := rawdb.ReadExecutedResult(tx, h1.hash)
		require.NoError(t, err)
		require.True(t, ok)
		n, h, ok, err := rawdb.ReadQMDBApplied(tx)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, H+1, n)
		require.Equal(t, h1.hash, types.Hash(h))
		require.Equal(t, h1.hash, rawdb.ReadHeadBlockHash(tx))
		require.Equal(t, H+1, p1xU64(tx, []byte("version")))
		// The continuation state: view H+2, locked and committed on QC(H+1).
		st, err := hotstuff.LoadConsensusState(tx)
		require.NoError(t, err)
		require.NotNil(t, st)
		require.EqualValues(t, H+2, st.View)
		require.Equal(t, h1.hash, st.LockedQC.BlockHash)
		require.EqualValues(t, H+1, st.LockedQC.View)
		require.Equal(t, h1.hash, st.LastCommittedQC.BlockHash)
		require.EqualValues(t, H+1, st.LastCommittedQC.View)
		head, err := hotstuff.LoadReplayHead(tx)
		require.NoError(t, err)
		require.NotNil(t, head, "the replay's mark")
		require.Equal(t, H+1, head.Number)
		require.Equal(t, st.LastCommittedQC, head.QC)
		id, err := snapshotjoin.IdentityFor(env.g.Config, genesisHash)
		require.NoError(t, err)
		require.NoError(t, id.VerifyQC(&st.LastCommittedQC))
		// A validator can start from this output with the number and the hash of its head.
		rule := hotstuff.EnterRuleForChain(env.g.Config)
		least := rule.VAT(h1.chainHead)
		require.NoError(t, hotstuff.CheckReplayStart(tx, hotstuff.NamedHead{Number: H + 1, Hash: h1.hash}, least, rule, id.VerifyQC))
		require.ErrorIs(t, hotstuff.CheckReplayStart(tx, hotstuff.NamedHead{Number: H + 1, Hash: h1.hash}, least-1, rule, id.VerifyQC), hotstuff.ErrReplayStart)
		require.ErrorIs(t, hotstuff.CheckReplayStart(tx, hotstuff.NamedHead{Number: H + 1, Hash: h0.hash}, least, rule, id.VerifyQC), hotstuff.ErrReplayStart)
		require.ErrorIs(t, hotstuff.CheckReplayStart(tx, hotstuff.NamedHead{Number: H, Hash: h1.hash}, least, rule, id.VerifyQC), hotstuff.ErrReplayStart)
		return nil
	}))
	db.Close()

	// A fresh datadir imports the bundle.
	fresh := p1tOpen(t, t.TempDir())
	defer fresh.Close()
	var res *snapshotjoin.Result
	require.NoError(t, fresh.Update(context.Background(), func(tx kv.RwTx) error {
		g, _, err := (&internal.GenesisBlock{GenesisConfig: env.g}).Write(tx)
		if err != nil {
			return err
		}
		require.Equal(t, genesisHash, g.Hash())
		if err := rawdb.WriteChainConfig(tx, g.Hash(), env.g.Config); err != nil {
			return err
		}
		res, err = snapshotjoin.Import(tx, env.g.Config, g.Hash(), bundle, nil)
		return err
	}))
	require.Equal(t, H, res.Pivot)
	require.Equal(t, H+1, res.AnchorNumber)
	// CP1 q: the highest view the keys signed is the tail's.
	require.Equal(t, H+1, res.FloorQ)
	t.Logf("pivot %d, tail %d, q %d, bundle import min vote floor %d", H, H+1, res.FloorQ,
		hotstuff.CP1MinFloor(res.FloorQ, hotstuff.EnterRuleForChain(env.g.Config)))

	// A second export into the same directory is refused before anything
	// is replayed.
	_, err = env.run(t, p1xRun{dst: target, to: 6, tailBundle: bundle})
	require.ErrorContains(t, err, "bundle files")

	// A rerun into a fresh directory signs nothing: the same bundle, byte
	// for byte, and the head stays H+1.
	bundle2 := filepath.Join(t.TempDir(), "bundle")
	_, err = env.run(t, p1xRun{dst: target, to: 6, tailBundle: bundle2})
	require.NoError(t, err)
	require.Equal(t, h1.hash, p1xReadHead(t, target).hash)
	require.Equal(t, H+1, p1xReadHead(t, target).chainHead)
	p1tSameBundle(t, bundle, bundle2)

	// Nothing appends a block to a tailed target.
	_, err = env.run(t, p1xRun{dst: target, to: 12})
	require.ErrorContains(t, err, "replaying source blocks up to --to 12 would sign block")
	_, err = env.run(t, p1xRun{dst: target, to: 12, extend: true, credits: []*P1AllocDelta{NewP1AllocDelta()}})
	require.ErrorContains(t, err, "--p1-extend would sign")
	_, err = env.run(t, p1xRun{dst: target, to: 6, extend: true})
	require.ErrorContains(t, err, "--p1-extend would sign")
	require.Equal(t, H+1, p1xReadHead(t, target).chainHead)
	p1xAudit(t, target, env.g)
}

// p1tSameBundle requires two bundle directories to hold the same files.
func p1tSameBundle(t *testing.T, a, b string) {
	t.Helper()
	for _, name := range []string{snapshotjoin.FileManifest, snapshotjoin.FileState, snapshotjoin.FileHeader, snapshotjoin.FileQMDB,
		snapshotjoin.FileNextHeader, snapshotjoin.FileAnchor, snapshotjoin.FileBlock} {
		x, err := os.ReadFile(filepath.Join(a, name))
		require.NoError(t, err)
		y, err := os.ReadFile(filepath.Join(b, name))
		require.NoError(t, err)
		require.Equal(t, x, y, name)
	}
}

// TestP1TailBundleRetryAfterExportFailure: the tail block commits, the
// export fails; a retry re-exports pivot H without a second tail block.
func TestP1TailBundleRetryAfterExportFailure(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	control := t.TempDir()
	_, err := env.run(t, p1xRun{dst: control, to: 6})
	require.NoError(t, err)
	H := p1xReadHead(t, control).chainHead

	target := t.TempDir()
	restore := snapshotjoin.SetExportBeforePublishForTest(func() error { return errors.New("injected export failure") })
	_, err = env.run(t, p1xRun{dst: target, to: 6, tailBundle: filepath.Join(t.TempDir(), "failed")})
	restore()
	require.ErrorContains(t, err, "injected export failure")
	require.ErrorContains(t, err, "is committed")
	h1 := p1xReadHead(t, target)
	require.Equal(t, H+1, h1.chainHead)

	bundle := filepath.Join(t.TempDir(), "bundle")
	_, err = env.run(t, p1xRun{dst: target, to: 6, tailBundle: bundle})
	require.NoError(t, err)
	require.Equal(t, h1.hash, p1xReadHead(t, target).hash, "exactly one tail block")
	b, err := snapshotjoin.ReadBundle(bundle, true)
	require.NoError(t, err)
	require.Equal(t, H, b.Manifest.PivotNumber)
	require.Equal(t, H+1, b.Manifest.AnchorNumber)
	require.Equal(t, h1.hash.Hex(), b.Manifest.AnchorHash)
	p1xAudit(t, target, env.g)

	// The same bundle as a run that never failed.
	clean, cleanBundle := t.TempDir(), filepath.Join(t.TempDir(), "bundle")
	_, err = env.run(t, p1xRun{dst: clean, to: 6, tailBundle: cleanBundle})
	require.NoError(t, err)
	p1tSameBundle(t, cleanBundle, bundle)
}

// TestP1TailBundleRefusals: the option needs a profile-1 run without
// --p1-extend.
func TestP1TailBundleRefusals(t *testing.T) {
	cfg := DefaultConfigV2()
	cfg.SourcePath, cfg.TargetPath = t.TempDir(), t.TempDir()
	cfg.TreeType = "qmdb"
	cfg.Profile1TailBundle = t.TempDir()
	cfg.LeafJournal = filepath.Join(t.TempDir(), "leaf.journal")
	cfg.LogFile = filepath.Join(t.TempDir(), "replay.log")
	_, err := NewEngineV2(cfg)
	require.ErrorContains(t, err, "needs a profile-1 run")
	// Refused before any output is opened.
	require.NoFileExists(t, cfg.LeafJournal)
	require.NoFileExists(t, cfg.LogFile)

	env := p1xNewEnv(t, p1xEth(1000))
	target := t.TempDir()
	_, err = env.run(t, p1xRun{dst: target, to: 6, extend: true, tailBundle: t.TempDir()})
	require.ErrorContains(t, err, "cannot run with --p1-extend")

	full := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(full, snapshotjoin.FileManifest), []byte("{}"), 0o644))
	_, err = env.run(t, p1xRun{dst: target, to: 6, tailBundle: full})
	require.ErrorContains(t, err, "bundle files")
}

// TestP1TailBundleDamagedStageNotLinked: a staged file that no longer
// matches the digest the stage recorded is refused before any staged file
// is linked into the bundle directory.
func TestP1TailBundleDamagedStageNotLinked(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	target := t.TempDir()
	_, err := env.run(t, p1xRun{dst: target, to: 6, tailBundle: filepath.Join(t.TempDir(), "first")})
	require.NoError(t, err)
	H := p1xReadHead(t, target).chainHead - 1

	stage := filepath.Join(target, fmt.Sprintf("p1-tail-bundle-%d", H))
	f, err := os.OpenFile(filepath.Join(stage, snapshotjoin.FileBlock), os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)
	_, err = f.Write([]byte{0x00})
	require.NoError(t, err)
	require.NoError(t, f.Close())

	bundle := filepath.Join(t.TempDir(), "bundle")
	_, err = env.run(t, p1xRun{dst: target, to: 6, tailBundle: bundle})
	require.ErrorContains(t, err, "damaged stage")
	for _, name := range []string{snapshotjoin.FileHeader, snapshotjoin.FileBlock, snapshotjoin.FileState, snapshotjoin.FileQMDB, snapshotjoin.FileManifest} {
		_, serr := os.Lstat(filepath.Join(bundle, name))
		require.True(t, os.IsNotExist(serr), "%s reached the bundle directory from a damaged stage", name)
	}
	require.Equal(t, H+1, p1xReadHead(t, target).chainHead, "no block appended")
}
