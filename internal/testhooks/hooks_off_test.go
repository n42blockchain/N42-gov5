// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build !testhooks

package testhooks

import "testing"

func TestDefaultBuildHasNoHooks(t *testing.T) {
	if Enabled {
		t.Fatal("default build must not enable hooks")
	}
	t.Setenv(EnvSyncRangeServe, "off")
	t.Setenv(EnvNoCommit, "1")
	if SyncRangeServeOff(4242) || NoCommit(4242) {
		t.Fatal("default build honoured an injector variable")
	}
}

// A default build refuses each injector on any Profile-1 chain (test ids too)
// and only logs on other chains.
func TestDefaultBuildStartup(t *testing.T) {
	for _, env := range []string{"N42_SYNC_RANGE_SERVE=off", "N42_NOCOMMIT=1"} {
		if err := CheckStartup(4242, true, []string{env}); err == nil {
			t.Fatalf("profile-1 start accepted %s", env)
		}
		if err := CheckStartup(4242, false, []string{env}); err != nil {
			t.Fatalf("non-profile-1 start must log, not refuse, %s: %v", env, err)
		}
	}
}

func TestDefaultBuildSetHead(t *testing.T) {
	if SetHeadAllowed(4242, true) == nil || SetHeadAllowed(ProductionChainID, false) == nil {
		t.Fatal("release build served debug_setHead on Profile 1")
	}
	if err := SetHeadAllowed(4242, false); err != nil {
		t.Fatalf("non-Profile-1 chain refused: %v", err)
	}
}
