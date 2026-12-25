// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"errors"
	"slices"
	"testing"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
)

type catchUpTestChain struct {
	common.IBlockChain
	err         error
	failedIndex int
	insertCalls int
	branch      []types.Hash // NoteRefusedBranch
	again       uint64
}

func (c *catchUpTestChain) NoteRefusedBranch(blocks ...block.IBlock) {
	for _, b := range blocks {
		c.branch = append(c.branch, b.Hash())
	}
}

func (c *catchUpTestChain) RefusedBlocksAgain() uint64 { return c.again }

func (c *catchUpTestChain) InsertChain([]block.IBlock) (int, error) {
	c.insertCalls++
	return c.failedIndex, c.err
}

func newBadBlockTestService(t *testing.T, chain common.IBlockChain) *Service {
	t.Helper()
	cache, err := lru.New[types.Hash, bool](badBlockSize)
	if err != nil {
		t.Fatal(err)
	}
	return &Service{
		ctx:           context.Background(),
		cfg:           &config{chain: chain},
		badBlockCache: cache,
	}
}

func testBlock(number uint64, parent types.Hash) block.IBlock {
	return block.NewBlock(&block.Header{
		ParentHash: parent,
		Number:     uint256.NewInt(number),
		Difficulty: uint256.NewInt(0),
	}, nil)
}

func TestCatchUpCachesExecutionInvalidAndSkipsNextInsert(t *testing.T) {
	chain := &catchUpTestChain{err: fmtExecutionInvalid("nonce too low"), failedIndex: 0}
	svc := newBadBlockTestService(t, chain)
	blk := testBlock(1, types.Hash{1})

	filtered, _, err := svc.insertCatchUpBlocks(context.Background(), []block.IBlock{blk}, false)
	if !errors.Is(err, consensus.ErrExecutionInvalid) {
		t.Fatalf("first insert error = %v, want ErrExecutionInvalid", err)
	}
	if len(filtered) != 1 || !svc.hasBadBlock(blk.Hash()) {
		t.Fatal("execution-invalid block was not cached")
	}

	filtered, _, err = svc.insertCatchUpBlocks(context.Background(), []block.IBlock{blk}, false)
	if err != nil || len(filtered) != 0 {
		t.Fatalf("second insert = (%d blocks, %v), want cached block dropped", len(filtered), err)
	}
	if chain.insertCalls != 1 {
		t.Fatalf("InsertChain called %d times, want 1", chain.insertCalls)
	}
}

func TestCatchUpDoesNotCacheTransientInsertErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "unknown ancestor", err: consensus.ErrUnknownAncestor},
		{name: "revert unavailable", err: errors.New("branch-switch revert unavailable (recoverable)")},
		{name: "sibling parent", err: errors.New("sibling parent not applied")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chain := &catchUpTestChain{err: tt.err, failedIndex: 0}
			svc := newBadBlockTestService(t, chain)
			blk := testBlock(1, types.Hash{2})

			_, _, _ = svc.insertCatchUpBlocks(context.Background(), []block.IBlock{blk}, false)
			if svc.hasBadBlock(blk.Hash()) {
				t.Fatalf("transient error %q cached block as bad", tt.err)
			}
		})
	}
}

func TestFilterBadBlocksPropagatesToDescendants(t *testing.T) {
	svc := newBadBlockTestService(t, &catchUpTestChain{})
	bad := testBlock(1, types.Hash{3})
	child := testBlock(2, bad.Hash())
	grandchild := testBlock(3, child.Hash())
	svc.setBadBlock(context.Background(), bad.Hash())

	filtered := svc.filterBadBlocks(context.Background(), []block.IBlock{bad, child, grandchild})
	if len(filtered) != 0 {
		t.Fatalf("filtered length = %d, want 0", len(filtered))
	}
	if !svc.hasBadBlock(child.Hash()) || !svc.hasBadBlock(grandchild.Hash()) {
		t.Fatal("bad ancestry was not propagated across fetched range")
	}
}

// The chain gets the headers of the rest of a range that ends at a refused block.
func TestRestOfARefusedRangeIsNoted(t *testing.T) {
	refused := testBlock(1, types.Hash{4})
	child := testBlock(2, refused.Hash())
	grandchild := testBlock(3, child.Hash())
	for _, authorized := range []bool{false, true} {
		chain := &catchUpTestChain{err: fmtExecutionInvalid("nonce too low")}
		svc := newBadBlockTestService(t, chain)
		_, _, _ = svc.insertCatchUpBlocks(context.Background(), []block.IBlock{refused, child, grandchild}, authorized)
		if !slices.Equal(chain.branch, []types.Hash{child.Hash(), grandchild.Hash()}) {
			t.Fatalf("authorized %v: noted %x", authorized, chain.branch)
		}
	}
}

// Once the chain may take a refused block again it is no bad block any more, nor is one on it.
func TestBadBlocksAreForgottenWithTheRefusal(t *testing.T) {
	chain := &catchUpTestChain{}
	svc := newBadBlockTestService(t, chain)
	refused := testBlock(1, types.Hash{5})
	child := testBlock(2, refused.Hash())
	svc.setBadBlock(context.Background(), refused.Hash())
	for range 2 {
		if !svc.rejectBadBlock(context.Background(), child) || !svc.hasBadBlock(refused.Hash()) {
			t.Fatal("not on the list")
		}
	}
	chain.again++
	if svc.rejectBadBlock(context.Background(), child) || svc.hasBadBlock(refused.Hash()) {
		t.Fatal("still on the list")
	}
	svc.setBadBlock(context.Background(), refused.Hash())
	if !svc.hasBadBlock(refused.Hash()) {
		t.Fatal("refused again: not on the list")
	}
}

func fmtExecutionInvalid(detail string) error {
	return errors.Join(consensus.ErrExecutionInvalid, errors.New(detail))
}
