package api

import (
	"errors"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	event "github.com/n42blockchain/N42/modules/event/v2"
	"github.com/n42blockchain/N42/modules/state"
)

func minedEntireForTest(n uint64) common.MinedEntireEvent {
	h := &block.Header{Number: uint256.NewInt(n)}
	return common.MinedEntireEvent{Entire: state.EntireCode{Entire: state.Entire{Header: h}}}
}

func startMinedBlockPump(t *testing.T, notify func(interface{}) error) (done chan struct{}, unsubscribe chan error) {
	t.Helper()
	unsubscribe = make(chan error)
	done = make(chan struct{})
	go func() {
		pumpMinedBlocks(types.Address{}, unsubscribe, make(chan interface{}), notify)
		close(done)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !event.GlobalEvent.HasSubscribers(common.MinedEntireEvent{}) {
		if time.Now().After(deadline) {
			t.Fatal("pump did not subscribe")
		}
		time.Sleep(time.Millisecond)
	}
	return done, unsubscribe
}

// A minedBlock client that never reads its socket (notify blocks) must not
// slow the publisher, and its subscription is torn down.
func TestMinedBlockNeverReadingClientIsTornDown(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	done, _ := startMinedBlockPump(t, func(interface{}) error {
		<-release // the client never reads: the socket write never returns
		return errors.New("closed")
	})

	for i := 0; i < 100; i++ {
		start := time.Now()
		event.GlobalEvent.Send(minedEntireForTest(uint64(i + 1)))
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Fatalf("send %d took %v behind a never-reading client", i, d)
		}
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscription of a never-reading client was not torn down")
	}
}

// A failed notification ends the subscription.
func TestMinedBlockNotifyErrorEndsSubscription(t *testing.T) {
	done, _ := startMinedBlockPump(t, func(interface{}) error { return errors.New("write failed") })
	event.GlobalEvent.Send(minedEntireForTest(1))
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscription survived a failed notification")
	}
}

// A reading client receives every notification, and unsubscribing ends the pump.
func TestMinedBlockReadingClientReceives(t *testing.T) {
	got := make(chan uint64, 8)
	done, unsubscribe := startMinedBlockPump(t, func(data interface{}) error {
		got <- data.(state.EntireCode).Entire.Header.Number.Uint64()
		return nil
	})
	for i := uint64(1); i <= 3; i++ {
		event.GlobalEvent.Send(minedEntireForTest(i))
		select {
		case n := <-got:
			if n != i {
				t.Fatalf("notified block %d, want %d", n, i)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("block %d not notified", i)
		}
	}
	close(unsubscribe)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("unsubscribe did not end the pump")
	}
}
