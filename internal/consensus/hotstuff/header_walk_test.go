// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// longChain is genesis, C at height 1 (the marker), n blocks on C, and a branch of
// the same length on a sibling of C. Blocks above C have no canonical row.
type longChain struct {
	*fakeCommittedChain
	c, other types.Hash
}

func lcHash(tag byte, i int) types.Hash {
	return types.Hash{0xC5, tag, byte(i >> 16), byte(i >> 8), byte(i)}
}

func newLongChain(n int) *longChain {
	g := chHash(0, 0)
	l := &longChain{newFakeCommittedChain(g), lcHash('a', 1), lcHash('s', 1)}
	for _, tag := range []byte{'a', 's'} {
		prev := g
		for i := 1; i <= n+1; i++ {
			l.add(lcHash(tag, i), prev)
			prev = lcHash(tag, i)
		}
	}
	l.commit(l.c)
	return l
}

// checksUntilDecided asks for the verdict of h until it is no wait.
func checksUntilDecided(t *testing.T, e *ConsensusEngine, l *longChain, h types.Hash) (headVerdict, int) {
	t.Helper()
	for i := 1; i <= 50; i++ {
		before := l.headerReads()
		v := chVerdict(e, h)
		if n := l.headerReads() - before; n > chMaxWalk+4 {
			t.Fatalf("check %d read %d headers, want at most %d", i, n, chMaxWalk+4)
		}
		if v != headWait {
			return v, i
		}
	}
	t.Fatal("the walk does not end")
	return headWait, 0
}

// The marker is far below the block voted on, and the canonical table does not
// help: the walk goes on over several checks, ends, and is not made again.
func TestLongWalkEnds(t *testing.T) {
	const n = 3*chMaxWalk + 100
	e, _ := newP1Engine(t, newTestSetup(t, 4), 0)
	l := newLongChain(n + 40)
	e.SetCommittedChain(l)
	if v, checks := checksUntilDecided(t, e, l, lcHash('a', n)); v != headAllow || checks != 4 {
		t.Fatalf("%v after %d checks, want allow after 4", v, checks)
	}
	for i := n; i < n+40; i++ { // the blocks that follow, and one beside each
		sibling := lcHash('b', i)
		l.add(sibling, lcHash('a', i-1))
		for _, h := range []types.Hash{lcHash('a', i), sibling} {
			before := l.headerReads()
			if v := chVerdict(e, h); v != headAllow {
				t.Fatalf("block %d: %v", i, v)
			}
			if r := l.headerReads() - before; r > 3*walkNear {
				t.Fatalf("block %d read %d headers", i, r)
			}
		}
	}
	if v, _ := checksUntilDecided(t, e, l, lcHash('s', n)); v != headRefuse {
		t.Fatalf("a long branch beside the commit: %v, want refuse", v)
	}
}

// The canonical table holds both blocks: one check is enough, whatever the length.
func TestLongWalkOnTheCanonicalTable(t *testing.T) {
	const n = 3 * chMaxWalk
	e, _ := newP1Engine(t, newTestSetup(t, 4), 0)
	l := newLongChain(n)
	e.SetCommittedChain(l)
	for i := 1; i <= n; i++ {
		l.canonical[uint64(i)] = lcHash('a', i)
	}
	before := l.headerReads()
	if v := chVerdict(e, lcHash('a', n+1)); v != headAllow {
		t.Fatalf("%v, want allow", v)
	}
	if r := l.headerReads() - before; r > 2*walkNear {
		t.Fatalf("%d header reads", r)
	}
	if v, _ := checksUntilDecided(t, e, l, lcHash('s', n+1)); v != headRefuse {
		t.Fatalf("a branch the table does not hold: %v, want refuse", v)
	}
}

// A missing header stops the walk; the next checks ask for that header only.
func TestLongWalkWaitsAtAMissingHeader(t *testing.T) {
	const n, gap = 900, 100
	e, _ := newP1Engine(t, newTestSetup(t, 4), 0)
	l := newLongChain(n)
	e.SetCommittedChain(l)
	missing := l.headers[lcHash('a', gap)]
	delete(l.headers, lcHash('a', gap))
	chVerdict(e, lcHash('a', n))
	before := l.headerReads()
	if v := chVerdict(e, lcHash('a', n)); v != headWait {
		t.Fatalf("header missing: %v, want wait", v)
	}
	if r := l.headerReads() - before; r > 2*walkNear {
		t.Fatalf("a repeated check read %d headers", r)
	}
	l.headers[lcHash('a', gap)] = missing
	if v := chVerdict(e, lcHash('a', n)); v != headAllow {
		t.Fatalf("header here: %v, want allow", v)
	}
}

// Other chains keep the bound.
func TestLongWalkOffProfile1Waits(t *testing.T) {
	e, _ := newTestEngine(t, newTestSetup(t, 4), 0)
	l := newLongChain(chMaxWalk + 10)
	e.SetCommittedChain(l)
	for range 3 {
		if v := chVerdict(e, lcHash('a', chMaxWalk+10)); v != headWait {
			t.Fatalf("%v, want wait", v)
		}
	}
}

// The start compares a recorded commit far above the marker with it, too.
func TestRestartCommitFarAboveTheMarkerIsChecked(t *testing.T) {
	const n = chMaxWalk + 100
	e, _ := newP1Engine(t, newTestSetup(t, 4), 0)
	e.SetCommittedChain(newLongChain(n))
	e.mu.Lock()
	defer e.mu.Unlock()
	for tag, want := range map[byte]error{'a': nil, 's': ErrRestartCommittedConflictsMarker} {
		err := e.checkRestartCommittedAgainstMarkerLocked(&QuorumCertificate{View: 9, BlockHash: lcHash(tag, n)}, "test")
		if !errors.Is(err, want) {
			t.Fatalf("branch %c: %v, want %v", tag, err, want)
		}
	}
}
