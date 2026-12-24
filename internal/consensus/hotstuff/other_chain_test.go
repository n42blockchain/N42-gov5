// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// The leader forms the CommitQC of its view. On the chain of the commit known here it
// commits and sends the Decide. On another chain the halt comes first: no Decide leaves,
// nothing is committed, and lock and last commit stay.
func TestOwnCommitQCOfAnotherChain(t *testing.T) {
	for _, other := range []bool{false, true} {
		a, h := ledView(t, 21)
		c := csChain()
		parent := aaHash(20)
		if other {
			parent = types.Hash{0xB2}
		}
		c.add(h, parent)
		c.commit(aaHash(18))
		a.e.SetCommittedChain(c)
		halts := 0
		a.e.setForkHalt(func(string) { halts++ })
		known := a.commitQC(19)
		if err := a.e.TakeCommitQC(&known, "test"); err != nil {
			t.Fatal(err)
		}
		a.outs()
		before := a.state()
		for _, i := range a.others()[:2] {
			a.commitVote(21, h, i)
		}
		outs, s := a.outs(), a.state()
		if !other {
			if committedOnce(t, outs, h); s.Committed != 21 || halts != 0 {
				t.Fatalf("state %+v, %d halts", s, halts)
			}
			continue
		}
		for _, o := range outs {
			if o.Type == OutputBlockCommitted || o.Message != nil && o.Message.Type == MsgDecide {
				t.Fatalf("output %+v", o)
			}
		}
		if s.Committed != 19 || s.Lock != before.Lock || halts != 1 {
			t.Fatalf("state %+v, before %+v, %d halts", s, before, halts)
		}
	}
}
