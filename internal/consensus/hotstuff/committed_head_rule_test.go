// Committed-head vote rule (committed_head_rule.go): the verdict, the
// missing marker (condition 3) and the restart floor under a lowered marker
// (condition 7).
package hotstuff

import (
	"errors"
	"sync"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// fakeCommittedChain is a CommittedChainReader over in-memory tables: the
// committed-head marker, headers and the canonical table.
type fakeCommittedChain struct {
	mu        sync.Mutex
	headers   map[types.Hash]fcHeader
	canonical map[uint64]types.Hash
	head      types.Hash
	present   bool
	atGenesis bool
	headErr   error
}

type fcHeader struct {
	num    uint64
	parent types.Hash
}

// newFakeCommittedChain holds genesis (at height 0, canonical) and no marker.
func newFakeCommittedChain(genesis types.Hash) *fakeCommittedChain {
	return &fakeCommittedChain{
		headers:   map[types.Hash]fcHeader{genesis: {}},
		canonical: map[uint64]types.Hash{0: genesis},
		atGenesis: true,
	}
}

// add stores h's header on parent; nothing when parent's header is not
// stored (a member that missed it cannot store the child either).
func (c *fakeCommittedChain) add(h, parent types.Hash) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.headers[parent]
	if !ok {
		return
	}
	c.headers[h] = fcHeader{num: p.num + 1, parent: parent}
}

// commit moves the marker to h and makes its lineage canonical.
func (c *fakeCommittedChain) commit(h types.Hash) {
	c.mu.Lock()
	defer c.mu.Unlock()
	hdr, ok := c.headers[h]
	if !ok {
		panic("fakeCommittedChain: committed header not stored")
	}
	c.head, c.present = h, true
	c.atGenesis = c.atGenesis && hdr.num == 0
	for cur := h; ; {
		c.canonical[hdr.num] = cur
		if hdr.num == 0 {
			return
		}
		cur = hdr.parent
		hdr = c.headers[cur]
	}
}

// setHead moves the marker only (a lowered marker; canonical rows above it
// are truncated).
func (c *fakeCommittedChain) setHead(h types.Hash) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.head, c.present = h, true
	for n := range c.canonical {
		if n > c.headers[h].num {
			delete(c.canonical, n)
		}
	}
}

func (c *fakeCommittedChain) CommittedHead() (uint64, types.Hash, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.headErr != nil {
		return 0, types.Hash{}, true, c.headErr
	}
	if !c.present {
		return 0, types.Hash{}, false, nil
	}
	return c.headers[c.head].num, c.head, true, nil
}

func (c *fakeCommittedChain) AtGenesis() (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.atGenesis, nil
}

func (c *fakeCommittedChain) HeaderInfo(h types.Hash) (uint64, types.Hash, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	hdr, ok := c.headers[h]
	return hdr.num, hdr.parent, ok
}

func (c *fakeCommittedChain) CanonicalHash(n uint64) (types.Hash, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h, ok := c.canonical[n]
	return h, ok
}

func chHash(tag byte, n byte) types.Hash { return types.Hash{0xC4, tag, n} }

// chVerdict runs the verdict under the engine lock.
func chVerdict(e *ConsensusEngine, h types.Hash) headVerdict {
	e.mu.Lock()
	defer e.mu.Unlock()
	v, _, _ := e.checkCommittedHead(h)
	return v
}

func chLink(e *ConsensusEngine, h, parent types.Hash) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.recordCommittedHeadParent(h, parent)
}

func TestCommittedHeadVerdict(t *testing.T) {
	setup := newTestSetup(t, 4)
	g := chHash(0, 0)
	a := func(n byte) types.Hash { return chHash('a', n) }
	s := func(n byte) types.Hash { return chHash('s', n) }
	// G - A1 - A2 - A3 (C) - A4 - A5; S3 (on A2) - S4 - S5 stored too.
	build := func() *fakeCommittedChain {
		c := newFakeCommittedChain(g)
		c.add(a(1), g)
		for n := byte(2); n <= 5; n++ {
			c.add(a(n), a(n-1))
		}
		c.add(s(3), a(2))
		c.add(s(4), s(3))
		c.add(s(5), s(4))
		c.commit(a(3))
		return c
	}

	t.Run("engine links and stored headers", func(t *testing.T) {
		e, _ := newTestEngine(t, setup, 0)
		e.SetCommittedChain(build())
		chLink(e, a(5), a(4))
		chLink(e, a(4), a(3))
		chLink(e, s(4), s(3))
		chLink(e, s(3), a(2))
		chLink(e, chHash('y', 1), chHash('u', 1)) // child of an unknown block
		for _, c := range []struct {
			name string
			h    types.Hash
			want headVerdict
		}{
			{"C itself", a(3), headAllow},
			{"child of C", a(4), headAllow},
			{"grandchild by links", a(5), headAllow},
			{"canonical ancestor", a(2), headAllow},
			{"genesis", g, headAllow},
			{"sibling of C", s(3), headRefuse},
			{"descendant of a sibling (links)", s(4), headRefuse},
			{"descendant of a sibling (stored)", s(5), headRefuse},
			{"unknown block", chHash('x', 1), headWait},
			{"child of an unknown block", chHash('y', 1), headWait},
		} {
			if got := chVerdict(e, c.h); got != c.want {
				t.Errorf("%s: %v, want %v", c.name, got, c.want)
			}
		}
	})

	t.Run("stored headers only", func(t *testing.T) {
		e, _ := newTestEngine(t, setup, 0)
		e.SetCommittedChain(build())
		if got := chVerdict(e, a(5)); got != headAllow {
			t.Fatalf("A5: %v", got)
		}
		if got := chVerdict(e, s(5)); got != headRefuse {
			t.Fatalf("S5: %v", got)
		}
	})

	t.Run("below C without a canonical row", func(t *testing.T) {
		c := build()
		delete(c.canonical, 2)
		delete(c.canonical, 1)
		e, _ := newTestEngine(t, setup, 0)
		e.SetCommittedChain(c)
		if got := chVerdict(e, a(2)); got != headAllow {
			t.Fatalf("A2 with canonical[2] missing, C's lineage stored: %v, want allow", got)
		}
		delete(c.headers, a(2))
		if got := chVerdict(e, a(1)); got != headWait {
			t.Fatalf("A1 with canonical[1] and A2's header missing: %v, want wait", got)
		}
	})

	t.Run("walk bound", func(t *testing.T) {
		e, _ := newTestEngine(t, setup, 0)
		e.SetCommittedChain(build())
		prev := chHash('w', 0)
		for i := 1; i <= chMaxWalk+2; i++ {
			h := types.Hash{0xC4, 'w', byte(i), byte(i >> 8)}
			chLink(e, prev, h)
			prev = h
		}
		if got := chVerdict(e, chHash('w', 0)); got != headWait {
			t.Fatalf("a walk past the bound: %v, want wait", got)
		}
	})

	// Condition 3: no marker allows only on a chain at genesis.
	t.Run("missing marker", func(t *testing.T) {
		e, _ := newTestEngine(t, setup, 0)
		c := newFakeCommittedChain(g)
		e.SetCommittedChain(c)
		if got := chVerdict(e, chHash('x', 2)); got != headAllow {
			t.Fatalf("genesis chain, no marker: %v, want allow", got)
		}
		c.add(a(1), g) // a block stored but nothing committed: still genesis
		if got := chVerdict(e, chHash('x', 2)); got != headAllow {
			t.Fatalf("uncommitted block stored, no marker: %v, want allow", got)
		}
		c.atGenesis = false // a committed chain whose marker is gone
		if got := chVerdict(e, chHash('x', 2)); got != headWait {
			t.Fatalf("chain with blocks, no marker: %v, want wait", got)
		}
		c.headErr = errors.New("read failed")
		if got := chVerdict(e, a(1)); got != headWait {
			t.Fatalf("unreadable marker: %v, want wait", got)
		}
	})

	// Condition 7: a marker lowered below the committed QC the restart
	// verified is not taken as the committed head.
	t.Run("restart floor under a lowered marker", func(t *testing.T) {
		c := build()
		c.add(chHash('z', 2), a(1))
		c.setHead(a(1)) // alignCanonicalToAppliedOnStartup pulled it back
		e, _ := newTestEngine(t, setup, 0)
		e.SetCommittedChain(c)
		if got := chVerdict(e, s(3)); got != headAllow {
			t.Fatalf("fixture: S3 against the lowered marker alone: %v, want allow", got)
		}
		e.mu.Lock()
		e.noteRestartCommitted(&QuorumCertificate{View: 9, BlockHash: a(3)})
		e.mu.Unlock()
		for _, c := range []struct {
			name string
			h    types.Hash
			want headVerdict
		}{
			{"sibling of the restart C", s(3), headRefuse},
			{"child of the restart C", a(4), headAllow},
			{"C's ancestor above the marker (row truncated)", a(2), headAllow},
			{"sibling above the marker at C's ancestor height", chHash('z', 2), headRefuse},
		} {
			if got := chVerdict(e, c.h); got != c.want {
				t.Errorf("%s: %v, want %v", c.name, got, c.want)
			}
		}
		// The marker reaching C retires the floor.
		c.commit(a(4))
		if got := chVerdict(e, a(5)); got != headAllow {
			t.Fatalf("A5 after the marker passed C: %v", got)
		}
		e.mu.Lock()
		rc := e.ch.restartCommitted
		e.mu.Unlock()
		if rc != (types.Hash{}) {
			t.Fatalf("restart floor kept after the marker passed it: %x", rc)
		}
	})
}
