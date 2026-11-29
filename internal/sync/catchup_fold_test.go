package sync

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/internal/synclegacy"
)

// foldRecChain is a harness chain that also offers the commit-fold insert
// and records the authority each fold call carried.
type foldRecChain struct {
	*harnessChain
	folds   []bool
	plain   int
	catchUp int
}

func (c *foldRecChain) InsertChainFoldCommits(blocks []block.IBlock, authorized bool) (int, error) {
	c.folds = append(c.folds, authorized)
	return c.harnessChain.insert(blocks, authorized)
}

func (c *foldRecChain) InsertChain(blocks []block.IBlock) (int, error) {
	c.plain++
	return c.harnessChain.InsertChain(blocks)
}

func (c *foldRecChain) InsertChainCatchUp(blocks []block.IBlock) (int, error) {
	c.catchUp++
	return c.harnessChain.insert(blocks, true)
}

// TestInsertCatchUpBlocksUsesCommitFold: range catch-up imports every block
// through the fold insert, with the same authority as before.
func TestInsertCatchUpBlocksUsesCommitFold(t *testing.T) {
	if synclegacy.FutureAuthority.On() {
		t.Skip("legacy future authority keeps the old authorized path")
	}
	genesis := harnessBlock([32]byte{}, 0, 0)
	blocks := harnessExtend(genesis, 4, 1)
	chain := &foldRecChain{harnessChain: newHarnessChain(genesis)}
	svc := newBadBlockTestService(t, chain)

	_, n, err := svc.insertCatchUpBlocks(context.Background(), blocks[:2], false)
	if err != nil || n != 2 {
		t.Fatalf("passive insert: n=%d err=%v", n, err)
	}
	_, n, err = svc.insertCatchUpBlocks(context.Background(), blocks[2:], true)
	if err != nil || n != 2 {
		t.Fatalf("authorized insert: n=%d err=%v", n, err)
	}
	want := []bool{false, false, true, true}
	if len(chain.folds) != len(want) {
		t.Fatalf("fold calls %v, want %v", chain.folds, want)
	}
	for i := range want {
		if chain.folds[i] != want[i] {
			t.Fatalf("fold calls %v, want %v", chain.folds, want)
		}
	}
	if chain.plain != 0 || chain.catchUp != 0 {
		t.Fatalf("old inserts used: plain=%d catchUp=%d", chain.plain, chain.catchUp)
	}
}
