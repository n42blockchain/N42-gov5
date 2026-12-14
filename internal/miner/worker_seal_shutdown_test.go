package miner

import (
	"context"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
)

func TestShutdownInterruptsDevSeal(t *testing.T) {
	w := newTestWorkerForSealedBookkeeping()
	w.ctx, w.cancel = context.WithCancel(context.Background())
	defer w.cancel()
	w.taskCh = make(chan *task, 1)
	w.resultCh = make(chan block.IBlock)
	w.taskCh <- &task{block: block.NewBlock(&block.Header{Number: uint256.NewInt(1)}, nil)}
	// Model shutdown after task selection, with the result consumer already gone.
	w.newTaskHook = func(*task) { w.cancel() }
	done := make(chan error, 1)
	go func() { done <- w.taskLoop() }()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		select {
		case <-w.resultCh:
		case <-done:
		}
		t.Fatal("seal blocked after worker shutdown")
	}
}
