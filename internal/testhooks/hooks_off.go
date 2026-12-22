// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build !testhooks

package testhooks

import (
	"fmt"
	"os"
	"strings"
	gosync "sync"

	"github.com/n42blockchain/N42/log"
)

// Enabled reports whether fault-injection hooks are compiled in.
const Enabled = false

// CheckStartup is called once at node start. A default (release) build has no
// hooks: a Profile-1 node refuses to start while an injector variable is set,
// and any other chain logs that the variable is ignored (AM41 item 3).
func CheckStartup(chainID uint64, profile1 bool, environ []string) error {
	set := InjectorEnv(environ)
	if len(set) == 0 {
		return nil
	}
	if profile1 || chainID == ProductionChainID {
		return fmt.Errorf("profile-1 chain: fault-injection variables need a binary built with -tags testhooks and are refused here (AM41); unset: %s",
			strings.Join(set, ", "))
	}
	log.Warn("fault-injection variables are ignored: binary built without -tags testhooks (AM41)",
		"chainId", chainID, "ignored", strings.Join(set, ","))
	return nil
}

var warnOnce gosync.Map

// ignored logs, once per variable, that an injector set in the environment
// is not honoured by this build. It covers binaries that never call
// CheckStartup (eth-el, import).
func ignored(name string) {
	if os.Getenv(name) == "" {
		return
	}
	if _, dup := warnOnce.LoadOrStore(name, true); !dup {
		log.Warn("fault-injection variable ignored: binary built without -tags testhooks (AM41)", "var", name)
	}
}

// SyncRangeServeOff is always false in a default build.
func SyncRangeServeOff(uint64) bool { ignored(EnvSyncRangeServe); return false }

// NoCommit is always false in a default build.
func NoCommit(uint64) bool { ignored(EnvNoCommit); return false }

// SetHeadAllowed reports whether debug_setHead may rewind the chain. A
// release build refuses it on every Profile-1 chain: a rewind below the
// committed head can break a validator's own lock and AM35 durability.
// Other chains keep serving it.
func SetHeadAllowed(chainID uint64, profile1 bool) error {
	if profile1 || chainID == ProductionChainID {
		return errSetHeadRelease
	}
	return nil
}
