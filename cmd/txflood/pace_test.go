package main

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Two fast generators and a slow one: none may run more than the window ahead.
func TestFramePaceKeepsGeneratorsTogether(t *testing.T) {
	const n, frames, window = 3, 60, 4
	path := filepath.Join(t.TempDir(), "pace")
	var at [n]atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < n; g++ {
		p, err := openPace(path, g, n, window)
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := int64(0); k < frames; k++ {
				p.wait(k)
				for o := range at {
					if behind := k - at[o].Load(); behind > window {
						t.Errorf("generator %d sends frame %d, %d ahead of %d", g, k, behind, o)
					}
				}
				if g == 0 {
					time.Sleep(time.Millisecond)
				}
				at[g].Store(k + 1)
				p.accepted(k)
			}
		}()
	}
	wg.Wait()
}

func TestOpenPaceRejectsBadShape(t *testing.T) {
	for _, c := range []struct {
		index, n int
		window   int64
	}{{3, 3, 1}, {-1, 3, 1}, {0, 0, 1}, {0, 1, 0}} {
		if _, err := openPace(filepath.Join(t.TempDir(), "pace"), c.index, c.n, c.window); err == nil {
			t.Errorf("index %d of %d, window %d accepted", c.index, c.n, c.window)
		}
	}
}
