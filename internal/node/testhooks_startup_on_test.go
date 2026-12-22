// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build testhooks

package node

import "testing"

// A testhooks build starts a Profile-1 test chain with injectors set.
func TestTestHooksStartupAdmitsTestChain(t *testing.T) {
	if err := checkTestHooksStartup(am41Chain(4242, true), am41Injectors); err != nil {
		t.Fatalf("profile-1 test chain refused: %v", err)
	}
}
