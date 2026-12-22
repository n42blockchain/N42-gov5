// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"fmt"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/params"
)

// checkK1PipelineConfig refuses N42_K1_PIPELINE on a Profile-1 genesis or
// chain id 94 (same rule as checkPerfS2Config), whether or not the switch
// would act at the configured depth.
func checkK1PipelineConfig(config *params.ChainConfig) error {
	if !block.K1PipelineRequested() || config == nil {
		return nil
	}
	if config.IsProfile1() {
		return fmt.Errorf("%s is set on a Profile-1 genesis: perf-only switch refused", block.EnvK1Pipeline)
	}
	if config.ChainID != nil && config.ChainID.Uint64() == 94 {
		return fmt.Errorf("%s is set on chain id 94: perf-only switch refused", block.EnvK1Pipeline)
	}
	return nil
}
