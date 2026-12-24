// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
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
