package prometheus

import (
	"sync"
	"testing"
)

// Under the race detector: a value is set, moved and read from several
// goroutines, whether or not it was declared a gauge.
func TestSetFromSeveralGoroutines(t *testing.T) {
	setFromSeveral(t, "test_gauge_several_goroutines", true)
	setFromSeveral(t, "test_counter_several_goroutines")
}

func setFromSeveral(t *testing.T, name string, isGauge ...bool) {
	g := GetOrCreateCounter(name, isGauge...)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				g.Set(uint64(i))
				g.Inc()
				g.Dec()
				g.Add(-1)
				g.Get()
			}
		}()
	}
	wg.Wait()
	g.Set(3)
	g.Add(2)
	g.Dec()
	if g.Get() != 4 || g != GetOrCreateCounter(name, isGauge...) {
		t.Fatalf("%s is %d, want 4", name, g.Get())
	}
	const top = ^uint64(0) // over the range of an int
	for _, n := range []uint64{top, 0, 1 << 63, 7} {
		if g.Set(n); g.Get() != n {
			t.Fatalf("%s is %d, want %d", name, g.Get(), n)
		}
	}
}
