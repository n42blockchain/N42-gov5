// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build testhooks

package testhooks

import (
	"os"
	"strings"

	"github.com/n42blockchain/N42/log"
)

// Enabled reports whether fault-injection hooks are compiled in.
const Enabled = true

// CheckStartup is called once at node start. A testhooks build refuses to
// start on the production chain id while an injector variable is set, and
// otherwise names itself in the log so a gate record can name the test binary.
func CheckStartup(chainID uint64, profile1 bool, environ []string) error {
	set := InjectorEnv(environ)
	if len(set) > 0 && chainID == ProductionChainID {
		return refusedOnProduction(set)
	}
	log.Warn("testhooks build: fault-injection hooks are compiled in; not a release binary (AM41)",
		"chainId", chainID, "profile1", profile1, "injectors", strings.Join(set, ","))
	return nil
}

// SyncRangeServeOff reports whether range serving is switched off
// (N42_SYNC_RANGE_SERVE=off) on chainID. Never on the production chain id.
func SyncRangeServeOff(chainID uint64) bool {
	return chainAdmitted(chainID) && os.Getenv(EnvSyncRangeServe) == "off"
}

// NoCommit reports whether the Engine-API executor rejects and rolls back a
// matching payload (N42_NOCOMMIT=1) on chainID. Never on the production chain id.
func NoCommit(chainID uint64) bool {
	return chainAdmitted(chainID) && os.Getenv(EnvNoCommit) == "1"
}

// SetHeadAllowed reports whether debug_setHead may rewind the chain. A
// testhooks build serves it on a Profile-1 test chain, never on chain 1144
// (or on a Profile-1 chain whose id is unknown).
func SetHeadAllowed(chainID uint64, profile1 bool) error {
	if chainID == ProductionChainID || (profile1 && !chainAdmitted(chainID)) {
		return errSetHeadProduction
	}
	return nil
}
