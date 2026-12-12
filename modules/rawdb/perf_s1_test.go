// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"context"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// TestSkipFrameDataWritesHashListOnly: a frame body whose frames are absent
// fails to write, and writes (hash list only) once S1 is on.
func TestSkipFrameDataWritesHashListOnly(t *testing.T) {
	db := memdb.NewTestDB(t)
	hdr := &block.Header{Number: uint256.NewInt(5), Difficulty: uint256.NewInt(0)}
	b := block.NewFrameBlockFromReceipt(hdr, []types.Hash{{0x91}, {0x92}}, nil, nil, nil).(*block.Block)
	try := func() error {
		tx, err := db.BeginRw(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return WriteBlock(tx, b)
	}
	if err := try(); err == nil {
		t.Fatal("frames absent and S1 off: write must fail")
	}
	SetSkipFrameData(true)
	defer SetSkipFrameData(false)
	if err := try(); err != nil {
		t.Fatalf("S1 on: %v", err)
	}
}
