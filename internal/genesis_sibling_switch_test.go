package internal

import (
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// Chain start under the profile-1 timer floor (chain 4351): the VIEW-1
// block A1 was sealed and applied, the view timed out, and a later view
// committed a sibling B1 on genesis. These tests run that shape on a real
// profile-1 chain (QMDB, deferred execution at depth 1).

// genesisSiblingChains returns a node whose applied head is A1 (committed
// head genesis) and the committed branch B1..B3, built and executed by a
// second node from the same genesis.
func genesisSiblingChains(t *testing.T) (*P1LogChainForTest, []*block.Block) {
	t.Helper()
	src := NewP1LogChainForTest(t)
	b1, _ := src.Add()
	b2, _ := src.Add()
	b3, _ := src.Add()

	node := NewP1LogChainForTest(t)
	if node.genesis.Hash() != src.genesis.Hash() {
		t.Fatal("fixtures disagree on genesis")
	}
	to := types.Address{0xa1}
	a1 := node.AddUncommitted(node.Sign(&to, 1, nil))
	if a1.Hash() == b1.Hash() {
		t.Fatal("A1 and B1 are the same block")
	}
	requireApplied(t, node, 1, a1.Hash())
	return node, []*block.Block{b1, b2, b3}
}

func requireApplied(t *testing.T, c *P1LogChainForTest, num uint64, hash types.Hash) {
	t.Helper()
	an, ah := cupApplied(t, c.node)
	if an != num || ah != hash {
		t.Fatalf("applied head %d/%x, want %d/%x", an, ah[:4], num, hash[:4])
	}
}

// A passive import (push, gossip, future-queue retry) of the committed
// sibling never unwinds the applied A1; the authorized catch-up import a
// verified CommitQC drives does, and the chain continues and commits.
func TestGenesisSiblingSwitchNeedsAuthority(t *testing.T) {
	node, committed := genesisSiblingChains(t)
	a1 := node.Blocks[0]

	if _, err := node.Chain.InsertChain([]block.IBlock{committed[0]}); err != nil {
		t.Fatalf("passive insert: %v", err)
	}
	requireApplied(t, node, 1, a1.Hash())
	if node.Chain.HasBlock(committed[0].Hash(), 1) {
		t.Fatal("a refused passive sibling was stored")
	}
	if !futureQueued(node.Chain, committed[0].Hash()) || node.Chain.futureRetryAuthorized(committed[0].Hash()) {
		t.Fatal("the refused sibling must be future-queued without authority")
	}
	// processFutureBlocks retries it without authority: still refused.
	node.Chain.processFutureBlocks()
	requireApplied(t, node, 1, a1.Hash())

	// The range catch-up's authorized import (InsertChainCatchUp).
	if _, err := node.Chain.InsertChainCatchUp([]block.IBlock{committed[0], committed[1], committed[2]}); err != nil {
		t.Fatalf("authorized catch-up: %v", err)
	}
	requireApplied(t, node, 3, committed[2].Hash())
	for i := 0; i < 2; i++ {
		if err := node.Chain.CommitToCanonical(committed[i].Hash()); err != nil {
			t.Fatalf("commit block %d: %v", i+1, err)
		}
	}
	if got := node.Chain.CurrentBlock().Hash(); got != committed[1].Hash() {
		t.Fatalf("committed head %x, want block 2 of the committed branch", got[:4])
	}
}

// A datadir left on the abandoned A1 recovers on restart: the startup
// speculative revert unwinds A1 to the committed head (genesis), and the
// committed branch then imports on the plain forward path.
func TestGenesisSiblingRecoversOnRestart(t *testing.T) {
	node, committed := genesisSiblingChains(t)
	node.Restart()
	requireApplied(t, node, 0, node.genesis.Hash())
	for _, b := range committed {
		if _, err := node.Chain.InsertChain([]block.IBlock{b}); err != nil {
			t.Fatalf("insert block %d after restart: %v", b.Number64().Uint64(), err)
		}
	}
	requireApplied(t, node, 3, committed[2].Hash())
}
