// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// logPerfSwitches names the bench switches as the packages that use them hold
// them, not as the environment spells them: the label of a bench leg is
// checked against this line.
func logPerfSwitches() {
	foldWorkers, foldBehind := internal.HistoryFoldSettings()
	log.Info("perf switches in effect",
		"rotorMapFix", hotstuff.RotorMapFixOn(),
		"entryPack", qmdb.EntryPackOn(),
		"changesetPack", changeset.Packed(),
		"historyFoldWorkers", foldWorkers, "historyFoldBehindMax", foldBehind,
		"prepMarkLive", state.PrepMarkLiveOn(), "prepFromHoist", state.PrepFromHoistOn(), "hoistSortWorkers", state.HoistSortWorkers(), "hoistLookupWorkers", state.HoistLookupWorkers(),
		"prehookCreditIndex", state.PrehookCreditIndexOn(),
		"qflushReady", internal.LagWriteQFlushReady(),
		"shardDeact", qmdb.ShardDeactWorkers, "shardFold", qmdb.ShardFoldWorkers,
		"shardWindow", qmdb.ShardWindowWorkers, "captureWorkers", qmdb.CaptureWorkers, "packDelOnce", qmdb.PackDelOnceOn(), "rootOpsWorkers", commitment.RootOpsWorkers())
}
