// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
)

// A long gap is fetched in consecutive windows, each block requested and
// executed once, and the round keeps going past the window cap.
func TestCatchUpWindowsCoverGapOnce(t *testing.T) {
	t.Cleanup(setCatchUpWindowForTest(64))
	all := harnessBase(300)
	chain := newHarnessChain(all[:1]...)
	net := newHarnessNet(t, chain)
	p := net.addPeer(300, harnessHonest, all...)

	net.svc.catchUpTo(300, []peer.ID{p.id})

	if got := chain.headNumber(); got != 300 {
		t.Fatalf("head = %d, want 300", got)
	}
	ranges := p.askedRanges()
	next := uint64(1)
	for _, r := range ranges {
		if r[0] != next || r[1]-r[0]+1 > 64 {
			t.Fatalf("ranges = %v, want consecutive windows of at most 64 from 1", ranges)
		}
		next = r[1] + 1
	}
	if next != 301 {
		t.Fatalf("ranges = %v, want them to end at 300", ranges)
	}
	chain.mu.Lock()
	defer chain.mu.Unlock()
	for h, n := range chain.perHash {
		if n != 1 {
			t.Fatalf("block %x executed %d times", h[:4], n)
		}
	}
}

// While a window executes the next one is already in transfer: the import of
// each window but the last waits here for the request of the next. Without the
// overlap that request comes only after the import.
func TestCatchUpPrefetchOverlapsFetchWithImport(t *testing.T) {
	const window, target, limit = 50, 200, 10 * time.Second
	t.Cleanup(setCatchUpWindowForTest(window))
	all := harnessBase(target)
	chain := newHarnessChain(all[:1]...)
	net := newHarnessNet(t, chain)
	p := net.addPeer(target, harnessHonest, all...)
	late := false
	chain.beforeInsert = func(blocks []block.IBlock) {
		w := int(blocks[0].Number64().Uint64()-1) / window // 0 is the first window
		for t0 := time.Now(); !late && w < target/window-1 && p.askedCount() < w+2; time.Sleep(time.Millisecond) {
			late = time.Since(t0) > limit
		}
	}

	net.svc.catchUpTo(target, []peer.ID{p.id})

	if late {
		t.Fatalf("a window was imported for %v without a request of the next one", limit)
	}
	if got := chain.headNumber(); got != target {
		t.Fatalf("head = %d, want %d", got, target)
	}
	if n := p.askedCount(); n != target/window {
		t.Fatalf("peer asked %d times, want %d (each window once)", n, target/window)
	}
}

// A prefetch is used only for exactly the request it was made for.
func TestCatchUpPrefetchMatchesExactRequest(t *testing.T) {
	all := harnessBase(40)
	chain := newHarnessChain(all[:1]...)
	net := newHarnessNet(t, chain)
	t.Cleanup(setCatchUpWindowForTest(10))
	p := net.addPeer(40, harnessHonest, all...)
	q := net.addPeer(40, harnessHonest, all...)

	net.svc.startCatchUpPrefetch(p.id, 11, 40)
	if got := net.svc.takeCatchUpPrefetch(q.id, rangeReq(11, 10, 1)); got != nil {
		t.Fatal("prefetch from p served a request to q")
	}
	net.svc.startCatchUpPrefetch(p.id, 11, 40)
	if got := net.svc.takeCatchUpPrefetch(p.id, rangeReq(12, 10, 1)); got != nil {
		t.Fatal("prefetch at 11 served a request at 12")
	}
	net.svc.startCatchUpPrefetch(p.id, 11, 40)
	got := net.svc.takeCatchUpPrefetch(p.id, rangeReq(11, 10, 1))
	if got == nil {
		t.Fatal("matching prefetch not served")
	}
	<-got.done
	if got.err != nil || len(got.blocks) != 10 || got.blocks[0].Number64().Uint64() != 11 {
		t.Fatalf("prefetch result: %d blocks, err %v", len(got.blocks), got.err)
	}
	// The window is bounded by the target.
	net.svc.startCatchUpPrefetch(p.id, 35, 40)
	if got := net.svc.takeCatchUpPrefetch(p.id, rangeReq(35, 6, 1)); got == nil || got.count != 6 {
		t.Fatal("prefetch near the target not bounded by it")
	}
	net.svc.startCatchUpPrefetch(p.id, 41, 40)
	if got := net.svc.takeCatchUpPrefetch(p.id, rangeReq(41, 1, 1)); got != nil {
		t.Fatal("prefetch above the target")
	}
}
