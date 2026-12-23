// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"fmt"

	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// checkPerfFrameLogSync refuses N42_FRAME_LOG_SYNC on a Profile-1 genesis or
// chain id 94 (same rule as checkPerfS2Config).
func checkPerfFrameLogSync(config *params.ChainConfig) error {
	if reduced, _ := rawdb.FrameLogSyncReduced(); !reduced || config == nil {
		return nil
	}
	if config.IsProfile1() {
		return fmt.Errorf("%s is set on a Profile-1 genesis: perf-only switch refused", rawdb.EnvFrameLogSync)
	}
	if config.ChainID != nil && config.ChainID.Uint64() == 94 {
		return fmt.Errorf("%s is set on chain id 94: perf-only switch refused", rawdb.EnvFrameLogSync)
	}
	return nil
}

// checkPerfFrameLogGroup refuses N42_FRAME_LOG_GROUP in the same places. The
// switch keeps the log's promises, but no crash of a real node has shown it.
func checkPerfFrameLogGroup(config *params.ChainConfig) error {
	if !rawdb.FrameLogGroupOn() || config == nil {
		return nil
	}
	if config.IsProfile1() || config.ChainID != nil && config.ChainID.Uint64() == 94 {
		return fmt.Errorf("%s is set on a Profile-1 genesis or chain id 94: perf-only switch refused", rawdb.EnvFrameLogGroup)
	}
	return nil
}

// CheckPerfPacks refuses N42_QMDB_ENTRY_PACK and N42_CHANGESET_PACK in the
// same places: the snapshot tools do not read the packed forms. The node, the
// genesis writer and the replay call it before they write to a store.
func CheckPerfPacks(config *params.ChainConfig) error {
	if !qmdb.EntryPackOn() && !changeset.Packed() || config == nil {
		return nil
	}
	if config.IsProfile1() || config.ChainID != nil && config.ChainID.Uint64() == 94 {
		return fmt.Errorf("%s or %s is set on a Profile-1 genesis or chain id 94: perf-only switch refused", qmdb.EnvEntryPack, changeset.EnvPack)
	}
	return nil
}

// startPerfFrameLogSync logs the warning once at start.
func startPerfFrameLogSync() {
	if reduced, mode := rawdb.FrameLogSyncReduced(); reduced {
		log.Warn("RULE-BREAKING: not durable – bound only: N42_FRAME_LOG_SYNC="+mode+" weakens the frame log fdatasync; a crash can lose frame bodies of committed blocks", "mode", mode)
	}
}
