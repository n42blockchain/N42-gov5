package filters

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

func headEvent(t *testing.T, h block.IHeader) common.ChainHighestBlock {
	t.Helper()
	b, ok := block.NewBlock(h, nil).(*block.Block)
	if !ok {
		t.Fatal("NewBlock did not return *block.Block")
	}
	return common.ChainHighestBlock{Block: *b, Inserted: true}
}

// recvHeads reads n heads, then checks that no more arrive.
func recvHeads(t *testing.T, ch chan block.IHeader, n int) []uint64 {
	t.Helper()
	var got []uint64
	for len(got) < n {
		select {
		case h := <-ch:
			got = append(got, h.Number64().Uint64())
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out after heads %v, want %d", got, n)
		}
	}
	select {
	case h := <-ch:
		t.Fatalf("unexpected extra head %d after %v", h.Number64().Uint64(), got)
	case <-time.After(30 * time.Millisecond):
	}
	return got
}

// TestNewHeadsBackfillsSkippedHeads: heads dropped before the event loop
// (a full chainCh under a non-blocking publisher) are filled in from the
// chain, oldest first, so a newHeads stream does not skip.
func TestNewHeadsBackfillsSkippedHeads(t *testing.T) {
	var addr types.Address
	chain := coverageChain(false, 1, 1040, nil, nil, addr, types.Hash{})
	es := NewEventSystem(&filterAPIStub{bc: chain})
	headers := make(chan block.IHeader, chainEvChanSize)
	sub := es.SubscribeNewHeads(headers)
	defer sub.Unsubscribe()

	if cap(es.chainCh) != 256 {
		t.Fatalf("chainCh buffer %d, want 256", cap(es.chainCh))
	}
	send := func(n uint64) { es.chainCh <- headEvent(t, chain.byNumber[n]) }

	send(1)
	if got := recvHeads(t, headers, 1); !equalU64(got, []uint64{1}) {
		t.Fatalf("first head: %v", got)
	}
	send(2)
	if got := recvHeads(t, headers, 1); !equalU64(got, []uint64{2}) {
		t.Fatalf("next head: %v", got)
	}
	// 3..5 dropped on the way in
	send(6)
	if got := recvHeads(t, headers, 4); !equalU64(got, []uint64{3, 4, 5, 6}) {
		t.Fatalf("after a gap: %v, want 3..6", got)
	}
	// a head at or below the last one (reorg, repeat) is sent alone
	send(4)
	if got := recvHeads(t, headers, 1); !equalU64(got, []uint64{4}) {
		t.Fatalf("lower head: %v", got)
	}
	send(7)
	if got := recvHeads(t, headers, 3); !equalU64(got, []uint64{5, 6, 7}) {
		t.Fatalf("after the lower head: %v, want 5..7", got)
	}
	// a gap over maxHeadBackfill is not walked
	send(7 + maxHeadBackfill + 2)
	if got := recvHeads(t, headers, 1); !equalU64(got, []uint64{7 + maxHeadBackfill + 2}) {
		t.Fatalf("huge gap: %v", got)
	}
}

// TestNewHeadsBackfillStopsAtMissingAncestor: the walk ends at the first
// ancestor the database lacks and sends what it found.
func TestNewHeadsBackfillStopsAtMissingAncestor(t *testing.T) {
	var addr types.Address
	chain := coverageChain(false, 7, 10, nil, nil, addr, types.Hash{})
	es := NewEventSystem(&filterAPIStub{bc: chain})
	headers := make(chan block.IHeader, chainEvChanSize)
	sub := es.SubscribeNewHeads(headers)
	defer sub.Unsubscribe()

	es.chainCh <- headEvent(t, g41MakeHeader(3, block.Bloom{}))
	recvHeads(t, headers, 1)
	es.chainCh <- headEvent(t, chain.byNumber[10])
	if got := recvHeads(t, headers, 4); !equalU64(got, []uint64{7, 8, 9, 10}) {
		t.Fatalf("heads %v, want 7..10 (4..6 not stored)", got)
	}
}
