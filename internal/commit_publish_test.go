package internal

import (
	"context"
	"sync"
	"testing"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// Commits racing on several goroutines leave the in-memory head on the
// durable committed head: an older commit that publishes late does not move
// currentBlock back.
func TestCommitToCanonicalConcurrentPublishesNewest(t *testing.T) {
	c := NewP1LogChainForTest(t)
	c.Add()
	c.CommitTip()
	first := len(c.Blocks) + 1
	for i := 0; i < 24; i++ {
		c.AddUncommitted()
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for k := first; k <= len(c.Blocks); k++ {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			<-start
			if err := c.Chain.CommitToCanonical(c.Blocks[k-1].Hash()); err != nil {
				t.Errorf("commit block %d: %v", k, err)
			}
		}(k)
	}
	close(start)
	wg.Wait()
	var durable uint64
	if err := c.DB.View(context.Background(), func(tx kv.Tx) error {
		n := rawdb.ReadHeaderNumber(tx, rawdb.ReadHotStuffCommittedHead(tx))
		if n != nil {
			durable = *n
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := c.Chain.CurrentBlock().Number64().Uint64(); got != durable {
		t.Fatalf("currentBlock %d, durable committed head %d", got, durable)
	}
}
