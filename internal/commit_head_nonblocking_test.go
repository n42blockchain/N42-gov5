package internal

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	event "github.com/n42blockchain/N42/modules/event/v2"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// A ChainHighestBlock subscriber that never reads (unbuffered, or buffered
// and full) must not delay CommitToCanonical, and a buffered one still ends
// up holding the newest committed head.
func TestCommitToCanonicalNotBlockedByUnreadHeadSubscriber(t *testing.T) {
	c := NewP1LogChainForTest(t)

	unbuffered := make(chan common.ChainHighestBlock)
	full := make(chan common.ChainHighestBlock, 1)
	for _, ch := range []chan common.ChainHighestBlock{unbuffered, full} {
		sub, err := event.GlobalEvent.Subscribe(ch)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sub.Unsubscribe)
	}

	c.Add()
	for i := 0; i < 8; i++ {
		c.AddUncommitted()
		start := time.Now()
		c.CommitTip()
		if d := time.Since(start); d > time.Second {
			t.Fatalf("commit %d took %v behind an unread head subscriber", i, d)
		}
	}
	select {
	case ev := <-full:
		if got, want := ev.Block.Hash(), c.Blocks[len(c.Blocks)-1].Hash(); got != want {
			t.Fatalf("full subscriber holds head %x, want the newest %x", got, want)
		}
	default:
		t.Fatal("full subscriber holds no head")
	}
}

// Commits racing on several goroutines publish ChainHighestBlock in commit
// order: a buffered subscriber observes non-decreasing heads, and a
// one-slot subscriber (latest-value eviction) ends on the durable committed
// head, never on an older head sent late.
func TestCommitToCanonicalConcurrentHeadEventsInOrder(t *testing.T) {
	c := NewP1LogChainForTest(t)
	c.Add()
	c.CommitTip()
	first := len(c.Blocks) + 1
	for i := 0; i < 24; i++ {
		c.AddUncommitted()
	}
	ours := make(map[types.Hash]bool, len(c.Blocks))
	for _, b := range c.Blocks {
		ours[b.Hash()] = true
	}
	all := make(chan common.ChainHighestBlock, 256)
	latest := make(chan common.ChainHighestBlock, 1)
	for _, ch := range []chan common.ChainHighestBlock{all, latest} {
		sub, err := event.GlobalEvent.Subscribe(ch)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sub.Unsubscribe)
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

	var durable types.Hash
	if err := c.DB.View(context.Background(), func(tx kv.Tx) error {
		durable = rawdb.ReadHotStuffCommittedHead(tx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var seen []uint64
	for drained := false; !drained; {
		select {
		case ev := <-all:
			if ours[ev.Block.Hash()] {
				seen = append(seen, ev.Block.Number64().Uint64())
			}
		default:
			drained = true
		}
	}
	if len(seen) == 0 {
		t.Fatal("buffered subscriber saw no committed head")
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] < seen[i-1] {
			t.Fatalf("buffered subscriber saw heads %v: not non-decreasing", seen)
		}
	}
	select {
	case ev := <-latest:
		if got := ev.Block.Hash(); got != durable {
			t.Fatalf("one-slot subscriber holds head %d %x, durable committed head %x",
				ev.Block.Number64().Uint64(), got, durable)
		}
	default:
		t.Fatal("one-slot subscriber holds no head")
	}
}

// The interleaving the race above can hit, forced: the older commit is
// held between its publish and its head send (in the commit hook) until a
// newer commit has sent its head and returned. The older head must not be
// sent after the newer one.
func TestCommitToCanonicalOlderCommitDoesNotSendHeadLast(t *testing.T) {
	c := NewP1LogChainForTest(t)
	c.Add()
	c.CommitTip()
	c.AddUncommitted()
	c.AddUncommitted()
	older, newer := c.Blocks[len(c.Blocks)-2], c.Blocks[len(c.Blocks)-1]

	held := make(chan struct{})
	release := make(chan struct{})
	c.Chain.SetOnBlockCommitted(func(n uint64) {
		if n == older.Number64().Uint64() {
			close(held)
			<-release
		}
	})
	t.Cleanup(func() { c.Chain.SetOnBlockCommitted(nil) })
	latest := make(chan common.ChainHighestBlock, 1)
	sub, err := event.GlobalEvent.Subscribe(latest)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sub.Unsubscribe)

	done := make(chan error, 1)
	go func() { done <- c.Chain.CommitToCanonical(older.Hash()) }()
	<-held
	if err := c.Chain.CommitToCanonical(newer.Hash()); err != nil {
		t.Fatalf("commit newer: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("commit older: %v", err)
	}
	select {
	case ev := <-latest:
		if ev.Block.Hash() != newer.Hash() {
			t.Fatalf("subscriber holds head %d, want the newer committed head %d",
				ev.Block.Number64().Uint64(), newer.Number64().Uint64())
		}
	default:
		t.Fatal("subscriber holds no head")
	}
}
