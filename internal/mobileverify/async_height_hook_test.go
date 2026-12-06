package mobileverify

import (
	"sync/atomic"
	"testing"
	"time"
)

// Notify never waits on a slow callback, and the callback ends on the
// highest height notified.
func TestAsyncHeightHookDoesNotBlockAndKeepsNewest(t *testing.T) {
	release := make(chan struct{})
	var last atomic.Uint64
	h := NewAsyncHeightHook(func(n uint64) {
		<-release
		last.Store(n)
	})
	for i := uint64(1); i <= 100; i++ {
		start := time.Now()
		h.Notify(i)
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Fatalf("Notify %d took %v behind a stuck callback", i, d)
		}
	}
	close(release)
	h.Stop()
	if got := last.Load(); got != 100 {
		t.Fatalf("callback ended on height %d, want 100", got)
	}
	h.Notify(101) // after Stop: no-op, must not block
}
