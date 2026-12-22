// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build testhooks

package testhooks

import "testing"

func TestTestHooksBuildFiresOnTestChain(t *testing.T) {
	if !Enabled {
		t.Fatal("testhooks build must enable hooks")
	}
	t.Setenv(EnvSyncRangeServe, "off")
	t.Setenv(EnvNoCommit, "1")
	if !SyncRangeServeOff(4242) || !NoCommit(4242) {
		t.Fatal("hooks must fire on a test chain id")
	}
	t.Setenv(EnvSyncRangeServe, "on")
	t.Setenv(EnvNoCommit, "0")
	if SyncRangeServeOff(4242) || NoCommit(4242) {
		t.Fatal("hooks fired without their trigger value")
	}
}

// A testhooks build starts a Profile-1 test chain with injectors set, and
// refuses only the production chain id.
func TestTestHooksBuildStartup(t *testing.T) {
	env := []string{"N42_SYNC_RANGE_SERVE=off", "N42_NOCOMMIT=1"}
	if err := CheckStartup(4242, true, env); err != nil {
		t.Fatalf("test chain refused: %v", err)
	}
	if err := CheckStartup(ProductionChainID, true, env); err == nil {
		t.Fatal("production chain id admitted injection")
	}
}

func TestTestHooksBuildSetHead(t *testing.T) {
	if err := SetHeadAllowed(4242, true); err != nil {
		t.Fatalf("test chain 4242 refused: %v", err)
	}
	if SetHeadAllowed(ProductionChainID, true) == nil || SetHeadAllowed(0, true) == nil {
		t.Fatal("debug_setHead admitted on chain 1144 or an unknown Profile-1 chain")
	}
}
