// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"encoding/binary"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
)

func splitTestHeader(number, view uint64) *block.Header {
	extra := make([]byte, extraMinLen)
	copy(extra, extraMagic[:])
	binary.LittleEndian.PutUint64(extra[extraMagicLen:extraMinLen], view)
	return &block.Header{Number: uint256.NewInt(number), Extra: extra}
}

// The epochs match EpochManager.IsEpochBoundary: with length L, views
// 1+k*L (k >= 1) start epoch k.
func TestCatchUpEpochOfMatchesBoundaries(t *testing.T) {
	const L = 10
	em := &EpochManager{epochLength: L}
	for v := uint64(0); v < 5*L; v++ {
		boundary := em.IsEpochBoundary(v)
		changed := v > 0 && catchUpEpochOf(v, L) != catchUpEpochOf(v-1, L)
		if boundary != changed {
			t.Fatalf("view %d: boundary %v, epoch change %v", v, boundary, changed)
		}
	}
}

func TestCatchUpHeaderView(t *testing.T) {
	if v, ok := catchUpHeaderView(splitTestHeader(7, 42)); !ok || v != 42 {
		t.Fatalf("view %d %v", v, ok)
	}
	if v, ok := catchUpHeaderView(&block.Header{Number: uint256.NewInt(0)}); !ok || v != 0 {
		t.Fatalf("genesis view %d %v", v, ok)
	}
	if _, ok := catchUpHeaderView(&block.Header{Number: uint256.NewInt(3), Extra: []byte{1, 2}}); ok {
		t.Fatal("unreadable extra must not yield a view")
	}
}

// Without an engine the rule cannot tell epochs apart: every pair splits.
func TestCatchUpPipelineSplitWithoutEngine(t *testing.T) {
	var s *Service
	if !s.CatchUpPipelineSplit(splitTestHeader(1, 1), splitTestHeader(2, 2)) {
		t.Fatal("nil service must split")
	}
	if !(&Service{}).CatchUpPipelineSplit(splitTestHeader(1, 1), splitTestHeader(2, 2)) {
		t.Fatal("service without an engine must split")
	}
}
