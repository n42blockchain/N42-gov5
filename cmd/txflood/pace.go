package main

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// framePace keeps several generators at the same place of their corpora. Each
// one has its own accounts, so a block filled by a few that ran ahead touches
// few accounts. The file holds one counter of accepted frames per generator.
type framePace struct {
	done   []atomic.Int64
	index  int
	window int64
}

// openPace maps path (created on first use, all counters zero) for n generators.
func openPace(path string, index, n int, window int64) (*framePace, error) {
	if n < 1 || index < 0 || index >= n || window < 1 {
		return nil, fmt.Errorf("pace: index %d of %d, window %d", index, n, window)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := f.Truncate(int64(n) * 8); err != nil {
		return nil, err
	}
	b, err := unix.Mmap(int(f.Fd()), 0, n*8, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	return &framePace{done: unsafe.Slice((*atomic.Int64)(unsafe.Pointer(&b[0])), n), index: index, window: window}, nil
}

// wait returns once every generator has had frame k-window accepted.
func (p *framePace) wait(k int64) {
	for i := range p.done {
		for p.done[i].Load() < k-p.window+1 {
			time.Sleep(200 * time.Microsecond)
		}
	}
}

// accepted records that frame k of this generator is delivered (or given up)
// at every peer. With several peers two frames may end at the same moment in
// different goroutines, so the counter only goes up.
func (p *framePace) accepted(k int64) {
	d := &p.done[p.index]
	for old := d.Load(); old < k+1 && !d.CompareAndSwap(old, k+1); old = d.Load() {
	}
}
