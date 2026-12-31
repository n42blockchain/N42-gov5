// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

func TestStartWithoutBlockBuildingMakesNoBuilderTree(t *testing.T) {
	for _, builds := range []bool{true, false} {
		c := newBuilderChain(t, 3, 0)
		c.bc.minerRC, c.bc.minerTree = nil, false
		c.bc.ctx, c.bc.cancel = context.WithCancel(context.Background())
		head := c.hashAt(3)
		c.view(func(tx kv.Tx) {
			c.bc.currentBlock.Store(block.NewBlock(rawdb.ReadHeader(tx, head, 3), nil).(*block.Block))
		})
		if !builds {
			c.bc.SetNoBlockBuilding()
		}
		if err := c.bc.Start(); err != nil {
			t.Fatal(err)
		}
		if got := c.bc.minerRC != nil; got != builds {
			t.Errorf("builds blocks %v: builder's tree present %v", builds, got)
		}
		c.bc.Close()
	}
}
