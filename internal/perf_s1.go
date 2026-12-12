// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"fmt"
	"os"

	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// N42_PERF_S1_NOFRAMES=1 (perf branches only, RULE-BREAKING): node0 is the
// fixed leader and the executor and the only node that receives frames; a
// light node (N42_E1_SOURCE) votes and imports without holding them. The
// availability check keeps the parent, static header, TxHash == hash of the
// frame-hash list and lagged-result checks, and drops the frame hold, pull
// and gas sum; the import skips the frame resolve and the frames-ahead
// write; the block write stores the hash list only. Data availability is
// not checked. Never on a Profile-1 or chain 94 node.
var perfS1NoFrames = os.Getenv("N42_PERF_S1_NOFRAMES") == "1"

// SetPerfS1ForTest switches N42_PERF_S1_NOFRAMES and returns the restore.
func SetPerfS1ForTest(on bool) func() {
	prev := perfS1NoFrames
	perfS1NoFrames = on
	return func() { perfS1NoFrames = prev }
}

// perfS1NoFrames reports whether S1 applies to this chain: the env is set
// and the node is light.
func (bc *BlockChain) perfS1NoFrames() bool { return perfS1NoFrames && bc.E1Light() }

// checkPerfS1Config refuses S1 on a Profile-1 genesis or chain id 94.
func checkPerfS1Config(config *params.ChainConfig) error {
	if !perfS1NoFrames || config == nil {
		return nil
	}
	if config.IsProfile1() {
		return fmt.Errorf("N42_PERF_S1_NOFRAMES is set on a Profile-1 genesis: perf-only switch refused")
	}
	if config.ChainID != nil && config.ChainID.Uint64() == 94 {
		return fmt.Errorf("N42_PERF_S1_NOFRAMES is set on chain id 94: perf-only switch refused")
	}
	return nil
}

// startPerfS1 logs the warning and arms the frame-body write skip.
func (bc *BlockChain) startPerfS1() {
	if !bc.perfS1NoFrames() {
		return
	}
	log.Warn("PERF S1: light node votes without frames (no availability) — perf only")
	rawdb.SetSkipFrameData(true)
}
