// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// A qmdb replay with VerifyPlainQMDB checks plain state against the tree at
// the end of the run: a consistent target passes, and a plain row the tree
// does not hold fails the check.
func TestEngineV2_Run_VerifyPlainQMDB(t *testing.T) {
	src := rpTBuildSourceChain(t, 3)
	cfg := DefaultConfigV2()
	cfg.SourcePath = src.Dir
	cfg.TargetPath = t.TempDir()
	cfg.ChainConfig = src.Config
	cfg.ChainName = "rpT_does_not_exist"
	cfg.FillGaps = false
	cfg.SnapshotAtEnd = false
	cfg.AutoTopup = true
	cfg.TreeType = "qmdb"
	cfg.VerifyPlainQMDB = true

	e, err := NewEngineV2(cfg)
	require.NoError(t, err)
	defer e.Close()
	_, err = e.Run(context.Background())
	require.NoError(t, err, "a consistent qmdb target must pass the end-of-run check")

	// A slot only plain state holds: the replay-v2 profile-1 defect's shape.
	addr, slot := types.HexToAddress("0xdead"), types.HexToHash("0x01")
	require.NoError(t, e.dstDB.Update(context.Background(), func(tx kv.RwTx) error {
		return tx.Put(modules.Storage, modules.PlainGenerateCompositeStorageKey(addr[:], slot[:]), []byte{0x11})
	}))
	err = e.verifyPlainQMDB(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "1 plain rows without a QMDB leaf")
}
