package api

import (
	"context"
	"math/big"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/params"
)

// commitChainStub is a chain whose canonical head is the consensus-committed
// head (n42 native HotStuff).
type commitChainStub struct{ *preciseChainStub }

func (*commitChainStub) CanonicalByCommitOnly() bool { return true }

func committedChain(t *testing.T, cfg *params.ChainConfig, n int) []*block.Block {
	t.Helper()
	blocks := []*block.Block{makeTestBlock(types.Hash{}, 0, 1)}
	for i := 1; i <= n; i++ {
		blocks = append(blocks, makeTestBlock(blocks[i-1].Hash(), uint64(i), uint64(i+1)))
	}
	return blocks
}

func taggedNumber(t *testing.T, api *API, tag jsonrpc.BlockNumber) int64 {
	t.Helper()
	blk, err := api.BlockByNumber(context.Background(), tag)
	if err != nil {
		t.Fatalf("%v: %v", tag, err)
	}
	if blk == nil {
		return -1
	}
	h, err := api.HeaderByNumber(context.Background(), tag)
	if err != nil || h == nil || h.Number.Uint64() != blk.Number64().Uint64() {
		t.Fatalf("%v: header %v err %v disagrees with block %d", tag, h, err, blk.Number64().Uint64())
	}
	return int64(blk.Number64().Uint64())
}

// safe = finalized = committed head - 1 (genesis at head 0); latest = head.
func TestCommittedChainSafeFinalizedIsHeadMinusOne(t *testing.T) {
	cfg := &params.ChainConfig{ChainID: big.NewInt(1)}
	blocks := committedChain(t, cfg, 6)
	stub := &commitChainStub{newPreciseChainStub(cfg, nil, blocks...)}
	api := &API{bc: stub, chainConfig: cfg, engineOverlay: newEngineOverlay()}

	stub.current = blocks[0]
	for _, tag := range []jsonrpc.BlockNumber{jsonrpc.SafeBlockNumber, jsonrpc.FinalizedBlockNumber} {
		if got := taggedNumber(t, api, tag); got != 0 {
			t.Fatalf("head 0: %v = %d, want genesis", tag, got)
		}
	}
	for head := 1; head <= 6; head++ {
		stub.current = blocks[head]
		if got := taggedNumber(t, api, jsonrpc.LatestBlockNumber); got != int64(head) {
			t.Fatalf("latest %d, want %d", got, head)
		}
		for _, tag := range []jsonrpc.BlockNumber{jsonrpc.SafeBlockNumber, jsonrpc.FinalizedBlockNumber} {
			if got := taggedNumber(t, api, tag); got != int64(head-1) {
				t.Fatalf("head %d: %v = %d, want %d", head, tag, got, head-1)
			}
		}
	}
}

// A snapshot datadir holds no body below its pivot: the head is served
// until the next commit, and the tag does not move back afterwards.
func TestCommittedChainSafeNeverMovesBackOverSnapshotFloor(t *testing.T) {
	cfg := &params.ChainConfig{ChainID: big.NewInt(1)}
	blocks := committedChain(t, cfg, 12)
	stub := &commitChainStub{newPreciseChainStub(cfg, nil, blocks[10], blocks[11], blocks[12])}
	api := &API{bc: stub, chainConfig: cfg, engineOverlay: newEngineOverlay()}

	stub.current = blocks[10] // pivot: block 9 has no body here
	if got := taggedNumber(t, api, jsonrpc.SafeBlockNumber); got != 10 {
		t.Fatalf("at the snapshot pivot safe = %d, want the head 10 (never null)", got)
	}
	stub.current = blocks[11]
	if got := taggedNumber(t, api, jsonrpc.FinalizedBlockNumber); got != 10 {
		t.Fatalf("after one commit finalized = %d, want 10", got)
	}
	stub.current = blocks[12]
	if got := taggedNumber(t, api, jsonrpc.SafeBlockNumber); got != 11 {
		t.Fatalf("safe = %d, want 11", got)
	}
}

// Chains that are not commit-driven keep the old answer, and a chain
// answering the tags itself (eth-el) still wins.
func TestSafeTagOtherChainsUnchanged(t *testing.T) {
	cfg := &params.ChainConfig{ChainID: big.NewInt(1)}
	blocks := committedChain(t, cfg, 3)

	plain := newPreciseChainStub(cfg, nil, blocks...)
	api := &API{bc: plain, chainConfig: cfg, engineOverlay: newEngineOverlay()}
	if got := taggedNumber(t, api, jsonrpc.SafeBlockNumber); got != -1 {
		t.Fatalf("non-commit chain safe = %d, want null", got)
	}

	ethel := &persistedForkchoiceChainStub{
		preciseChainStub: newPreciseChainStub(cfg, nil, blocks...),
		tags:             map[jsonrpc.BlockNumber]block.IBlock{jsonrpc.SafeBlockNumber: blocks[1]},
	}
	api = &API{bc: ethel, chainConfig: cfg, engineOverlay: newEngineOverlay()}
	if got := taggedNumber(t, api, jsonrpc.SafeBlockNumber); got != 1 {
		t.Fatalf("forkchoice-tagged chain safe = %d, want 1", got)
	}
}

// After a bundle start safe = finalized = the pivot P, never P - 1 (a
// placeholder header below the snapshot), until the chain passes P + 1.
func TestCommittedChainSafeIsPivotAfterBundleStart(t *testing.T) {
	cfg := &params.ChainConfig{ChainID: big.NewInt(1)}
	blocks := committedChain(t, cfg, 13)
	const pivot = 10
	db := memdb.NewTestDB(t)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteSnapshotPivot(tx, pivot, blocks[pivot+1].Hash())
	}); err != nil {
		t.Fatal(err)
	}
	// Block P - 1 is resolvable here (a placeholder) and must still not be served.
	stub := &commitChainStub{newPreciseChainStub(cfg, db, blocks[9:]...)}
	api := &API{db: db, bc: stub, chainConfig: cfg, engineOverlay: newEngineOverlay()}

	for _, step := range []struct{ head, want int64 }{{10, 10}, {11, 10}, {12, 11}, {13, 12}} {
		stub.current = blocks[step.head]
		for _, tag := range []jsonrpc.BlockNumber{jsonrpc.SafeBlockNumber, jsonrpc.FinalizedBlockNumber} {
			if got := taggedNumber(t, api, tag); got != step.want {
				t.Fatalf("head %d: %v = %d, want %d", step.head, tag, got, step.want)
			}
		}
	}
}
