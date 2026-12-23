// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import "os"

// rotorMapFix (N42_ROTOR_MAP_FIX=1, perf-only, off by default) keeps a
// validator's Rotor peer mapping after a direct send succeeds (only a failed
// send drops it), and does not learn a proposer's peer from a Proposal that a
// relay forwarded. Without it, 86% of commit votes found no mapping for the
// leader -- the prepare vote's successful send had just dropped it -- and
// went gossip only (E1N26 run 7). Routing only: gossip is sent either way.
var rotorMapFix = os.Getenv("N42_ROTOR_MAP_FIX") == "1"

// SetRotorMapFixForTest switches rotorMapFix and returns the restore.
func SetRotorMapFixForTest(on bool) func() {
	prev := rotorMapFix
	rotorMapFix = on
	return func() { rotorMapFix = prev }
}

// RotorMapFixOn reports whether N42_ROTOR_MAP_FIX is on.
func RotorMapFixOn() bool { return rotorMapFix }
