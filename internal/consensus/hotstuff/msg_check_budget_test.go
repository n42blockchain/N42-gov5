package hotstuff

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

func TestCheckBudget(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	const m0, m1, s0, s1 = peer.ID("member 0"), peer.ID("member 1"), peer.ID("stranger 0"), peer.ID("stranger 1")
	b := newCheckBudget([]peer.ID{m0, m1}, now)
	want := func(what string, id peer.ID, d time.Duration) {
		t.Helper()
		if got := b.due(id, now); got != d {
			t.Errorf("%s: due %v, want %v", what, got, d)
		}
	}
	want("nothing failed yet", m0, 0)

	b.failed(m0, checkBurst, now)
	want("the burst is spent, not exceeded", m0, 0)
	b.failed(m0, time.Millisecond, now)
	want("1 ms above it, at a twentieth", m0, checkShareConfigured*time.Millisecond)
	want("another member", m1, 0)
	want("strangers", s0, 0)
	now = now.Add(checkShareConfigured * time.Millisecond)
	want("after the wait", m0, 0)

	// All strangers share one bucket, and connecting again does not help.
	b.failed(s0, checkBurst+2*time.Millisecond, now)
	want("a stranger that sent nothing", s1, 2*checkShareStrangers*time.Millisecond)
	want("a member beside them", m1, 0)

	// A long silence saves no more than one burst; a clock that steps back
	// takes nothing.
	now = now.Add(time.Hour)
	b.failed(s0, checkBurst+time.Millisecond, now)
	want("after an hour", s0, checkShareStrangers*time.Millisecond)
	b.failed(s0, 0, now.Add(-time.Hour))
	want("clock back", s0, checkShareStrangers*time.Millisecond)

	if len(b.peers) != 2 {
		t.Errorf("%d buckets, want the 2 configured ones", len(b.peers))
	}
}

func TestGoodChecks(t *testing.T) {
	g := newGoodChecks()
	key := func(i int) [32]byte { return goodKey(1, []byte{byte(i), byte(i >> 8)}) }
	for i := 0; i <= goodChecksMax; i++ {
		g.add(key(i))
		g.add(key(i)) // a repeat takes no place
	}
	if g.has(key(0)) || !g.has(key(1)) || !g.has(key(goodChecksMax)) {
		t.Error("the oldest entry, and only it, makes room")
	}
	if len(g.have) != goodChecksMax || len(g.ring) != goodChecksMax {
		t.Errorf("%d and %d entries, want %d", len(g.have), len(g.ring), goodChecksMax)
	}
	if goodKey(1, []byte("ab"), []byte("c")) == goodKey(1, []byte("a"), []byte("bc")) ||
		goodKey(1, []byte("a")) == goodKey(2, []byte("a")) {
		t.Error("two different checks have the same name")
	}
}
