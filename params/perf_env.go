// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package params

import (
	"fmt"
	"slices"
	"strings"
)

// PerfRestrictedChainID is the production chain that perf-only switches are
// refused on whatever its genesis profile says.
const PerfRestrictedChainID = 94

// perfOnlyEnv are the switches of the throughput research line that change
// what a block or a vote means, or what is durable when: a node of a
// restricted chain (PerfRestrictedChain) refuses to start while one is set,
// whatever its value. The entry says what the switch changes. A switch that
// only makes the same result cheaper does not belong here.
var perfOnlyEnv = []string{
	"N42_VOTE_ON_AVAILABILITY",    // votes before the parent executed
	"N42_CANON_FOLD",              // the committed head is written by the block's own transaction
	"N42_CATCHUP_SKIP_APPLIED",    // when a committed block counts as missing here
	"N42_PIPELINE_PROPOSE",        // enters a view on the previous one's PrepareQC
	"N42_PROPOSAL_PUSH_GRACE_MS",  // when a Proposal follows its block's push
	"N42_COMMIT_JOURNAL_EARLY",    // when the Round 2 commitment is journalled
	"N42_GOSSIP_VOTE_LANE",        // vote delivery order
	"N42_HS_STATE_COALESCE",       // when the steady-state persist is written
	"N42_HS_STATE_COALESCE_MS",    // its idle flush
	"N42_HS_STATE_JOURNAL",        // which store holds the steady-state persist
	"N42_VOTE_JOURNAL_SEPARATE",   // which store holds the vote journal
	"N42_ATTEST_COMMITTEE",        // test only: frame attestation quorum below f+1
	"N42_ATTEST_VALIDATORS_CACHE", // reads the validator set without the engine lock
	"N42_HOTSTUFF_LEADER_TENURE",  // leader schedule
	"N42_ROTOR_MAP_FIX",           // vote routing
	"N42_COMMIT_DUP_FAST",         // a duplicate commit is decided outside the write transaction
}

// perfOnlyEnvPrefixes refuse every variable with the prefix.
var perfOnlyEnvPrefixes = []string{
	"N42_DEFERRED_DEPTH", // a header carries the result of block N-k
	"N42_FRAME",          // frame-referenced bodies, their stores and attestations
	"N42_E1_",            // execution results taken from another node
	"N42_LAG_",           // execution and block writes behind consensus
	"N42_AVAIL_",         // what the availability check covers
	"N42_PERF_",          // rule-breaking bounds (N42_PERF_S1_*, N42_PERF_S2_*)
}

// PerfRestrictedChain reports whether perf-only switches, and the block forms
// only they produce, are refused on this chain: a Profile-1 genesis, or chain
// id 94.
func PerfRestrictedChain(config *ChainConfig) bool {
	if config == nil {
		return false
	}
	return config.IsProfile1() ||
		(config.ChainID != nil && config.ChainID.IsUint64() && config.ChainID.Uint64() == PerfRestrictedChainID)
}

// isPerfOnlyEnv reports whether key is a perf-only switch.
func isPerfOnlyEnv(key string) bool {
	return slices.Contains(perfOnlyEnv, key) ||
		slices.ContainsFunc(perfOnlyEnvPrefixes, func(p string) bool { return strings.HasPrefix(key, p) })
}

// PerfOnlyEnv returns, sorted, the perf-only switches set in environ
// ("KEY=VALUE" entries, as os.Environ returns).
func PerfOnlyEnv(environ []string) []string {
	var out []string
	for _, kv := range environ {
		if key, _, _ := strings.Cut(kv, "="); isPerfOnlyEnv(key) {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// CheckPerfOnlyEnv refuses a perf-only switch on a restricted chain. Every
// chain constructor calls it, so no binary can carry one past the node's own
// Profile-1 start checks (Profile1ForbiddenEnv covers the same names there).
func CheckPerfOnlyEnv(config *ChainConfig, environ []string) error {
	if !PerfRestrictedChain(config) {
		return nil
	}
	set := PerfOnlyEnv(environ)
	if len(set) == 0 {
		return nil
	}
	chain := fmt.Sprintf("chain id %d", PerfRestrictedChainID)
	if config.IsProfile1() {
		chain = "a Profile-1 genesis"
	}
	return fmt.Errorf("perf-only switches are refused on %s; unset: %s", chain, strings.Join(set, ", "))
}
