package internal_test

import (
	"context"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	core "github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/api/filters"
	"github.com/n42blockchain/N42/internal/txspool"
	event "github.com/n42blockchain/N42/modules/event/v2"
)

// subscribeForTest subscribes ch to the global event hub until the test ends.
func subscribeForTest(t *testing.T, ch interface{}) {
	t.Helper()
	sub, err := event.GlobalEvent.Subscribe(ch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sub.Unsubscribe)
}

// With every kind of subscriber stuck at once -- a never-reading external
// newHeads client, unread unbuffered and full buffered subscribers of every
// event type the commit and build paths publish, and a slow internal head
// subscriber -- a profile-1 node keeps committing, each commit promptly, and
// afterwards the txpool and the slow subscriber both see the newest head.
func TestCommitWithEveryEventSubscriberStuck(t *testing.T) {
	c := core.NewP1LogChainForTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pool, err := txspool.NewTxsPool(ctx, c.Chain, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Stop() })

	// External: a newHeads client that never reads its channel.
	es := filters.NewEventSystem(nil)
	headsSub := es.SubscribeNewHeads(make(chan block.IHeader))
	t.Cleanup(headsSub.Unsubscribe)

	// Stuck subscribers of every type on the commit and build paths.
	subscribeForTest(t, make(chan common.ChainHighestBlock))
	fullHead := make(chan common.ChainHighestBlock, 1)
	fullHead <- common.ChainHighestBlock{}
	subscribeForTest(t, fullHead)
	subscribeForTest(t, make(chan common.MinedEntireEvent))
	subscribeForTest(t, make(chan common.NewLogsEvent))

	// Slow internal subscriber: takes 200 ms per head.
	slow := make(chan common.ChainHighestBlock, 4)
	subscribeForTest(t, slow)
	lastSlow := make(chan *block.Block, 1)
	go func() {
		for {
			select {
			case ev := <-slow:
				time.Sleep(200 * time.Millisecond)
				b := ev.Block
				select {
				case <-lastSlow:
				default:
				}
				lastSlow <- &b
			case <-ctx.Done():
				return
			}
		}
	}()

	const n = 12
	txs := make([]*transaction.Transaction, n)
	for i := range txs {
		txs[i] = c.Sign(&c.Sender, 1, nil)
	}
	for i, err := range pool.AddLocals(txs) {
		if err != nil {
			t.Fatalf("pool add tx %d: %v", i, err)
		}
	}

	// AddLocals does not wait for promotion (queue to pending); wait for it.
	promoted := time.Now().Add(10 * time.Second)
	for len(pool.Pending(false)[c.Sender]) != n && time.Now().Before(promoted) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := len(pool.Pending(false)[c.Sender]); got != n {
		t.Fatalf("pool holds %d pending for the sender, want %d", got, n)
	}

	c.Add()
	c.CommitTip()
	for i := 0; i < n; i++ {
		c.AddUncommitted(txs[i])
		start := time.Now()
		c.CommitTip()
		if d := time.Since(start); d > time.Second {
			t.Fatalf("commit %d took %v with every subscriber stuck", i, d)
		}
	}
	head := c.Blocks[len(c.Blocks)-1]
	if got := c.Chain.CurrentBlock().Hash(); got != head.Hash() {
		t.Fatalf("chain head %x, want %x", got, head.Hash())
	}

	// The txpool retired every included transaction: its view of the sender
	// matches the committed head.
	deadline := time.Now().Add(10 * time.Second)
	for {
		pending := len(pool.Pending(false)[c.Sender])
		nonce := pool.Nonce(c.Sender)
		if pending == 0 && nonce == n {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("txpool after %d commits: %d pending for the sender, nonce %d, want 0 and %d", n, pending, nonce, n)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The full buffered subscriber holds the newest head.
	if ev := <-fullHead; ev.Block.Hash() != head.Hash() {
		t.Fatalf("full subscriber holds %x, want the newest head %x", ev.Block.Hash(), head.Hash())
	}
	// The slow subscriber eventually handles the newest head.
	deadline = time.Now().Add(10 * time.Second)
	for {
		select {
		case b := <-lastSlow:
			if b.Hash() == head.Hash() {
				return
			}
		case <-time.After(time.Until(deadline)):
			t.Fatal("slow subscriber never saw the newest head")
		}
	}
}
