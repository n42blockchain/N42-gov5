// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"testing"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/internal/syncanchor"
)

type deferCountingChain struct {
	common.IBlockChain
	asked, released int
	off             bool
}

func (c *deferCountingChain) DeferHistoryForCatchUp() func() {
	c.asked++
	if c.off {
		return nil
	}
	return func() { c.released++ }
}

// Deferral is asked for only by an anchor-enforced batch of at least
// catchUpDeferHistoryMinBlocks blocks.
func TestDeferCatchUpHistoryGate(t *testing.T) {
	chain := &deferCountingChain{}
	svc := &Service{cfg: &config{chain: chain}}
	long := make([]block.IBlock, catchUpDeferHistoryMinBlocks)
	short := long[:catchUpDeferHistoryMinBlocks-1]

	restore := syncanchor.SetForTest(syncanchor.Observe)
	if rel := svc.deferCatchUpHistory(long); rel != nil || chain.asked != 0 {
		t.Fatal("deferral asked outside anchor enforce")
	}
	restore()

	defer syncanchor.SetForTest(syncanchor.Enforce)()
	if rel := svc.deferCatchUpHistory(short); rel != nil || chain.asked != 0 {
		t.Fatal("deferral asked for a short batch")
	}
	rel := svc.deferCatchUpHistory(long)
	if rel == nil || chain.asked != 1 {
		t.Fatal("deferral not asked for a long enforced batch")
	}
	rel()
	if chain.released != 1 {
		t.Fatal("release not forwarded")
	}
	chain.off = true
	if rel := svc.deferCatchUpHistory(long); rel != nil {
		t.Fatal("feature off must yield no release")
	}
}
