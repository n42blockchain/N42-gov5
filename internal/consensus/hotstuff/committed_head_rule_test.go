// Committed-head vote rule (committed_head_rule.go): the verdict, the
// review shapes R2 and S131, the same-view residual of the C+E follow-up,
// the wait budget (condition 2), the missing marker (condition 3) and the
// restart floor under a lowered marker (condition 7).
package hotstuff

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

func memdbFor(t *testing.T) kv.RwDB { return memdb.NewTestDB(t) }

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
	reads     int                // HeaderInfo calls
	readOf    map[types.Hash]int // the same by block, counted if set
}

func (c *fakeCommittedChain) headerReads() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads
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
	c.reads++
	if c.readOf != nil {
		c.readOf[h]++
	}
	hdr, ok := c.headers[h]
	return hdr.num, hdr.parent, ok
}

func (c *fakeCommittedChain) BoundHeader(h types.Hash) (uint64, types.Hash, bool) {
	return c.HeaderInfo(h)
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
		rc := e.ch.aboveMarker
		e.mu.Unlock()
		if rc != (types.Hash{}) {
			t.Fatalf("restart floor kept after the marker passed it: %x", rc)
		}
	})
}

// chGenesisChain is the am48 fixture chain: genesis, B9 (height 1) and B10
// (height 2, committed), as the zz review scenarios name them.
func chGenesisChain() *fakeCommittedChain {
	c := newFakeCommittedChain(am48Genesis)
	c.add(lgB9, am48Genesis)
	c.add(lgB10, lgB9)
	c.commit(lgB10)
	return c
}

// R2 (lock guard review): the record is lost, the member is started with
// an operator floor, its lock is genesis, and B'(v) -- a sibling of its
// committed B10 -- is proposed above the floor. Without the rule it votes;
// with the rule it refuses.
func TestCommittedHeadRuleR2Shape(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		t.Run(mode, func(t *testing.T) {
			for _, rule := range []bool{false, true} {
				qc9 := am48QC(t, setup, mode, v-3, lgB9)
				n, err := zzStart(t, setup, mode, memdbFor(t), int64(v-2))
				if err != nil {
					t.Fatalf("start refused: %v", err)
				}
				endWithoutCommit(t, n.e)
				if rule {
					n.e.SetCommittedChain(chGenesisChain())
				}
				refused := metricCommittedHeadRefused.Get()
				votes := zzVotesForSibling(t, setup, n, mode, v, qc9)
				if !rule && votes != 1 {
					t.Fatalf("fixture: without the rule the sibling got %d votes, want 1", votes)
				}
				if rule {
					if votes != 0 {
						t.Fatalf("rule on: %d votes for the sibling of the committed block", votes)
					}
					if metricCommittedHeadRefused.Get() == refused {
						t.Fatal("refusal not counted")
					}
				}
			}
		})
	}
}

// S131 (2026-10-24): every record reset, a fresh engine with the genesis
// lock; the leader proposes, with the genesis justify, a sibling of the
// block this node committed (same height). With the rule: no vote.
func TestCommittedHeadRuleS131Shape(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		t.Run(mode, func(t *testing.T) {
			for _, rule := range []bool{false, true} {
				n, err := zzStart(t, setup, mode, memdbFor(t), 0)
				if err != nil {
					t.Fatalf("start refused: %v", err)
				}
				if rule {
					c := newFakeCommittedChain(am48Genesis)
					c.add(lgB9, am48Genesis) // f343: committed at height 1
					c.commit(lgB9)
					n.e.SetCommittedChain(c)
				}
				votes := chVotesForChild(t, setup, n, mode, v, lgBx, am48Genesis, GenesisQC())
				if !rule && votes != 1 {
					t.Fatalf("fixture: without the rule the sibling got %d votes, want 1", votes)
				}
				if rule && votes != 0 {
					t.Fatalf("rule on: %d votes for a sibling of the committed block", votes)
				}
				t.Logf("%s rule=%v: votes %d", mode, rule, votes)
			}
		})
	}
}

// C+E follow-up residual: after the same-view replacement (lock = C(v-2)
// for B10), a child of the old lock's block B10x justified by the old
// same-view QC passes the view-only rule. The committed-head rule refuses
// it: B10x is a sibling of the committed B10.
func TestCommittedHeadRuleClosesSameViewResidual(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		t.Run(mode, func(t *testing.T) {
			lock := am48QC(t, setup, mode, v-2, lgB10x)
			c := zzCommitQC(t, setup, mode, v-2, lgB10)
			db, path := lgStores(t, setup, mode, false)
			lgReplace(t, db, svRecord(v, lock, c))
			n, err := am48TryStart(t, setup, mode, db, path)
			if err != nil {
				t.Fatalf("start refused: %v", err)
			}
			chain := newFakeCommittedChain(am48Genesis)
			chain.add(lgB10, am48Genesis)
			chain.commit(lgB10)
			n.e.SetCommittedChain(chain)
			if votes := svVotesForChildOf(t, setup, n, mode, v, lock); votes != 0 {
				t.Fatalf("%d votes for a child of the replaced lock's block", votes)
			}
		})
	}
}

// chVotesForChild delivers block(v), a child of parent, justified by
// justify, and returns the node's Round-1 votes in v.
func chVotesForChild(t *testing.T, setup *testSetup, n *am48Node, mode string, v ViewNumber, block, parent types.Hash, justify QuorumCertificate) int {
	t.Helper()
	n.e.mu.Lock()
	if n.e.roundState.CurrentView() < v {
		if err := n.e.advanceToView(v); err != nil {
			t.Fatal(err)
		}
	}
	n.e.mu.Unlock()
	drainOutputs(n.ch)
	am48Imported(n.e, mode, v, block, parent)
	if err := p1Deliver(n.e, MsgProposal, am48Proposal(setup, n.e, mode, v, block, justify)); err != nil {
		t.Logf("proposal %x(%d): %v", block[:3], v, err)
	}
	return am48Outs(n.ch, v).vote
}

// Condition 2: a wait never becomes an allow by the timer. When the budget
// ends the vote is dropped, and an ancestry resolved afterwards brings no
// vote in that view. Before the budget ends, the resolution casts it.
func TestCommittedHeadWaitBudget(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	prevInterval, prevAttempts := chRetryInterval, chRetryMaxAttempts
	t.Cleanup(func() { chRetryInterval, chRetryMaxAttempts = prevInterval, prevAttempts })
	gap := chHash('g', 1) // the missing link between B9 and the proposal

	// start brings an engine to the wait, with the given time between two checks.
	start := func(t *testing.T, interval time.Duration, attempts int) *am48Node {
		chRetryInterval, chRetryMaxAttempts = interval, attempts
		n, err := zzStart(t, setup, "legacy", memdbFor(t), int64(v-2))
		if err != nil {
			t.Fatalf("start refused: %v", err)
		}
		chain := newFakeCommittedChain(am48Genesis)
		chain.add(lgB9, am48Genesis)
		chain.commit(lgB9)
		n.e.SetCommittedChain(chain)
		qc := am48QC(t, setup, "legacy", v-1, gap)
		// lgBx on gap; gap's parent (B9) is not known yet: wait.
		if votes := chVotesForChild(t, setup, n, "legacy", v, lgBx, gap, qc); votes != 0 {
			t.Fatalf("voted %d times on an unresolved ancestry", votes)
		}
		return n
	}
	// ended waits until the budget of this engine ended: the metric counts those of all.
	ended := func(t *testing.T, n *am48Node) {
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			n.e.mu.Lock()
			done := n.e.ch.abstainView == v
			n.e.mu.Unlock()
			if done {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("wait budget never ended")
			}
		}
	}
	resolve := func(t *testing.T, n *am48Node) int {
		// The ancestry resolves: gap is a child of B9.
		if err := n.e.ProcessEvent(ConsensusEvent{Type: EventBlockHeaderKnown, Hash: gap, ParentHash: lgB9}); err != nil {
			t.Fatal(err)
		}
		return am48Outs(n.ch, v).vote
	}
	t.Run("resolved in time", func(t *testing.T) {
		if votes := resolve(t, start(t, time.Hour, 3)); votes != 1 {
			t.Fatalf("resolved ancestry cast %d votes, want 1", votes)
		}
	})
	t.Run("budget ended", func(t *testing.T) {
		n := start(t, time.Millisecond, 3)
		ended(t, n)
		if votes := resolve(t, n); votes != 0 {
			t.Fatalf("a wait whose budget ended was cast later: %d votes", votes)
		}
	})
	t.Run("budget of another engine ended", func(t *testing.T) {
		n := start(t, time.Hour, 1) // first: the timer of the other one reads the values later
		count := metricCommittedHeadExpired.Get()
		other := start(t, 30*time.Millisecond, 1)
		ended(t, other)
		if metricCommittedHeadExpired.Get() == count {
			t.Fatal("the other engine's budget is not counted")
		}
		if votes := resolve(t, n); votes != 1 {
			t.Fatalf("%d votes, want 1: only the other engine's budget ended", votes)
		}
	})
}

// A commit vote whose ancestry is unknown is held, and cast once the
// committed head advances so that the block resolves (Round 2 re-entry).
func TestCommittedHeadCommitVoteHeldAndReleased(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	prevInterval := chRetryInterval
	chRetryInterval = time.Hour
	t.Cleanup(func() { chRetryInterval = prevInterval })
	n, err := zzStart(t, setup, "legacy", memdbFor(t), int64(v-2))
	if err != nil {
		t.Fatalf("start refused: %v", err)
	}
	// The node's marker sits at genesis with B9 stored; the proposal
	// lgBx(v) on B9 is voted in Round 1 (B9 is C's child).
	chain := newFakeCommittedChain(am48Genesis)
	chain.add(lgB9, am48Genesis)
	chain.commit(am48Genesis)
	n.e.SetCommittedChain(chain)
	qc9 := am48QC(t, setup, "legacy", v-3, lgB9)
	if votes := chVotesForChild(t, setup, n, "legacy", v, lgBx, lgB9, qc9); votes != 1 {
		t.Fatalf("Round 1: %d votes, want 1", votes)
	}
	// Before the PrepareQC arrives the marker moves to a block this node
	// has no header for yet (a commit it learned elsewhere): the walk
	// cannot place it, so Round 2 waits and the commit vote is held.
	other := chHash('o', 1)
	chain.add(other, am48Genesis)
	chain.commit(other)
	chain.mu.Lock()
	delete(chain.headers, lgB9)
	chain.mu.Unlock()
	n.e.mu.Lock()
	delete(n.e.importedParents, lgB9)
	delete(n.e.ch.parents, lgB9)
	n.e.mu.Unlock()
	pqc := am48QC(t, setup, "legacy", v, lgBx)
	held := metricCommittedHeadHeld.Get()
	if err := p1Deliver(n.e, MsgPrepareQC, &PrepareQCMsg{View: v, BlockHash: lgBx, QC: pqc}); err != nil {
		t.Fatalf("PrepareQC: %v", err)
	}
	if c := am48Outs(n.ch, v); c.commit != 0 {
		t.Fatalf("commit vote cast on an unresolved ancestry")
	}
	if metricCommittedHeadHeld.Get() != held+1 {
		t.Fatal("commit vote not held")
	}
	// The marker returns to genesis' child B9's lineage: B9 is stored again
	// and the committed head is B9 itself. The recheck releases the vote.
	chain.mu.Lock()
	chain.headers[lgB9] = fcHeader{num: 1, parent: am48Genesis}
	chain.mu.Unlock()
	chain.commit(lgB9)
	n.e.RecheckCommittedHeadWaits()
	if c := am48Outs(n.ch, v); c.commit != 1 {
		t.Fatalf("held commit vote not released: %d commit votes", c.commit)
	}
}

// Condition 7 wiring: a restart that verified its committed QC records C's
// block as the floor under the marker; one whose C fails records nothing.
func TestCommittedHeadRestartRecordsVerifiedC(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	for _, mode := range lgModes {
		t.Run(mode, func(t *testing.T) {
			c := zzCommitQC(t, setup, mode, v-2, lgB10)
			for _, verifies := range []bool{true, false} {
				rec := c.Clone()
				if !verifies {
					rec = rsDamage(c)
				}
				db := memdbFor(t)
				lgReplace(t, db, ConsensusState{View: v - 1, LockedQC: rec, LastCommittedQC: rec,
					LastVotedView: v - 2, LastVotedHash: lgB10})
				n, err := zzStart(t, setup, mode, db, 0)
				if err != nil {
					t.Fatalf("verifies=%v: start refused: %v", verifies, err)
				}
				n.e.mu.Lock()
				got := n.e.ch.aboveMarker
				n.e.mu.Unlock()
				want := types.Hash{}
				if verifies {
					want = lgB10
				}
				if got != want {
					t.Fatalf("verifies=%v: restart floor %x, want %x", verifies, got, want)
				}
			}
		})
	}
}

// endRetriesAfter ends the waits of e with the test. A timer that is still set finds none then
// and reads neither chRetryInterval nor chRetryMaxAttempts, which later tests change; the
// engine's lock orders what it read before.
func endRetriesAfter(t testing.TB, e *ConsensusEngine) {
	t.Cleanup(func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.ch.heldCommit, e.ch.prepareWait = nil, false
	})
}
