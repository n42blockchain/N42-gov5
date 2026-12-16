// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
)

// The start report: gauges in both states, and the one ERROR line on a
// profile-1 node without a member list.
func TestMemberGateStartReport(t *testing.T) {
	var logged []string
	prev := memberGateErrorLog
	memberGateErrorLog = func(msg string, _ ...interface{}) { logged = append(logged, msg) }
	t.Cleanup(func() { memberGateErrorLog = prev })

	reportMemberGate(nil, true)
	if len(logged) != 1 || logged[0] != "consensus input accepted from any peer; R7 must hold" {
		t.Fatalf("ungated profile-1 start logged %q", logged)
	}
	if mxGateEnabled.Get() != 0 || mxGateMembers.Get() != 0 {
		t.Fatalf("gauges enabled %d members %d, want 0 0", mxGateEnabled.Get(), mxGateMembers.Get())
	}
	logged = nil
	reportMemberGate(nil, false)
	if len(logged) != 0 {
		t.Fatalf("non-profile-1 start logged %q", logged)
	}
	g, _ := mgTestGate(t, "m1", "m2", "m3")
	reportMemberGate(g, true)
	if len(logged) != 0 {
		t.Fatalf("gated start logged %q", logged)
	}
	if mxGateEnabled.Get() != 1 || mxGateMembers.Get() != 3 {
		t.Fatalf("gauges enabled %d members %d, want 1 3", mxGateEnabled.Get(), mxGateMembers.Get())
	}
	reportMemberGate(nil, true)
	if mxGateEnabled.Get() != 0 || mxGateMembers.Get() != 0 {
		t.Fatal("gauges not cleared for an ungated start")
	}
}
