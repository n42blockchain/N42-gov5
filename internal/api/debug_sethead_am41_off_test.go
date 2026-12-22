// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build !testhooks

package api

import (
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/hexutil"
)

// A release build refuses debug_setHead on every Profile-1 chain, test chain
// 4242 included, with an error naming the reason (AM41).
func TestDebugSetHeadRefusedOnProfile1ReleaseBuild(t *testing.T) {
	dbg, rec := newSetHeadDebugAPI(4242, true)
	err := dbg.SetHead(hexutil.Uint64(0))
	if err == nil || !strings.Contains(err.Error(), "Profile-1") || !strings.Contains(err.Error(), "testhooks") {
		t.Fatalf("debug_setHead on Profile 1: err = %v, want a clear refusal", err)
	}
	if len(rec.calls) != 0 {
		t.Fatalf("chain rewound: %v", rec.calls)
	}
}
