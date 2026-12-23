package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// commitChain is a block producer whose CommitToCanonical fails as set.
type commitChain struct {
	mu    sync.Mutex
	err   map[types.Hash]error
	calls []types.Hash
	in    func(types.Hash) // runs within CommitToCanonical
	looks []types.Hash     // CommitLineage
}

func (*commitChain) TriggerBlockProduction(types.Hash) {}

func (c *commitChain) CommitToCanonical(h types.Hash) error {
	if c.in != nil {
		c.in(h)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, h)
	return c.err[h]
}

func (c *commitChain) CommitLineage(h types.Hash) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.looks = append(c.looks, h)
	return false, c.err[h]
}

func (c *commitChain) set(h types.Hash, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = make(map[types.Hash]error)
	}
	c.err[h] = err
}

func (c *commitChain) tries(h types.Hash) (n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range c.calls {
		if x == h {
			n++
		}
	}
	return n
}

var errNotApplied = errors.New("ahead of the applied head")

func newPendingRig(t *testing.T) (*Service, *commitChain) {
	s, _, _, _ := hsTNewNotifyService(t)
	c := &commitChain{}
	s.blockProducer = c
	return s, c
}

func pcHeader(t *testing.T, s *Service, n uint64, parent types.Hash) types.Hash {
	return hsTWriteHeader(t, s, &block.Header{Number: uint256.NewInt(n), Difficulty: uint256.NewInt(0), ParentHash: parent})
}

func pcCommit(s *Service, view ViewNumber, h types.Hash) {
	s.handleOutput(EngineOutput{Type: OutputBlockCommitted, View: view, Hash: h}, time.Time{})
}

func pcPending(s *Service, h types.Hash) bool {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	_, ok := s.pendingCommits[h]
	return ok
}

// A deferred commit whose next try fails too stays, and a later one completes it: at a
// notice of the block, of its parent, or by the ticker when no notice comes at all.
func TestDeferredCommitIsTriedUntilItSucceeds(t *testing.T) {
	for _, by := range []string{"block", "parent", "ticker"} {
		t.Run(by, func(t *testing.T) {
			s, c := newPendingRig(t)
			p := pcHeader(t, s, 2, types.Hash{1})
			h := pcHeader(t, s, 3, p)
			c.set(h, errNotApplied)
			pcCommit(s, 7, h)
			s.NotifyBlockImported(h, types.Hash{})
			if c.tries(h) != 2 || !pcPending(s, h) {
				t.Fatalf("%d tries, pending %v; want 2 and still pending", c.tries(h), pcPending(s, h))
			}
			c.set(h, nil)
			later := time.Now().Add(pendingCommitPause)
			switch by {
			case "block":
				time.Sleep(pendingCommitPause)
				s.NotifyBlockImported(h, types.Hash{})
			case "parent":
				time.Sleep(pendingCommitPause)
				s.NotifyBlockImported(p, types.Hash{})
			case "ticker":
				s.retryDuePendingCommits(later)
			}
			if c.tries(h) != 3 || pcPending(s, h) {
				t.Fatalf("%d tries, pending %v; want 3 and done", c.tries(h), pcPending(s, h))
			}
			s.NotifyBlockImported(h, types.Hash{})
			s.retryDuePendingCommits(later.Add(time.Hour))
			if c.tries(h) != 3 {
				t.Fatal("tried again after it succeeded")
			}
		})
	}
}

// The parent's notice alone: the block came first and its commit failed on the parent.
func TestDeferredCommitWaitsForItsParent(t *testing.T) {
	s, c := newPendingRig(t)
	p := pcHeader(t, s, 2, types.Hash{1})
	h := pcHeader(t, s, 3, p)
	c.set(h, errNotApplied)
	pcCommit(s, 7, h)
	c.set(h, nil)
	s.NotifyBlockImported(p, types.Hash{})
	if c.tries(h) != 2 || pcPending(s, h) {
		t.Fatalf("%d tries, pending %v; want 2 and done", c.tries(h), pcPending(s, h))
	}
}

// The leader's own block sends no notice to the service: the running ticker tries it.
func TestTickerTriesDeferredCommits(t *testing.T) {
	s, c := newPendingRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	h := pcHeader(t, s, 3, types.Hash{2})
	c.set(h, errNotApplied)
	pcCommit(s, 7, h)
	c.set(h, nil)
	s.wg.Add(1)
	go s.watchUndecidedCommit(new(undecidedCommitWatch))
	defer func() { cancel(); s.wg.Wait() }()
	for end := time.Now().Add(5 * undecidedCommitPoll); pcPending(s, h); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the ticker did not try the commit")
		}
	}
}

// The notice comes while the first try is on its way to fail.
func TestNoticeDuringTheFirstTry(t *testing.T) {
	s, c := newPendingRig(t)
	h := pcHeader(t, s, 3, types.Hash{2})
	c.set(h, errNotApplied)
	c.in = func(types.Hash) {
		c.in = nil
		s.NotifyBlockImported(h, types.Hash{})
	}
	pcCommit(s, 7, h)
	c.set(h, nil)
	s.retryDuePendingCommits(time.Now())
	if c.tries(h) != 2 || pcPending(s, h) {
		t.Fatalf("%d tries, pending %v; want 2 and done", c.tries(h), pcPending(s, h))
	}
}

// A commit that fails for good costs few tries, however many notices come.
func TestPermanentFailureDoesNotSpin(t *testing.T) {
	s, c := newPendingRig(t)
	h := pcHeader(t, s, 3, types.Hash{2})
	c.set(h, errNotApplied)
	pcCommit(s, 7, h)
	for range 2000 {
		s.NotifyBlockImported(h, types.Hash{})
	}
	if n := c.tries(h); n > 6 {
		t.Fatalf("%d tries for a burst of notices", n)
	}
	due := func() time.Time {
		s.pendingMu.Lock()
		defer s.pendingMu.Unlock()
		p := s.pendingCommits[h]
		return p.tried.Add(p.pause)
	}
	last := time.Duration(0)
	for range 12 {
		n, at := c.tries(h), due()
		s.retryDuePendingCommits(at.Add(-1))
		if c.tries(h) != n {
			t.Fatal("tried within the pause")
		}
		start := time.Now()
		s.retryDuePendingCommits(at)
		if c.tries(h) != n+1 {
			t.Fatal("not tried after the pause")
		}
		pause := due().Sub(start)
		if pause < last {
			t.Fatalf("the pause went down from %s to %s", last, pause)
		}
		last = pause.Truncate(pendingCommitPause)
	}
	if last != maxPendingCommitPause {
		t.Fatalf("pause %s, want %s", last, maxPendingCommitPause)
	}
}

// A higher commit made the block canonical: the entry goes without a try. One whose
// height has another canonical block stays for the try that shows the conflict.
func TestHigherCommitCoversTheDeferredOne(t *testing.T) {
	s, c := newPendingRig(t)
	h2 := pcHeader(t, s, 2, types.Hash{1})
	h3 := pcHeader(t, s, 3, h2)
	beside := pcHeader(t, s, 2, types.Hash{9})
	absent := types.Hash{0xAB}
	for _, h := range []types.Hash{h2, beside, absent} {
		c.set(h, errNotApplied)
		pcCommit(s, 7, h)
	}
	if err := s.db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := rawdb.WriteCanonicalHash(tx, h2, 2); err != nil {
			return err
		}
		if err := rawdb.WriteCanonicalHash(tx, h3, 3); err != nil {
			return err
		}
		return rawdb.WriteHotStuffCommittedHead(tx, h3)
	}); err != nil {
		t.Fatal(err)
	}
	pcCommit(s, 8, h3)
	if pcPending(s, h2) || c.tries(h2) != 1 {
		t.Fatal("the covered commit is still kept or was tried again")
	}
	if !pcPending(s, beside) || !pcPending(s, absent) {
		t.Fatal("a commit that nothing shows as covered was forgotten")
	}
	c.set(beside, &consensus.ConflictingCommitError{Target: beside, TargetNumber: 2, Height: 2, Committed: h2, Incoming: beside})
	s.retryDuePendingCommits(time.Now())
	if c.tries(absent) != 1 {
		t.Fatal("the ticker tried a commit without its header")
	}
	if !s.SafetyHalted() || pcPending(s, beside) {
		t.Fatal("the conflicting commit did not halt the node")
	}
	n := c.tries(beside)
	h4 := pcHeader(t, s, 4, h3)
	c.set(h4, errNotApplied)
	pcCommit(s, 9, h4)
	s.NotifyBlockImported(beside, types.Hash{})
	s.retryDuePendingCommits(time.Now().Add(time.Hour))
	if c.tries(beside) != n || c.tries(h4) != 1 || c.tries(absent) != 1 {
		t.Fatal("the ticker tried a commit after the halt, or the conflicting one was tried again")
	}
}

// Past the bound the commit of the lowest view is forgotten, or not kept.
func TestPendingCommitsAreBounded(t *testing.T) {
	s, c := newPendingRig(t)
	h := func(i int) types.Hash { return types.Hash{0xCC, byte(i >> 8), byte(i)} }
	for i := range maxPendingCommits + 3 {
		c.set(h(i), errNotApplied)
		pcCommit(s, ViewNumber(i+1), h(i))
	}
	if len(s.pendingCommits) != maxPendingCommits || pcPending(s, h(2)) || !pcPending(s, h(3)) {
		t.Fatalf("%d entries, lowest kept %v, next kept %v", len(s.pendingCommits), pcPending(s, h(2)), pcPending(s, h(3)))
	}
	c.set(types.Hash{1}, errNotApplied)
	pcCommit(s, 1, types.Hash{1})
	if len(s.pendingCommits) != maxPendingCommits || pcPending(s, types.Hash{1}) || !pcPending(s, h(3)) {
		t.Fatal("a commit below all others took the place of one")
	}
}

// pcChain keeps the commits of n blocks in a row from height 2, all of which fail.
func pcChain(t *testing.T, s *Service, c *commitChain, n int) (hs []types.Hash) {
	parent := types.Hash{1}
	for i := range n {
		parent = pcHeader(t, s, uint64(2+i), parent)
		c.set(parent, errNotApplied)
		pcCommit(s, ViewNumber(7+i), parent)
		hs = append(hs, parent)
	}
	c.calls = nil
	return hs
}

func pcApplied(t *testing.T, s *Service, n uint64) {
	t.Helper()
	if err := s.db.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteQMDBApplied(tx, n, types.Hash{})
	}); err != nil {
		t.Fatal(err)
	}
}

// One tick tries four commits at most: the highest three and the one tried longest ago.
func TestTickTriesTheHighestFirst(t *testing.T) {
	s, c := newPendingRig(t)
	hs := pcChain(t, s, c, 7)
	s.retryDuePendingCommits(time.Now())
	if want := []types.Hash{hs[6], hs[5], hs[4], hs[0]}; !slices.Equal(c.calls, want) {
		t.Fatalf("tried %x, want %x", c.calls, want)
	}
}

// Many commits on top that go on failing do not keep the lowest one from its turn.
func TestEachDueCommitGetsItsTurn(t *testing.T) {
	s, c := newPendingRig(t)
	hs := pcChain(t, s, c, 40)
	now := time.Now()
	for range len(hs) {
		now = now.Add(time.Hour) // each pause is over
		s.retryDuePendingCommits(now)
	}
	for i, h := range hs {
		if c.tries(h) == 0 {
			t.Fatalf("commit %d of %d got no turn", i, len(hs))
		}
	}
}

// One tick looks up 16 of the commits above the applied head, in turn, and all of them
// after a commit succeeded. An answer other than a conflict changes nothing.
func TestLooksAboveTheAppliedHead(t *testing.T) {
	s, c := newPendingRig(t)
	hs := pcChain(t, s, c, 41)
	pcApplied(t, s, 1)
	looked := func() int { // different ones since the last call
		n := make(map[types.Hash]bool)
		for _, h := range c.looks {
			n[h] = true
		}
		c.looks = nil
		return len(n)
	}
	s.retryDuePendingCommits(time.Now())
	if n := looked(); n != pendingLooksPerTick {
		t.Fatalf("%d looked up in a tick, want %d", n, pendingLooksPerTick)
	}
	for range 3 {
		s.retryDuePendingCommits(time.Now())
	}
	if n := looked(); n != len(hs) {
		t.Fatalf("%d looked up in three ticks, want %d", n, len(hs))
	}
	for i, h := range hs {
		if !pcPending(s, h) {
			t.Fatalf("commit %d is gone", i)
		}
	}
	// A look is no try: the notice at the applied head is not put off.
	pcAge(s, hs[0], time.Minute)
	s.retryPendingCommitsAt(hs[0], time.Now())
	pcApplied(t, s, 2)
	c.set(hs[0], nil)
	s.NotifyBlockImported(hs[0], types.Hash{})
	if c.tries(hs[0]) != 1 || pcPending(s, hs[0]) {
		t.Fatal("the look before put the try off")
	}
	looked()
	s.retryDuePendingCommits(time.Now())
	if n := looked(); n != len(hs)-1 {
		t.Fatalf("%d looked up after a commit succeeded, want %d", n, len(hs)-1)
	}
	s.retryDuePendingCommits(time.Now())
	if n := looked(); n != pendingLooksPerTick {
		t.Fatalf("%d looked up in the tick after, want %d", n, pendingLooksPerTick)
	}
	if s.SafetyHalted() {
		t.Fatal("halted without a conflict")
	}
}

// pcAge gives h the longest pause, the last try being ago.
func pcAge(s *Service, h types.Hash, ago time.Duration) {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	p := s.pendingCommits[h]
	p.failures, p.pause, p.tried = 9, maxPendingCommitPause, time.Now().Add(-ago)
}

// noQMDBChain is a chain that keeps no applied head.
type noQMDBChain struct{ *commitChain }

func (noQMDBChain) QMDBEnabled() bool { return false }

// Such a chain has its commits tried, whatever marker is in the database.
func TestNoAppliedHeadWithoutQMDB(t *testing.T) {
	s, c := newPendingRig(t)
	h := pcChain(t, s, c, 1)[0]
	pcApplied(t, s, 1)
	s.blockProducer = noQMDBChain{c}
	c.set(h, nil)
	s.retryDuePendingCommits(time.Now())
	if c.tries(h) != 1 || pcPending(s, h) {
		t.Fatal("not tried")
	}
}

// Two live tries of one commit: the entry is free only when both have ended.
func TestTwoLiveTriesOfOneCommit(t *testing.T) {
	s, c := newPendingRig(t)
	h := pcChain(t, s, c, 1)[0]
	s.keepPendingCommit(h, 7)
	s.keepPendingCommit(h, 7)
	s.pendingCommitTried(h, errNotApplied)
	s.retryDuePendingCommits(time.Now().Add(time.Hour))
	if c.tries(h) != 0 {
		t.Fatal("tried while another try runs")
	}
	s.pendingCommitTried(h, errNotApplied)
	s.retryDuePendingCommits(time.Now().Add(time.Hour))
	if c.tries(h) != 1 {
		t.Fatal("not tried after both ended")
	}
}

// A commit above the applied head costs no write transaction; it is tried when the head
// is there. One that conflicts halts the node all the same.
func TestCommitAboveTheAppliedHead(t *testing.T) {
	s, c := newPendingRig(t)
	hs := pcChain(t, s, c, 7) // five above the applied head: more than a tick tries
	pcApplied(t, s, 3)        // hs[1]
	for i := range 6 {
		s.retryDuePendingCommits(time.Now().Add(time.Duration(i) * time.Hour))
	}
	for _, h := range hs[2:] {
		s.NotifyBlockImported(h, types.Hash{})
		if c.tries(h) != 0 || !slices.Contains(c.looks, h) {
			t.Fatalf("height above the applied head: %d tries, looked up %v", c.tries(h), slices.Contains(c.looks, h))
		}
	}
	if c.tries(hs[1]) == 0 {
		t.Fatal("the block at the applied head was not tried")
	}
	pcApplied(t, s, 4)
	c.set(hs[2], nil)
	s.NotifyBlockImported(hs[2], types.Hash{})
	if c.tries(hs[2]) != 1 || pcPending(s, hs[2]) {
		t.Fatal("not committed when the applied head came to it")
	}
	c.set(hs[4], &consensus.ConflictingCommitError{Target: hs[4]})
	for range 5 {
		s.retryDuePendingCommits(time.Now())
	}
	if !s.SafetyHalted() || pcPending(s, hs[4]) || c.tries(hs[4]) != 0 {
		t.Fatal("a conflict above the applied head did not halt the node")
	}
}

// Nothing is tried after a halt: not by the tick in which it came, not at a notice.
func TestNoDeferredCommitAfterAHalt(t *testing.T) {
	s, c := newPendingRig(t)
	hs := pcChain(t, s, c, 3)
	c.set(hs[2], &consensus.ConflictingCommitError{Target: hs[2]})
	c.set(hs[1], nil)
	s.retryDuePendingCommits(time.Now())
	if !s.SafetyHalted() {
		t.Fatal("no halt")
	}
	s.NotifyBlockImported(hs[1], types.Hash{})
	if n := c.tries(hs[1]); n != 0 {
		t.Fatalf("%d tries after the halt", n)
	}
}

// While one try runs, neither a notice nor a tick starts another.
func TestOneTryAtATime(t *testing.T) {
	s, c := newPendingRig(t)
	h := pcChain(t, s, c, 1)[0]
	c.in = func(types.Hash) {
		c.in = nil
		s.NotifyBlockImported(h, types.Hash{})
		s.retryDuePendingCommits(time.Now().Add(time.Hour))
		s.tryPendingCommit(h, 0, false)
	}
	s.retryDuePendingCommits(time.Now())
	if n := c.tries(h); n != 1 {
		t.Fatalf("%d tries, want 1", n)
	}
}

// After many failures a notice waits a second at most, the ticker the whole pause.
func TestNoticeShortensThePause(t *testing.T) {
	s, c := newPendingRig(t)
	h := pcChain(t, s, c, 1)[0]
	s.pendingMu.Lock()
	p := s.pendingCommits[h]
	p.failures, p.pause = 9, maxPendingCommitPause
	at := p.tried.Add(maxNoticePause)
	s.pendingMu.Unlock()
	s.retryPendingCommitsAt(h, at.Add(-1))
	s.retryDuePendingCommits(at)
	if c.tries(h) != 0 {
		t.Fatal("tried within the pause")
	}
	s.retryPendingCommitsAt(h, at)
	if c.tries(h) != 1 {
		t.Fatal("the notice waits longer")
	}
}

// A deferred commit that succeeds has the votes looked at that wait for the committed head.
func TestDeferredCommitRechecksTheVotes(t *testing.T) {
	s, c := newPendingRig(t)
	h := pcChain(t, s, c, 1)[0]
	e := s.engine.Engine()
	e.SetCommittedChain(newFakeCommittedChain(types.Hash{1}))
	e.mu.Lock()
	e.ch.heldCommit = &PrepareQCMsg{View: 99} // of another view: a look drops it
	e.mu.Unlock()
	c.set(h, nil)
	s.retryDuePendingCommits(time.Now())
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ch.heldCommit != nil {
		t.Fatal("the waiting vote was not looked at")
	}
}

// Notices, commits and ticks at the same time.
func TestPendingCommitsConcurrently(t *testing.T) {
	s, c := newPendingRig(t)
	p := pcHeader(t, s, 2, types.Hash{1})
	h := pcHeader(t, s, 3, p)
	c.set(h, errNotApplied)
	var wg sync.WaitGroup
	for _, f := range []func(){
		func() { pcCommit(s, 7, h) },
		func() { s.NotifyBlockImported(h, types.Hash{}) },
		func() { s.NotifyBlockImported(p, types.Hash{}) },
		func() { s.retryDuePendingCommits(time.Now()) },
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				f()
			}
		}()
	}
	wg.Wait()
	c.set(h, nil)
	s.retryDuePendingCommits(time.Now().Add(time.Hour))
	if pcPending(s, h) {
		t.Fatal("the commit is still pending")
	}
}

// A commit whose link is not known yet is neither a conflict nor done: the member goes
// on and tries it until the link shows which of the two it is.
func TestCommitWithoutALinkWaits(t *testing.T) {
	for _, conflicts := range []bool{false, true} {
		s, c := newPendingRig(t)
		h := pcHeader(t, s, 5000, types.Hash{1})
		c.set(h, fmt.Errorf("a header is missing: %w", consensus.ErrCommitLinkUnknown))
		pcCommit(s, 7, h)
		now := time.Now()
		for range 20 {
			now = now.Add(maxPendingCommitPause)
			s.retryDuePendingCommits(now)
		}
		if c.tries(h) != 21 || !pcPending(s, h) || s.SafetyHalted() {
			t.Fatalf("%d tries, pending %v, halted %v", c.tries(h), pcPending(s, h), s.SafetyHalted())
		}
		if c.set(h, nil); conflicts {
			c.set(h, &consensus.ConflictingCommitError{Target: h, TargetNumber: 5000})
		}
		s.retryDuePendingCommits(now.Add(maxPendingCommitPause))
		if pcPending(s, h) || s.SafetyHalted() != conflicts {
			t.Fatalf("conflicts %v: pending %v, halted %v", conflicts, pcPending(s, h), s.SafetyHalted())
		}
	}
}
