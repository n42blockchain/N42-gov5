package internal

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	event "github.com/n42blockchain/N42/modules/event/v2"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// logCreate is creation code whose constructor emits LOG1(topic).
func logCreate(topic types.Hash) []byte {
	code := append([]byte{0x7f}, topic[:]...)
	return append(code, 0x60, 0x00, 0x60, 0x00, 0xa1, 0x00)
}

// commitLogsTopicFor is a log topic of the test's own: events of another
// test's chain on the shared global feed (a late announcer, -count>1,
// -shuffle) never match it.
func commitLogsTopicFor(t *testing.T) types.Hash {
	return types.BytesToHash([]byte("commit-logs/" + t.Name()))
}

// commitLogsBlocks collects the block numbers of NewLogsEvents carrying
// topic, one entry per event, until quiet for d.
func commitLogsBlocks(ch chan common.NewLogsEvent, topic types.Hash, d time.Duration) []uint64 {
	var got []uint64
	for {
		select {
		case ev := <-ch:
			for _, l := range ev.Logs {
				if len(l.Topics) > 0 && l.Topics[0] == topic {
					got = append(got, l.BlockNumber.Uint64())
					break
				}
			}
		case <-time.After(d):
			return got
		}
	}
}

func commitLogsSubscribe(t *testing.T, size int) chan common.NewLogsEvent {
	ch := make(chan common.NewLogsEvent, size)
	sub, err := event.GlobalEvent.Subscribe(ch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sub.Unsubscribe)
	return ch
}

// wantAscending fails unless got is exactly first..last.
func wantAscending(t *testing.T, got []uint64, first, last uint64) {
	t.Helper()
	if uint64(len(got)) != last-first+1 {
		t.Fatalf("announced blocks %v, want %d..%d once each", got, first, last)
	}
	for i, b := range got {
		if b != first+uint64(i) {
			t.Fatalf("announced blocks %v, want %d..%d strictly ascending", got, first, last)
		}
	}
}

// On profile 1 a block's logs are announced once, when it is committed:
// nothing while it is only imported (a candidate that may never commit),
// then exactly one event per block, ascending, for a catch-up commit that
// makes several blocks canonical at once.
func TestCommitLogsProfile1(t *testing.T) {
	topic := commitLogsTopicFor(t)
	c := NewP1LogChainForTest(t)
	if !LogsEventAtCommit(c.Chain.engine) || !c.Chain.canonicalByCommitOnly() {
		t.Fatal("profile-1 chain does not announce logs at commit")
	}
	ch := commitLogsSubscribe(t, 64)

	c.Add()
	c.CommitTip()
	first := len(c.Blocks) + 1
	const n = 5
	for i := 0; i < n; i++ {
		c.AddUncommitted(c.Sign(nil, 0, logCreate(topic)))
	}
	if got := commitLogsBlocks(ch, topic, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("logs announced for imported, uncommitted blocks: %v", got)
	}
	c.Commit(len(c.Blocks))
	wantAscending(t, commitLogsBlocks(ch, topic, 500*time.Millisecond), uint64(first), uint64(first+n-1))
	// A duplicate commit announces nothing again.
	c.Commit(len(c.Blocks))
	if got := commitLogsBlocks(ch, topic, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("duplicate commit announced %v", got)
	}
}

// CommitToCanonical runs on several goroutines on a live node (HotStuff's
// decide paths). Commits racing each other, in any order, still announce
// every committed block exactly once, strictly ascending.
func TestCommitLogsConcurrentCommitsAscending(t *testing.T) {
	topic := commitLogsTopicFor(t)
	c := NewP1LogChainForTest(t)
	ch := commitLogsSubscribe(t, 256)

	c.Add()
	c.CommitTip()
	first := len(c.Blocks) + 1
	const n = 24
	for i := 0; i < n; i++ {
		c.AddUncommitted(c.Sign(nil, 0, logCreate(topic)))
	}
	var wg sync.WaitGroup
	errs := make(chan error, n)
	start := make(chan struct{})
	// Every block is committed by its own goroutine, released together.
	for k := first; k <= len(c.Blocks); k++ {
		wg.Add(1)
		go func(h types.Hash) {
			defer wg.Done()
			<-start
			if err := c.Chain.CommitToCanonical(h); err != nil {
				errs <- err
			}
		}(c.Blocks[k-1].Hash())
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent commit: %v", err)
	}
	// The newest commit may have lost the race to a lower one; commit the
	// tip again so the committed head is the last block.
	c.Commit(len(c.Blocks))
	wantAscending(t, commitLogsBlocks(ch, topic, 700*time.Millisecond), uint64(first), uint64(len(c.Blocks)))
}

// A subscriber that never reads must not slow commits: the announcer blocks
// on it while commits only wake it. Once the subscriber goes away, the next
// walk announces what was committed meanwhile.
func TestCommitLogsBlockedSubscriberDoesNotDelayCommits(t *testing.T) {
	topic := commitLogsTopicFor(t)
	c := NewP1LogChainForTest(t)

	stuck := make(chan common.NewLogsEvent) // never read
	sub, err := event.GlobalEvent.Subscribe(stuck)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sub.Unsubscribe)

	for i := 0; i < 10; i++ {
		c.AddUncommitted(c.Sign(nil, 0, logCreate(topic)))
		start := time.Now()
		c.CommitTip()
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("commit %d took %v behind a blocked subscriber", i, d)
		}
	}
	ch := commitLogsSubscribe(t, 64)
	sub.Unsubscribe()
	c.AddUncommitted(c.Sign(nil, 0, logCreate(topic)))
	c.CommitTip()
	got := commitLogsBlocks(ch, topic, 700*time.Millisecond)
	if len(got) == 0 || got[len(got)-1] != uint64(len(c.Blocks)) {
		t.Fatalf("after the blocked subscriber left, announced %v, want the newest block %d last", got, len(c.Blocks))
	}
	for i := 1; i < len(got); i++ {
		if got[i] != got[i-1]+1 {
			t.Fatalf("announced %v: not consecutive ascending", got)
		}
	}
}

// A committed hash whose receipts read back as nothing is counted and
// warned about, not skipped silently; an empty block is not.
func TestCommitLogsUnreadableBlockCounted(t *testing.T) {
	c := NewP1LogChainForTest(t)
	c.Add()
	c.Add()
	c.CommitTip()
	a := &commitLogsAnnouncer{bc: c.Chain}
	before := commitLogsUnreadable.Get()
	if logs := a.blockLogs(1, c.Blocks[0].Hash()); len(logs) != 0 {
		t.Fatalf("empty block has logs %v", logs)
	}
	if got := commitLogsUnreadable.Get(); got != before {
		t.Fatalf("empty committed block counted as unreadable (%d -> %d)", before, got)
	}
	if logs := a.blockLogs(99, types.Hash{0x99}); logs != nil {
		t.Fatalf("unknown hash returned logs %v", logs)
	}
	if got := commitLogsUnreadable.Get(); got != before+1 {
		t.Fatalf("unknown committed hash not counted (%d -> %d)", before, got)
	}
}

// A restart whose start-up repair pulls the canonical head back (the
// applied head A is below the stored committed head H) re-commits A+1..H
// later. The repair leaves the QC-backed committed-head marker at H (it has
// no commit QC for A), so the announcer's floor stays H: A+1..H, announced
// when first committed, are not announced again.
func TestCommitLogsRestartAfterCanonicalPullBack(t *testing.T) {
	topic := commitLogsTopicFor(t)
	c := NewP1LogChainForTest(t)
	c.Add()
	c.CommitTip()
	a := len(c.Blocks)
	const n = 4
	for i := 0; i < n; i++ {
		c.AddUncommitted(c.Sign(nil, 0, logCreate(topic)))
	}
	h := len(c.Blocks)
	c.Commit(h)
	tip := c.Blocks[h-1]

	// The executor's outputs for A+1..H, restored below as their
	// re-execution would write them again.
	saved := make(map[uint64]block.Receipts)
	if err := c.DB.View(context.Background(), func(tx kv.Tx) error {
		for k := a + 1; k <= h; k++ {
			saved[uint64(k)] = rawdb.ReadRawReceipts(tx, uint64(k))
			if len(saved[uint64(k)]) == 0 {
				t.Fatalf("block %d has no receipts", k)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Applied head A < committed head H: Start's alignment pulls the
	// canonical head back to A and leaves the QC-backed committed-head
	// marker at H (it writes no marker without a commit QC).
	if err := c.DB.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteQMDBApplied(tx, uint64(a), c.Blocks[a-1].Hash())
	}); err != nil {
		t.Fatal(err)
	}
	c.Restart()
	hash, num, ok := c.Chain.committedHeadForLogs()
	if !ok || num != uint64(h) || hash != tip.Hash() {
		t.Fatalf("after restart committed head %d %x (ok %v), want the committed head %d", num, hash, ok, h)
	}

	ch := commitLogsSubscribe(t, 64)
	// Re-execution of A+1..H: receipts and applied head back at H.
	if err := c.DB.Update(context.Background(), func(tx kv.RwTx) error {
		for k := a + 1; k <= h; k++ {
			if err := rawdb.WriteReceipts(tx, uint64(k), saved[uint64(k)]); err != nil {
				return err
			}
		}
		return rawdb.WriteQMDBApplied(tx, uint64(h), tip.Hash())
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.Chain.CommitToCanonical(tip.Hash()); err != nil {
		t.Fatalf("re-commit block %d: %v", h, err)
	}
	if got := commitLogsBlocks(ch, topic, 700*time.Millisecond); len(got) != 0 {
		t.Fatalf("re-commit of %d..%d announced blocks %v again", a+1, h, got)
	}
}
