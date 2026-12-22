// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"fmt"

	"github.com/n42blockchain/N42/internal/txtailcap"
	"github.com/n42blockchain/N42/params"
)

// checkPerfTxTailCap refuses N42_TXINDEX_TAIL_MAX_TX on a Profile-1 genesis or
// chain id 94 (same rule as checkPerfS2Config).
func checkPerfTxTailCap(config *params.ChainConfig) error {
	if n, _ := txtailcap.MaxTxFromEnv(); n == 0 || config == nil {
		return nil
	}
	if config.IsProfile1() {
		return fmt.Errorf("%s is set on a Profile-1 genesis: perf-only switch refused", txtailcap.EnvMaxTx)
	}
	if config.ChainID != nil && config.ChainID.Uint64() == 94 {
		return fmt.Errorf("%s is set on chain id 94: perf-only switch refused", txtailcap.EnvMaxTx)
	}
	return nil
}
