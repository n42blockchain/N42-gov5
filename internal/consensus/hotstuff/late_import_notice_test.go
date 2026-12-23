// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// probeFetcher answers the applied probe and runs then right after it: the
// place where an unwind on another goroutine can come in between.
type probeFetcher struct {
	hsTNotifyFetcher
	then func()
}

func (f *probeFetcher) BlockApplied(types.Hash, uint64) bool {
	ok := f.applied
	if then := f.then; then != nil {
		f.then = nil
		then()
	}
	return ok
}

// A durable notice that passed the applied probe before an unwind and reaches
// the engine after it marks a reverted block as durable. Told as it is: this
// test passes while the fault is there. The late notice comes from
// NotifyBlockImported (a pushed, gossiped or fetched block) or from
// NotifyBlockPersisted (the leader's own block, which has no probe).
func TestLateImportNoticeMarksARevertedBlock(t *testing.T) {
	for _, own := range []bool{false, true} {
		s, setup, _, _ := hsTNewNotifyService(t)
		s.engine.chainConfig = &params.ChainConfig{N42Profile: params.N42Profile1}
		e := s.engine.Engine()
		e.EnableH2V4(p1TestIdentity)
		e.SetProfile1(setup.vs)
		e.SetTwoPhaseVote(true)
		out := make(chan EngineOutput, 256)
		e.outputCh = out
		parent := types.Hash{0xB0}
		hdr := &block.Header{Number: uint256.NewInt(2), Difficulty: uint256.NewInt(0), ParentHash: parent}
		a := hsTWriteHeader(t, s, hdr)
		p1Event(t, e, EventBlockImported, parent, types.Hash{})

		unwind := func() { s.NotifyBlocksUnwound([]types.Hash{a}) }
		if own {
			unwind()
			s.engine.NotifyBlockPersisted(a, types.Hash{}, parent)
		} else {
			f := &probeFetcher{then: unwind}
			f.applied = true
			s.blockFetcher = f
			s.NotifyBlockImported(a, types.Hash{})
		}
		e.mu.Lock()
		attested := e.commitVoteAttested(a)
		e.mu.Unlock()
		if !attested {
			t.Fatalf("own %v: the reverted block is not marked", own)
		}

		// What it does: the block is proposed again and others prepare it.
		const v = 9
		leader := int(LeaderForViewWithTenure(v, setup.vs, 1))
		e.mu.Lock()
		if err := e.advanceToView(v); err != nil {
			t.Fatal(err)
		}
		e.mu.Unlock()
		drainOutputs(out)
		if leader == 0 {
			t.Fatal("this member leads the view")
		}
		if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, v, a, p1VoteQC(t, setup, p1TestIdentity, 4, parent), leader)); err != nil {
			t.Fatal(err)
		}
		if n := p1Votes(out, MsgVote); n != 0 {
			t.Fatalf("own %v: %d Round-1 votes for a block that is not executed", own, n)
		}
		if err := p1Deliver(e, MsgPrepareQC, &PrepareQCMsg{View: v, BlockHash: a, QC: p1VoteQC(t, setup, p1TestIdentity, v, a)}); err != nil {
			t.Fatal(err)
		}
		if n := p1Votes(out, MsgCommitVote); n != 1 {
			t.Fatalf("own %v: %d CommitVotes for the reverted block", own, n)
		}
		// The block itself is still in the store.
		if err := s.db.View(context.Background(), func(tx kv.Tx) error {
			if h, err := rawdb.ReadHeaderByHash(tx, a); err != nil || h == nil {
				t.Errorf("own %v: the header is gone: %v", own, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// The next unwind notice of the block, as after a re-import, clears it.
		unwind()
		if e.importedBlocks[a] {
			t.Fatalf("own %v: the mark outlives the next unwind", own)
		}
	}
}
