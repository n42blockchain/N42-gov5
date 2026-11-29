// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

// Package testhooks holds every fault-injection hook of the node (standard
// amendment AM41). A hook makes the node deviate from the protocol on
// purpose, so a release binary must not contain one: the hooks are compiled
// in only with the Go build tag `testhooks` (hooks_on.go). The default build
// (hooks_off.go) keeps inert stubs that report the hook as off; a Profile-1
// node built that way refuses to start while an injector variable is set,
// and any other chain logs that the variable is ignored.
//
// In a testhooks build the runtime gate never admits ProductionChainID:
// injection rounds run on a genesis with the shared test chain id 4242.
// debug_setHead on a Profile-1 chain is gated the same way (SetHeadAllowed).
package testhooks

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ProductionChainID is the Profile-1 production chain id (standard section
// 5). No testnet reuses it, so a hook never fires on it, in any build.
const ProductionChainID uint64 = 1144

// Injector environment variables.
const (
	// EnvSyncRangeServe=off leaves range sync (/rpc/bodies_by_range/1, /2)
	// and commit_qc/1 unregistered, so peers must sync from another client
	// (mixed-client server tests).
	EnvSyncRangeServe = "N42_SYNC_RANGE_SERVE"
	// EnvNoCommit=1 makes the Engine-API payload executor report a payload
	// whose root matched as invalid ("nocommit test") and roll it back.
	EnvNoCommit = "N42_NOCOMMIT"
)

// injectorEnv lists every injector variable; a non-empty value counts as set.
var injectorEnv = []string{EnvSyncRangeServe, EnvNoCommit}

// InjectorEnv returns, sorted, the injector variables set (non-empty) in
// environ ("KEY=VALUE" entries, as os.Environ returns).
func InjectorEnv(environ []string) []string {
	known := make(map[string]bool, len(injectorEnv))
	for _, k := range injectorEnv {
		known[k] = true
	}
	var out []string
	for _, kv := range environ {
		key, value, _ := strings.Cut(kv, "=")
		if known[key] && strings.TrimSpace(value) != "" {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

// chainAdmitted is the runtime gate shared by every hook of a testhooks
// build: an unknown chain id (0) or the production id never admits a hook.
func chainAdmitted(chainID uint64) bool {
	return chainID != 0 && chainID != ProductionChainID
}

var (
	errSetHeadRelease    = errors.New("debug_setHead is refused on a Profile-1 chain: a rewind below the committed head breaks the validator's lock and AM35 durability; it needs a binary built with -tags testhooks on a test chain id (AM41)")
	errSetHeadProduction = fmt.Errorf("debug_setHead is never served on chain id %d, the Profile-1 production chain (AM41)", ProductionChainID)
)

func refusedOnProduction(set []string) error {
	return fmt.Errorf("chain id %d is the Profile-1 production chain: fault injection is never admitted on it (AM41); unset: %s",
		ProductionChainID, strings.Join(set, ", "))
}
