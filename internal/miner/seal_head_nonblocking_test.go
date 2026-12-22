package miner

import (
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	event "github.com/n42blockchain/N42/modules/event/v2"
)

// The seal path (handleSealed -> writeAndFinish) must not block while one
// ChainHighestBlock subscriber is full and another never reads; the full one
// ends up holding the sealed block as its newest head.
func TestHandleSealedNotBlockedByStuckHeadSubscribers(t *testing.T) {
	f := mnTNewChainFixture(t)
	tx0 := f.mnTSignedTransfer(t, 0, f.Senders[1], uint256.NewInt(1_000))
	w := mnTBareWorker(t, f, &mnTStubTxsPool{pending: mnTByAddr(f.Senders[0], tx0)})
	w.coinbase = f.Coinbase

	tk := mnTSealOneBlock(t, w, f)
	w.mu.Lock()
	w.pendingTasks[w.engine.SealHash(tk.block.Header())] = tk
	w.mu.Unlock()

	unbuffered := make(chan common.ChainHighestBlock)
	full := make(chan common.ChainHighestBlock, 1)
	full <- common.ChainHighestBlock{}
	for _, ch := range []chan common.ChainHighestBlock{unbuffered, full} {
		sub, err := event.GlobalEvent.Subscribe(ch)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sub.Unsubscribe)
	}

	done := make(chan struct{})
	go func() {
		w.handleSealed(tk.block)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handleSealed blocked behind stuck ChainHighestBlock subscribers")
	}
	if got := f.Chain.CurrentBlock().Hash(); got != tk.block.Hash() {
		t.Fatalf("chain head %x, want the sealed block %x", got, tk.block.Hash())
	}
	if ev := <-full; ev.Block.Hash() != tk.block.Hash() {
		t.Fatalf("full subscriber holds %x, want the sealed block %x", ev.Block.Hash(), tk.block.Hash())
	}
}
