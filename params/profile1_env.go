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

package params

import (
	"sort"
	"strings"
)

// profile1ForbiddenEnv are the process environment variables that set,
// override or default a consensus-visible value (standard P3, J4). A
// Profile-1 node refuses to start while any of them is set, whatever its
// value: the genesis is the only source. Some exist only on bench branches;
// they are listed so a bench binary cannot carry them onto a Profile-1 chain.
var profile1ForbiddenEnv = []string{
	"N42_MAX_GOSSIP_MB",              // block size cap (B15 is maxBlockBytes)
	"N42_STRESS_GASLIMIT",            // gas-limit step check bypass (A23)
	"N42_FRAME_BLOCKS",               // frame blocks, not in profile 1 (A12)
	"N42_VOTE_ON_AVAILABILITY",       // what a vote attests (A12, A13)
	"N42_ATTEST_COMMITTEE",           // committee attestation selector (bench branch)
	"N42_HOTSTUFF_LEADER_TENURE",     // leaderTenure (A15)
	"N42_HOTSTUFF_ROTATE_ON_TIMEOUT", // rotate-on-timeout (A22)
	"N42_DEFERRED_EXECUTION_TIME",    // deferred execution activation (A10)
	"N42_TXROOT_BLAKE3_TIME",         // BLAKE3 transactions root (A12)
	// AM35: the leader's write would wait for its commit-vote journal while
	// that vote waits for the write, paying the journal timeout every block.
	"N42_LEADER_WRITE_AFTER_JOURNAL",
	// AM35: the Proposal would leave before the leader's own write, so a
	// PrepareQC, the leader's lock and its self commit vote could name a
	// block that is durable nowhere.
	"N42_PROPOSE_BEFORE_WRITE",
	// The block would leave before the leader's own write has checked its
	// root and stored it: peers could hold a block its leader refused.
	"N42_PUSH_BEFORE_WRITE",
	// The builder would go on from its own unwritten block without reloading
	// its tree from the store; not qualified for the profile.
	"N42_MINER_ADOPT_APPENDS",
	// AM44: the block-push path would hand a block to InsertChain before,
	// or concurrently with, its vote-time check (CheckDeferredBlock, which
	// also records the header view AM38 item 6 reads). Profile 1 pins the
	// check-then-execute order in front of every vote; the reordering is a
	// bench experiment the profile never qualified.
	"N42_DEFERRED_CHECK_CONCURRENT",
}

// profile1ForbiddenEnvPrefixes refuse every variable with the prefix.
var profile1ForbiddenEnvPrefixes = []string{
	"N42_DEFERRED_DEPTH", // deferredExecutionDepth (A10), N42_DEFERRED_DEPTH*
	"N42_SYNC_LEGACY_",   // legacy sync tolerances (P5)
}

// profile1EnvAllowedValue permits a variable only with the value the profile
// prescribes anyway.
var profile1EnvAllowedValue = map[string]string{
	"N42_SYNC_ANCHOR": "enforce", // anchored ranges are enforced (standard §3)
	// AM35: a commit vote certifies a durably written block, and the vote
	// gate trusts every chaindata commit to be fsynced in order (a durable
	// child implies durable ancestors). safe-nosync would break both, so
	// only the default spelled out is accepted.
	"N42_MDBX_SYNC": "durable",
}

// profile1EnvMustBeOff are switches that a Profile-1 node may only see
// switched off: unset, empty, "false" or "0". The value is the reason shown
// to the operator. Any other value is refused, also one the code reading the
// switch would not take as on today. NO_SYNC has no N42_ prefix, so a launcher
// that clears N42_* lets it through.
var profile1EnvMustBeOff = map[string]string{
	// lib/kv/mdbx applyDebugOverrides: SafeNoSync on every environment, the
	// chaindata and the separate vote store alike. A power cut could then
	// drop a vote record whose vote is already on the wire, and the
	// restarted validator could sign a second, different vote in that view.
	"NO_SYNC": "opens every MDBX database without fsync, so a power loss can drop vote records and blocks",
	// The plain Account table stops being maintained. A later start without
	// the pair would execute blocks from the stale rows, and the state-sync
	// server would serve them (docs/OPEN_ISSUES.md). The node start refuses a
	// datadir frozen this way by its accountFrozenAt marker.
	"N42_STATE_WRITE_QMDB_ONLY": "freezes the plain Account table; a datadir that already ran with it must be rebuilt, unsetting it is not enough",
	// The builder's Block-STM fill, the same executor parallel_evm switches
	// on for imports, which the node start refuses on Profile 1.
	"N42_MINER_PARALLEL_FILL": "experimental: builds blocks with the parallel executor, which Profile 1 does not support",
	// "verify" is refused too: Profile 1 has one state source.
	"N42_STATE_READ_QMDB": "experimental: moves every head-state read to the QMDB tree; a datadir that needs it has a frozen Account table and must be rebuilt",
}

// Profile1ForbiddenEnv returns, sorted, the names in environ ("KEY=VALUE"
// entries, as os.Environ returns) that a Profile-1 node must refuse. A name
// from profile1EnvMustBeOff is followed by its reason in parentheses.
func Profile1ForbiddenEnv(environ []string) []string {
	exact := make(map[string]bool, len(profile1ForbiddenEnv))
	for _, k := range profile1ForbiddenEnv {
		exact[k] = true
	}
	var out []string
	for _, kv := range environ {
		key, value, _ := strings.Cut(kv, "=")
		if exact[key] {
			out = append(out, key)
			continue
		}
		if want, ok := profile1EnvAllowedValue[key]; ok {
			if value != want {
				out = append(out, key)
			}
			continue
		}
		if reason, ok := profile1EnvMustBeOff[key]; ok {
			if value != "" && value != "false" && value != "0" {
				out = append(out, key+" ("+reason+")")
			}
			continue
		}
		for _, p := range profile1ForbiddenEnvPrefixes {
			if strings.HasPrefix(key, p) {
				out = append(out, key)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}
