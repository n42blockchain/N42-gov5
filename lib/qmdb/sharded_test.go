// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package qmdb

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"lukechampine.com/blake3"
)

func shKey(i uint64) Hash {
	var s [8]byte
	for j := 0; j < 8; j++ {
		s[j] = byte(i >> (8 * j))
	}
	return Hash(blake3.Sum256(s[:]))
}

func shVal(i, r uint64) []byte {
	b := make([]byte, 32)
	for j := 0; j < 8; j++ {
		b[31-j] = byte((i*1000 + r) >> (8 * j))
	}
	return b
}

// TestShardedDeterminism: the same canonically-ordered batches produce the
// same world root regardless of HOW they are applied (sequential Set vs
// parallel ApplyBatch) — the cross-node agreement requirement.
func TestShardedDeterminism(t *testing.T) {
	a, _ := NewSharded(16)
	b, _ := NewSharded(16)

	var ops []Op
	for i := uint64(0); i < 20000; i++ {
		ops = append(ops, Op{KeyHash: shKey(i), Value: shVal(i, 0)})
	}
	// a: sequential routing; b: parallel batch.
	for _, op := range ops {
		a.Set(op.KeyHash, op.Value)
	}
	ra := a.Root()
	rb := b.ApplyBatch(ops)
	if ra != rb {
		t.Fatalf("sequential %x != parallel %x", ra[:8], rb[:8])
	}

	// Churn batches with deletes, applied in the same per-shard order.
	var churn []Op
	for i := uint64(0); i < 5000; i++ {
		churn = append(churn, Op{KeyHash: shKey(i * 3 % 20000), Value: shVal(i, 1)})
		if i%10 == 0 {
			churn = append(churn, Op{KeyHash: shKey(i * 7 % 20000)}) // delete
		}
	}
	for _, op := range churn {
		if len(op.Value) == 0 {
			a.Delete(op.KeyHash)
		} else {
			a.Set(op.KeyHash, op.Value)
		}
	}
	ra = a.Root()
	rb = b.ApplyBatch(churn)
	if ra != rb {
		t.Fatalf("churn: sequential %x != parallel %x", ra[:8], rb[:8])
	}
}

// TestShardedProofRoundTrip: proofs verify against the world root and reject
// tampering; absent keys yield no proof.
func TestShardedProofRoundTrip(t *testing.T) {
	tr, _ := NewSharded(16)
	var ops []Op
	for i := uint64(0); i < 8000; i++ {
		ops = append(ops, Op{KeyHash: shKey(i), Value: shVal(i, 0)})
	}
	root := tr.ApplyBatch(ops)

	for i := uint64(0); i < 8000; i += 97 {
		p, ok := tr.GetProof(shKey(i))
		if !ok {
			t.Fatalf("no proof for live key %d", i)
		}
		if !VerifyShardedProof(root, p) {
			t.Fatalf("proof for key %d does not verify", i)
		}
		// Tamper value.
		p.Inner.Value[0] ^= 0xff
		if VerifyShardedProof(root, p) {
			t.Fatalf("tampered proof for key %d accepted", i)
		}
	}
	var absent Hash
	absent[0] = 0xaa
	absent[31] = 0x55
	if _, ok := tr.GetProof(absent); ok {
		t.Fatal("proof produced for absent key")
	}
}

// TestShardedFlushLoadRoundTrip: persistence with per-shard key prefixes
// reproduces the exact world root on reload.
func TestShardedFlushLoadRoundTrip(t *testing.T) {
	tr, _ := NewSharded(4)
	var ops []Op
	for i := uint64(0); i < 6000; i++ {
		ops = append(ops, Op{KeyHash: shKey(i), Value: shVal(i, 0)})
	}
	root := tr.ApplyBatch(ops)

	store := newMapStore()
	if _, _, err := tr.FlushTo(store, nil); err != nil {
		t.Fatalf("flush: %v", err)
	}

	re, _ := NewSharded(4)
	if err := re.LoadFrom(store); err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := re.Root(); got != root {
		t.Fatalf("reloaded root %x != %x", got[:8], root[:8])
	}
	// Reloaded tree keeps proving.
	p, ok := re.GetProof(shKey(123))
	if !ok || !VerifyShardedProof(root, p) {
		t.Fatal("reloaded proof failed")
	}
}

// TestShardedScaling reports the parallel speedup of ApplyBatch vs the
// single-tree baseline on an identical churn workload (informational; run
// with -v).
func TestShardedScaling(t *testing.T) {
	if testing.Short() {
		t.Skip("scaling measurement")
	}
	const keys = 1_000_000
	const blocks = 200
	const perBlock = 2000

	rng := uint64(0x243F6A8885A308D3)
	next := func() uint64 { rng = rng*6364136223846793005 + 1442695040888963407; return rng >> 11 }

	// Pre-generate the seed and every block's ops OUTSIDE the timed regions —
	// serial keygen (a blake3 per key) inside the loop was ~30% of wall time
	// and capped the apparent scaling (Amdahl), measuring the harness, not the
	// tree.
	seed := make([]Op, keys)
	for i := uint64(0); i < keys; i++ {
		seed[i] = Op{KeyHash: shKey(i), Value: shVal(i, 0)}
	}
	blockOps := make([][]Op, blocks)
	for b := range blockOps {
		blockOps[b] = make([]Op, perBlock)
		for op := 0; op < perBlock; op++ {
			k := next() % keys
			blockOps[b][op] = Op{KeyHash: shKey(k), Value: shVal(k, uint64(b)+1)}
		}
	}

	// Baseline: single tree, identical op sequence.
	single := New()
	for i := range seed {
		single.Set(seed[i].KeyHash, seed[i].Value)
	}
	single.Root()
	t0 := time.Now()
	for b := 0; b < blocks; b++ {
		single.BeginLeafBatch()
		for i := range blockOps[b] {
			single.Set(blockOps[b][i].KeyHash, blockOps[b][i].Value)
		}
		single.EndLeafBatch()
		single.Root()
	}
	singleDur := time.Since(t0)

	for _, shards := range []int{4, 16, 64} {
		tr, _ := NewSharded(shards)
		tr.ApplyBatch(seed)
		t1 := time.Now()
		for b := 0; b < blocks; b++ {
			tr.ApplyBatch(blockOps[b])
		}
		dur := time.Since(t1)
		fmt.Printf("  [scaling] shards=%-3d  %d upd in %s = %.2fM upd/s  (single: %s = %.2fM upd/s, speedup %.1fx, cores=%d)\n",
			shards, blocks*perBlock, dur.Round(time.Millisecond),
			float64(blocks*perBlock)/dur.Seconds()/1e6,
			singleDur.Round(time.Millisecond),
			float64(blocks*perBlock)/singleDur.Seconds()/1e6,
			float64(singleDur)/float64(dur), runtime.GOMAXPROCS(0))
	}
}

func TestShardPoolRepeatedDispatchDoesNotLoseWakeups(t *testing.T) {
	oldProcs := runtime.GOMAXPROCS(4)
	t.Cleanup(func() { runtime.GOMAXPROCS(oldProcs) })

	tr, err := NewSharded(16)
	if err != nil {
		t.Fatal(err)
	}
	var rounds atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 5_000; i++ {
			tr.ApplyBatch(nil)
			rounds.Add(1)
		}
	}()
	if at, ok := waitWhileMoving(done, &rounds, 30*time.Second); !ok {
		t.Fatalf("shard pool lost a worker wakeup: nothing moved for 30 s after round %d", at)
	}
}

// waitWhileMoving waits for done, however long it takes, as long as count changes
// at least once in every still. It returns the last count, and false when it didn't.
func waitWhileMoving(done <-chan struct{}, count *atomic.Int64, still time.Duration) (int64, bool) {
	tick := time.NewTicker(still / 20)
	defer tick.Stop()
	last, since := count.Load(), time.Now()
	for {
		select {
		case <-done:
			return count.Load(), true
		case <-tick.C:
			if n := count.Load(); n != last {
				last, since = n, time.Now()
			} else if time.Since(since) >= still {
				return last, false
			}
		}
	}
}

func TestWaitWhileMoving(t *testing.T) {
	const still = 500 * time.Millisecond
	run := func(rounds int, stop bool) (int64, bool) {
		var count atomic.Int64
		done := make(chan struct{})
		go func() {
			for i := 0; i < rounds; i++ {
				time.Sleep(still / 10)
				count.Add(1)
			}
			if !stop {
				close(done)
			}
		}()
		return waitWhileMoving(done, &count, still)
	}
	if n, ok := run(20, false); !ok || n != 20 { // two seconds in all
		t.Errorf("slow, but moving: %d rounds, %v", n, ok)
	}
	if n, ok := run(3, true); ok || n != 3 {
		t.Errorf("stopped after three rounds: %d rounds, %v", n, ok)
	}
}
