// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// The commit vote waits for the header of a verified commit. Its PrepareQC is the lock all the
// same, and the Timeout of that view carries it.
func TestHeldCommitVoteRaisesTheLock(t *testing.T) {
	r := newWaitingRig(t)
	const v ViewNumber = 5000
	r.commit(types.Hash{0xCC}, 4000)
	q := r.a.prepareQC(v)
	r.a.e.mu.Lock()
	r.a.e.holdCommittedHeadCommit(&PrepareQCMsg{View: v, BlockHash: q.BlockHash, QC: q})
	err := r.a.e.sendTimeout(v, timeoutCauseTimer)
	r.a.e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if s := r.a.state(); s.Lock != v || s.View != v {
		t.Fatalf("lock %d in view %d", s.Lock, s.View)
	}
	var sent bool
	for _, o := range r.a.outs() {
		if o.Message == nil {
			continue
		}
		switch o.Message.Type {
		case MsgTimeout:
			sent = true
			if got := o.Message.Payload.(*TimeoutMessage).HighQC.View; got != v {
				t.Fatalf("the Timeout carries view %d", got)
			}
		case MsgCommitVote:
			t.Fatal("a commit vote left")
		}
	}
	if !sent {
		t.Fatal("no Timeout")
	}
}
