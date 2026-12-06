package internal

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/types"
	event "github.com/n42blockchain/N42/modules/event/v2"
)

// logCreate is creation code whose constructor emits LOG1(topic).
func logCreate(topic types.Hash) []byte {
	code := append([]byte{0x7f}, topic[:]...)
	return append(code, 0x60, 0x00, 0x60, 0x00, 0xa1, 0x00)
}

var commitLogsTopic = types.HexToHash("0xc0331700000000000000000000000000000000000000000000000000000000aa")

// commitLogsBlocks collects the block numbers of NewLogsEvents carrying
// commitLogsTopic, one entry per event, until quiet for d.
func commitLogsBlocks(ch chan common.NewLogsEvent, d time.Duration) []uint64 {
	var got []uint64
	for {
		select {
		case ev := <-ch:
			for _, l := range ev.Logs {
				if len(l.Topics) > 0 && l.Topics[0] == commitLogsTopic {
					got = append(got, l.BlockNumber.Uint64())
					break
				}
			}
		case <-time.After(d):
			return got
		}
	}
}

// On profile 1 a block's logs are announced once, when it is committed:
// nothing while it is only imported (a candidate that may never commit),
// then exactly one event per block, ascending, for a catch-up commit that
// makes several blocks canonical at once.
func TestCommitLogsProfile1(t *testing.T) {
	c := NewP1LogChainForTest(t)
	if !LogsEventAtCommit(c.Chain.engine) || !c.Chain.canonicalByCommitOnly() {
		t.Fatal("profile-1 chain does not announce logs at commit")
	}
	ch := make(chan common.NewLogsEvent, 64)
	sub, err := event.GlobalEvent.Subscribe(ch)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()

	c.Add()
	c.CommitTip()
	first := len(c.Blocks) + 1
	const n = 5
	for i := 0; i < n; i++ {
		c.AddUncommitted(c.Sign(nil, 0, logCreate(commitLogsTopic)))
	}
	if got := commitLogsBlocks(ch, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("logs announced for imported, uncommitted blocks: %v", got)
	}
	c.Commit(len(c.Blocks))
	got := commitLogsBlocks(ch, 500*time.Millisecond)
	if len(got) != n {
		t.Fatalf("catch-up commit of %d blocks announced %v", n, got)
	}
	for i, b := range got {
		if b != uint64(first+i) {
			t.Fatalf("announced blocks %v, want %d..%d ascending", got, first, first+n-1)
		}
	}
	// A duplicate commit announces nothing again.
	c.Commit(len(c.Blocks))
	if got := commitLogsBlocks(ch, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("duplicate commit announced %v", got)
	}
}

// A subscriber that never reads must not slow commits: the announcing
// goroutine blocks on it, the bounded queue fills, and further commits drop
// their announcements (counted) instead of waiting.
func TestCommitLogsBlockedSubscriberDoesNotDelayCommits(t *testing.T) {
	saved := commitLogsQueueSize
	commitLogsQueueSize = 2
	t.Cleanup(func() { commitLogsQueueSize = saved })
	c := NewP1LogChainForTest(t)

	stuck := make(chan common.NewLogsEvent) // never read
	sub, err := event.GlobalEvent.Subscribe(stuck)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sub.Unsubscribe)

	dropped := commitLogsDropped.Get()
	for i := 0; i < 10; i++ {
		c.AddUncommitted(c.Sign(nil, 0, logCreate(commitLogsTopic)))
		start := time.Now()
		c.CommitTip()
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("commit %d took %v behind a blocked subscriber", i, d)
		}
	}
	if commitLogsDropped.Get() <= dropped {
		t.Fatal("no announcement dropped behind a blocked subscriber")
	}
}
