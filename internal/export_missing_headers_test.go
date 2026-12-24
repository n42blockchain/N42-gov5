// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// MissingHeaders is a chain on disk that lost headers.
type MissingHeaders struct {
	Gaps      []uint64 // heights without a header, highest last
	NoRow     bool     // the canonical rows there are gone too
	IndexOnly bool     // only hash -> number is gone, the header record is there
	Committed int
}

// MissingHeadersSource builds blocks 1..n and returns them with a function that opens a
// chain that executed them all and then lost what m says.
func MissingHeadersSource(t *testing.T, n int) ([]*block.Block, func(*testing.T, MissingHeaders) *BlockChain) {
	c := buildCupChain(t, n)
	return c.blocks, func(t *testing.T, m MissingHeaders) *BlockChain { return openMissingHeaders(t, c, m) }
}

func openMissingHeaders(t *testing.T, c *cupChain, m MissingHeaders) *BlockChain {
	dir := cupScratch(t, "n")
	node := cupOpen(t, dir, c)
	for i, b := range c.blocks {
		node.insert(t, b)
		if i < m.Committed {
			if err := node.bc.CommitToCanonical(b.Hash()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := node.db.Update(context.Background(), func(tx kv.RwTx) error {
		for _, g := range m.Gaps {
			h := c.blocks[g-1].Hash()
			rawdb.DeleteHeaderNumber(tx, h)
			if !m.IndexOnly {
				if err := tx.Delete(modules.Headers, modules.HeaderKey(g, h)); err != nil {
					return err
				}
			}
			if m.NoRow {
				if err := tx.Delete(modules.HeaderCanonical, modules.EncodeBlockNumber(g)); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	node.bc.Close()
	node.db.Close()
	return cupOpen(t, dir, c).bc // without the caches
}

// AppliedHeadForTest is the applied marker.
func (bc *BlockChain) AppliedHeadForTest() (num uint64, hash types.Hash) {
	_ = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		num, hash, _, _ = rawdb.ReadQMDBApplied(tx)
		return nil
	})
	return num, hash
}

// ForkAlarmsForTest is chain_forked_from_applied_total.
func ForkAlarmsForTest() int { return int(metricForkedFromApplied.Get()) }
