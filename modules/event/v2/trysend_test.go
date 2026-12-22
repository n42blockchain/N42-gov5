package v2

import (
	"sync"
	"testing"
	"time"

	"github.com/n42blockchain/N42/lib/metrics"
)

type tryHead struct{ N int }

// A subscriber that never reads must not delay TrySend: the unbuffered one is
// dropped (and counted), the full buffered one keeps only the newest values,
// and a reading subscriber receives every value in order.
func TestEventTrySendNeverBlocks(t *testing.T) {
	var ev Event
	defer ev.Close()

	stuckUnbuffered := make(chan tryHead)
	stuckBuffered := make(chan tryHead, 2)
	reader := make(chan tryHead, 4)
	for _, ch := range []chan tryHead{stuckUnbuffered, stuckBuffered, reader} {
		if _, err := ev.Subscribe(ch); err != nil {
			t.Fatal(err)
		}
	}

	var got []int
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for v := range reader {
			got = append(got, v.N)
		}
	}()

	dropped := metrics.GetOrCreateCounter(`event_trysend_dropped_total{type="v2.tryHead"}`)
	before := dropped.GetValue()
	const n = 100
	for i := 1; i <= n; i++ {
		start := time.Now()
		nsent, ndropped := ev.TrySend(tryHead{N: i})
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Fatalf("TrySend %d took %v", i, d)
		}
		if ndropped < 1 {
			t.Fatalf("TrySend %d: unbuffered stuck subscriber not dropped (sent %d)", i, nsent)
		}
	}
	if d := dropped.GetValue() - before; d < n {
		t.Fatalf("dropped metric rose by %v, want >= %d", d, n)
	}

	// The stuck buffered subscriber holds the two newest values.
	if a, b := <-stuckBuffered, <-stuckBuffered; a.N != n-1 || b.N != n {
		t.Fatalf("buffered stuck subscriber holds %d,%d, want %d,%d", a.N, b.N, n-1, n)
	}

	// The reader got the newest value last and saw values in ascending order.
	// Unsubscribe, then let the reader drain what is still buffered.
	ev.Close()
	close(reader)
	wg.Wait()
	if len(got) == 0 || got[len(got)-1] != n {
		t.Fatalf("reader's last value %v, want %d", got, n)
	}
	for i := 1; i < len(got); i++ {
		if got[i] <= got[i-1] {
			t.Fatalf("reader saw values out of order: %v", got)
		}
	}
}

// TrySend must not wait behind a blocking Send stuck on a subscriber.
func TestFeedTrySendDoesNotWaitOnBlockedSend(t *testing.T) {
	var feed Feed
	stuck := make(chan int)
	other := make(chan int, 1)
	sub1, _ := feed.Subscribe(stuck)
	sub2, _ := feed.Subscribe(other)
	defer sub2.Unsubscribe()

	sendDone := make(chan struct{})
	go func() {
		feed.Send(1) // blocks on stuck
		close(sendDone)
	}()
	time.Sleep(20 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		feed.TrySend(2)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("TrySend waited behind a blocked Send")
	}
	if v := <-other; v != 2 {
		t.Fatalf("other subscriber holds %d, want the newest value 2", v)
	}
	sub1.Unsubscribe()
	<-sendDone
}

// After Unsubscribe returns, TrySend never delivers to the channel, so the
// subscriber may close it.
func TestFeedTrySendAfterUnsubscribeThenClose(t *testing.T) {
	var feed Feed
	ch := make(chan int, 1)
	sub, _ := feed.Subscribe(ch)
	sub.Unsubscribe()
	close(ch)
	if nsent, ndropped, _ := feed.TrySend(1); nsent != 0 || ndropped != 0 {
		t.Fatalf("TrySend reached an unsubscribed channel: sent %d dropped %d", nsent, ndropped)
	}
}
