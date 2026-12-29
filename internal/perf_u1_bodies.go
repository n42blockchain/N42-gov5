// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// N42_PERF_U1_BODIES=1 (perf branches only, default off) is the voter of table
// U1-B: a light node (N42_E1_SOURCE) votes on a block only after the block
// itself and every frame it names are durable in its frame store. The
// availability check has compared the frame list with the header's transactions
// root and holds each frame under its own hash by then. The check passes only
// after the sync, so both votes wait for it. params.CheckPerfOnlyEnv refuses
// the switch on a Profile-1 genesis and on chain id 94.
var perfU1Bodies = os.Getenv("N42_PERF_U1_BODIES") == "1"

// SetPerfU1BodiesForTest switches N42_PERF_U1_BODIES and returns the restore.
func SetPerfU1BodiesForTest(on bool) func() {
	prev := perfU1Bodies
	perfU1Bodies = on
	return func() { perfU1Bodies = prev }
}

// u1BodiesSynced counts the checks that passed after their block was synced.
var u1BodiesSynced atomic.Uint64

// checkPerfU1Config refuses the settings under which the label would be false.
func checkPerfU1Config(config *params.ChainConfig) error {
	if !perfU1Bodies {
		return nil
	}
	if params.PerfRestrictedChain(config) {
		return errors.New("N42_PERF_U1_BODIES is set on a Profile-1 genesis or chain id 94: perf-only switch refused")
	}
	if perfS1NoFrames {
		return errors.New("N42_PERF_U1_BODIES needs the frames that N42_PERF_S1_NOFRAMES drops")
	}
	if reduced, mode := rawdb.FrameLogSyncReduced(); reduced {
		return fmt.Errorf("N42_PERF_U1_BODIES needs a synced frame log, %s is %q", rawdb.EnvFrameLogSync, mode)
	}
	if v := os.Getenv("N42_FRAME_DB_SYNC"); v != "" {
		return fmt.Errorf("N42_PERF_U1_BODIES needs a synced frame store, N42_FRAME_DB_SYNC is %q", v)
	}
	if !block.VoteOnAvailability() {
		return errors.New("N42_PERF_U1_BODIES needs N42_VOTE_ON_AVAILABILITY=1")
	}
	return nil
}

// syncU1Body returns once b and its frames are durable. The write is the
// ahead writer's, so the import finds it and stores no second copy.
func (bc *BlockChain) syncU1Body(b *block.Block) error {
	t0 := time.Now()
	n := b.Number64().Uint64()
	var committed uint64
	if c := bc.currentBlock.Load(); c != nil && c.Number64() != nil {
		committed = c.Number64().Uint64()
	}
	if n <= committed {
		return fmt.Errorf("availability: block %d is not above the committed height %d", n, committed)
	}
	e := bc.e1Ahead.queue(bc, []*lagQueued{{blk: b}}, committed)[b.Hash()]
	if e == nil {
		return fmt.Errorf("availability: block %d has no frame store write", n)
	}
	ctx := bc.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-e.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if e.err != nil {
		bc.e1Ahead.take(b.Hash()) // the next check writes again
		return fmt.Errorf("availability: block %d not synced: %w", n, e.err)
	}
	size := 0
	for _, raw := range e.raws {
		size += len(raw)
	}
	log.Info("PERF U1: block synced before the vote", "n", n, "hash", b.Hash().Hex(), "records", len(e.raws), "bytes", size,
		"waitUs", time.Since(t0).Microseconds(), "ioUs", e.times.IO.Microseconds(), "batchBlocks", e.batchBlocks,
		"count", u1BodiesSynced.Add(1), "tUs", time.Now().UnixMicro())
	return nil
}
