// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"fmt"

	"github.com/n42blockchain/N42/internal/frame"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/params"
)

// N42_PERF_S2_TRUST_SENDERS=1 (perf branches only, RULE-BREAKING): frames
// that carry a sender list (frame.TxTypeSendersFlag) from a gateway in
// N42_FRAME_GATEWAYS get that list as their senders, with no signature
// recovery (internal/frame/perf_s2.go). Never on a Profile-1 or chain 94
// node.

// checkPerfS2Config refuses S2 on a Profile-1 genesis or chain id 94.
func checkPerfS2Config(config *params.ChainConfig) error {
	if !frame.PerfS2TrustSenders() || config == nil {
		return nil
	}
	if config.IsProfile1() {
		return fmt.Errorf("%s is set on a Profile-1 genesis: perf-only switch refused", frame.EnvPerfS2TrustSenders)
	}
	if config.ChainID != nil && config.ChainID.Uint64() == 94 {
		return fmt.Errorf("%s is set on chain id 94: perf-only switch refused", frame.EnvPerfS2TrustSenders)
	}
	return nil
}

// startPerfS2 logs the S2 warning once at start.
func startPerfS2() {
	if !frame.PerfS2TrustSenders() {
		return
	}
	log.Warn("PERF S2: node trusts frame-supplied senders (no signature recovery) — perf only", "auditEvery", frame.PerfS2AuditEvery())
}
