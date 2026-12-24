// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// A learned CommitQC of a block without a header here enters a view, and the write of the
// entry fails. The view, the lock and what a Timeout carries are as before, but the commit
// is known and holds the votes. The same certificate with a good write is taken.
func TestCommitStaysKnownWhenItsEntryWriteFails(t *testing.T) {
	r := newWaitingRig(t)
	a, next := r.a, wcBlock(0xA0, 2)
	r.grow(0xA0, wcBlock(0xA0, 1), 2, 2)
	r.want("before", next, headAllow, 0, types.Hash{})
	const v ViewNumber = 5000
	q := a.commitQC(v + 2)
	deliver := func() error {
		return am38Deliver(t, a.e, a.timeout(v, a.other(-1), q))
	}
	before := a.state()
	a.j.failAbove = v
	_ = deliver()
	if len(a.j.failed) == 0 {
		t.Fatal("no entry write was attempted")
	}
	if got := a.state(); got != before {
		t.Fatalf("state %+v, want unchanged %+v", got, before)
	}
	if hint := ViewNumber(a.e.lockHint.Load()); hint != before.Lock {
		t.Fatalf("the shared view of the lock is %d, the lock is of %d", hint, before.Lock)
	}
	if above, _, _ := r.state(); above != q.BlockHash {
		t.Fatalf("the commit is not known: %x", above)
	}
	r.want("the write failed", next, headWait, 0, types.Hash{})

	a.j.failAbove = 0
	if err := deliver(); err != nil {
		t.Fatal(err)
	}
	if got := a.state(); got.View != v+3 || got.Lock != v+2 || got.Committed != v+2 {
		t.Fatalf("with a good write: %+v", got)
	}
	if hint := ViewNumber(a.e.lockHint.Load()); hint != v+2 {
		t.Fatalf("the shared view of the lock is %d", hint)
	}
	r.want("taken", next, headWait, 0, types.Hash{})
}

// Both places that roll a view entry back take back the views shared with the message filter,
// of the lock and of the last commit.
func TestRolledBackEntryTakesTheSharedViewsBack(t *testing.T) {
	const v ViewNumber = 5000
	for _, fails := range []string{"the entry write", "a step after it"} {
		t.Run(fails, func(t *testing.T) {
			a := aaNew(t, 0, v, 1)
			q := a.commitQC(v + 2)
			e := a.e
			e.mu.Lock()
			defer e.mu.Unlock()
			shared := func() [2]uint64 { return [2]uint64{e.lockHint.Load(), e.committedHint.Load()} }
			before := shared()
			src := adoptSrc{name: "test", decide: true}
			raised := false
			if fails == "the entry write" {
				a.j.failAbove = v
			} else {
				src.onEntered = func() error {
					raised = shared() == [2]uint64{uint64(q.View), uint64(q.View)}
					return errors.New("test")
				}
			}
			if ok, err := e.enterAdopted(&q, v+3, src); ok || err == nil {
				t.Fatalf("entered: %v, %v", ok, err)
			}
			if src.onEntered != nil && !raised {
				t.Fatal("precondition: the shared views were not raised")
			}
			if got := shared(); got != before {
				t.Fatalf("shared views of lock and commit %v, want %v", got, before)
			}
		})
	}
}

// A last commit that is taken back to the one on the own chain takes the shared view back too.
func TestTakenBackCommitTakesTheSharedViewBack(t *testing.T) {
	m := newFFMember(t, false, 26)
	m.record(26, m.commits[4])
	m.start()
	defer func() { m.stop(false) }()
	m.e.mu.Lock()
	defer m.e.mu.Unlock()
	m.e.roundState.Commit(m.kQC)
	m.e.ch.refused = append(m.e.ch.refused, m.k.Hash())
	if m.e.committedHint.Load() != 26 {
		t.Fatalf("precondition: shared view %d", m.e.committedHint.Load())
	}
	m.e.leaveOtherChain()
	last := m.e.roundState.LastCommittedQC()
	if last.BlockHash == m.k.Hash() || m.e.committedHint.Load() != last.View {
		t.Fatalf("last commit %x of view %d, shared view %d", last.BlockHash, last.View, m.e.committedHint.Load())
	}
}
