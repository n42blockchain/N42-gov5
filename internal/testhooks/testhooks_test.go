// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package testhooks

import (
	"reflect"
	"testing"
)

func TestInjectorEnv(t *testing.T) {
	got := InjectorEnv([]string{"N42_NOCOMMIT=1", "N42_SYNC_RANGE_SERVE=off", "N42_PARALLEL_WORKERS=8", "N42_SYNC_RANGE_SERVE_X=off"})
	if want := []string{EnvNoCommit, EnvSyncRangeServe}; !reflect.DeepEqual(got, want) {
		t.Fatalf("InjectorEnv = %v, want %v", got, want)
	}
	if got := InjectorEnv([]string{"N42_NOCOMMIT=", "PATH=/bin"}); len(got) != 0 {
		t.Fatalf("empty values must not count as set: %v", got)
	}
}

// In every build an injector never fires on the production chain id or on an
// unknown one.
func TestHooksNeverFireOnProductionChain(t *testing.T) {
	t.Setenv(EnvSyncRangeServe, "off")
	t.Setenv(EnvNoCommit, "1")
	for _, id := range []uint64{0, ProductionChainID} {
		if SyncRangeServeOff(id) || NoCommit(id) {
			t.Fatalf("hook fired on chain id %d", id)
		}
	}
}

// Every build refuses an injector variable on the production chain id.
func TestStartupRefusesInjectorOnProductionChain(t *testing.T) {
	for _, env := range []string{"N42_SYNC_RANGE_SERVE=off", "N42_NOCOMMIT=1"} {
		if err := CheckStartup(ProductionChainID, true, []string{env}); err == nil {
			t.Fatalf("%s accepted on chain %d", env, ProductionChainID)
		}
	}
	if err := CheckStartup(ProductionChainID, true, []string{"N42_PARALLEL_WORKERS=8"}); err != nil {
		t.Fatalf("clean start refused: %v", err)
	}
}
