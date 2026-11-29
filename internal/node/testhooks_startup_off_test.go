// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build !testhooks

package node

import "testing"

// A release build refuses each injector on a Profile-1 start (test chain ids
// too) and only logs it on other chains (AM41 item 3).
func TestReleaseStartupRefusesInjectorsOnProfile1(t *testing.T) {
	for _, env := range am41Injectors {
		if err := checkTestHooksStartup(am41Chain(4242, true), []string{env}); err == nil {
			t.Fatalf("profile-1 start accepted %s", env)
		}
		if err := checkTestHooksStartup(am41Chain(4242, false), []string{env}); err != nil {
			t.Fatalf("non-profile-1 start must log, not refuse, %s: %v", env, err)
		}
	}
}
