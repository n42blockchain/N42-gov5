// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build testhooks

package api

import (
	"testing"

	"github.com/n42blockchain/N42/common/hexutil"
)

// A testhooks build serves debug_setHead on Profile-1 test chain 4242.
func TestDebugSetHeadServedOnProfile1TestChain(t *testing.T) {
	dbg, rec := newSetHeadDebugAPI(4242, true)
	if err := dbg.SetHead(hexutil.Uint64(3)); err != nil {
		t.Fatalf("debug_setHead refused on test chain 4242: %v", err)
	}
	if len(rec.calls) != 1 || rec.calls[0] != 3 {
		t.Fatalf("rewind calls %v, want [3]", rec.calls)
	}
}
