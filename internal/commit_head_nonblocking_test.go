package internal

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common"
	event "github.com/n42blockchain/N42/modules/event/v2"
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
