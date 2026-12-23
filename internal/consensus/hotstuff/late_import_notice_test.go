// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

// probeFetcher answers the applied probe from applied and runs then once,
// right after an answer: the place where an unwind can come in between.
type probeFetcher struct {
	hsTNotifyFetcher
	then   func()
	probes int
}

func (f *probeFetcher) BlockApplied(types.Hash, uint64) bool {
	f.probes++
	ok := f.applied
	if then := f.then; then != nil {
		f.then = nil
		then()
	}
	return ok
}

// lateNotice is a profile-1 member (validator 0) with one stored block a on
// an imported parent.
type lateNotice struct {
	s         *Service
	e         *ConsensusEngine
	setup     *testSetup
	f         *probeFetcher
	out       chan EngineOutput
	a, parent types.Hash
}

func newLateNotice(t *testing.T, profile1 bool) *lateNotice {
	t.Helper()
	s, setup, _, _ := hsTNewNotifyService(t)
	l := &lateNotice{s: s, e: s.engine.Engine(), setup: setup, f: &probeFetcher{}, out: make(chan EngineOutput, 256), parent: types.Hash{0xB0}}
	if profile1 {
		s.engine.chainConfig = &params.ChainConfig{N42Profile: params.N42Profile1}
		l.e.EnableH2V4(p1TestIdentity)
		l.e.SetProfile1(setup.vs)
		l.e.SetTwoPhaseVote(true)
	}
	l.e.outputCh = l.out
	l.f.applied = true
	s.SetBlockFetcher(l.f)
	l.a = hsTWriteHeader(t, s, &block.Header{Number: uint256.NewInt(2), Difficulty: uint256.NewInt(0), ParentHash: l.parent})
	p1Event(t, l.e, EventBlockImported, l.parent, types.Hash{})
	return l
}

func (l *lateNotice) attested() bool {
	l.e.mu.Lock()
	defer l.e.mu.Unlock()
	return l.e.commitVoteAttested(l.a)
}

// revert is the unwind: the state is gone first, the notice follows.
func (l *lateNotice) revert() {
	l.f.applied = false
	l.s.NotifyBlocksUnwound([]types.Hash{l.a})
}

// reimport applies the block again and sends the durable notice.
func (l *lateNotice) reimport() {
	l.f.applied = true
	l.s.NotifyBlockImported(l.a, types.Hash{})
}

func (l *lateNotice) early() {
	l.s.NotifyBlockExecuted(l.a, types.Hash{}, l.parent, 2, nil)
}

// commitVotes proposes a in view 9, delivers its PrepareQC and counts the
// CommitVotes this member sends.
func (l *lateNotice) commitVotes(t *testing.T) int {
	t.Helper()
	const v = 9
	l.e.mu.Lock()
	err := l.e.advanceToView(v)
	l.e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	drainOutputs(l.out)
	leader := int(LeaderForViewWithTenure(v, l.setup.vs, 1))
	if leader == 0 {
		t.Fatal("this member leads the view")
	}
	if err := p1Deliver(l.e, MsgProposal, p1Proposal(l.setup, p1TestIdentity, v, l.a, p1VoteQC(t, l.setup, p1TestIdentity, 4, l.parent), leader)); err != nil {
		t.Fatal(err)
	}
	if err := p1Deliver(l.e, MsgPrepareQC, &PrepareQCMsg{View: v, BlockHash: l.a, QC: p1VoteQC(t, l.setup, p1TestIdentity, v, l.a)}); err != nil {
		t.Fatal(err)
	}
	return p1Votes(l.out, MsgCommitVote)
}

// lateNoticeSenders are the three durable notices: a first one, one after the
// early executed notice, and the leader's own block.
var lateNoticeSenders = []struct {
	name string
	send func(l *lateNotice)
	// skip is how many probes come before the one that is delivered.
	skip int
}{
	{"import", func(l *lateNotice) { l.s.NotifyBlockImported(l.a, types.Hash{}) }, 1},
	{"durable upgrade", func(l *lateNotice) { l.s.NotifyBlockImported(l.a, types.Hash{}) }, 1},
	{"own block", func(l *lateNotice) { l.s.engine.NotifyBlockPersisted(l.a, types.Hash{}, l.parent) }, 0},
}

// An unwind between any applied probe of a durable notice and its delivery:
// the reverted block is not marked and gets no CommitVote; after its
// re-import it is marked and gets one.
func TestLateImportNoticeDoesNotMarkARevertedBlock(t *testing.T) {
	for _, snd := range lateNoticeSenders {
		for at := 0; at <= snd.skip; at++ {
			for _, reimported := range []bool{false, true} {
				l := newLateNotice(t, true)
				if snd.name == "durable upgrade" {
					l.early()
				}
				l.f.then = l.revert
				if at == 1 {
					l.f.then = func() { l.f.then = l.revert }
				}
				snd.send(l)
				if l.f.applied {
					t.Fatalf("%s/%d: the unwind did not run", snd.name, at)
				}
				if l.attested() {
					t.Fatalf("%s/%d: the reverted block counts as durable", snd.name, at)
				}
				want := 0
				if reimported {
					l.reimport()
					want = 1
				}
				if l.attested() != reimported {
					t.Fatalf("%s/%d: attested %v after the re-import", snd.name, at, l.attested())
				}
				if n := l.commitVotes(t); n != want {
					t.Fatalf("%s/%d: %d CommitVotes, want %d", snd.name, at, n, want)
				}
			}
		}
	}
}

// An unwind of another block, or an unwind and a re-import, between the probe
// and the delivery: the notice is sent again and marks the block.
func TestLateImportNoticeIsRepeatedWhileApplied(t *testing.T) {
	for _, snd := range lateNoticeSenders {
		for name, between := range map[string]func(l *lateNotice){
			"other block": func(l *lateNotice) { l.s.NotifyBlocksUnwound([]types.Hash{{0xCC}}) },
			"re-import":   func(l *lateNotice) { l.revert(); l.f.applied = true },
		} {
			l := newLateNotice(t, true)
			l.f.then = func() { l.f.then = func() { between(l) } }
			if snd.skip == 0 {
				l.f.then = func() { between(l) }
			}
			snd.send(l)
			if !l.attested() {
				t.Fatalf("%s, %s: the applied block is not marked", snd.name, name)
			}
		}
	}
}

// The re-import is notified before the withheld notice has forgotten the
// hash: it was taken for a repeat, so the block is notified once more.
func TestLateImportNoticeDoesNotSwallowTheReimport(t *testing.T) {
	l := newLateNotice(t, true)
	l.f.then = func() { // the gate's probe
		l.f.then = func() { // the probe of the delivery
			l.revert()
			l.s.pendingMu.Lock()
			l.s.notifiedImports[l.a] = struct{}{}
			l.s.pendingMu.Unlock()
			l.f.then = func() { l.reimport() } // the repeated probe says no
		}
	}
	l.s.NotifyBlockImported(l.a, types.Hash{})
	if !l.attested() {
		t.Fatal("the re-imported block is not marked")
	}
}

// The probe answers a failed read with "not applied": the leader's own block is
// asked for again, because nothing announces it a second time.
func TestLateImportNoticeOwnBlockAfterAFailedRead(t *testing.T) {
	for failed := 1; failed <= ownBlockProbes; failed++ {
		l := newLateNotice(t, true)
		l.f.applied = false
		left := failed
		var next func()
		next = func() {
			if left--; left == 0 {
				l.f.applied = true
				return
			}
			l.f.then = next
		}
		l.f.then = next
		l.s.engine.NotifyBlockPersisted(l.a, types.Hash{}, l.parent)
		if want := failed < ownBlockProbes; l.attested() != want {
			t.Fatalf("%d failed reads: marked %v", failed, !want)
		}
	}
}

// An unwind notice needs nothing from the store: it drops the marks and counts
// even when no read succeeds.
func TestUnwindNoticeNeedsNoStore(t *testing.T) {
	l := newLateNotice(t, true)
	l.s.NotifyBlockImported(l.a, types.Hash{})
	before := l.e.UnwindCount()
	l.s.db.Close()
	l.s.NotifyBlocksUnwound([]types.Hash{l.a})
	if l.attested() || l.e.UnwindCount() != before+1 {
		t.Fatalf("attested %v, count %d -> %d", l.attested(), before, l.e.UnwindCount())
	}
}

// Outside profile 1 the notices go in as before, with the gate's probe only.
func TestLateImportNoticeOutsideProfile1(t *testing.T) {
	l := newLateNotice(t, false)
	l.s.NotifyBlockImported(l.a, types.Hash{})
	if l.f.probes != 1 || !l.e.importedBlocks[l.a] {
		t.Fatalf("%d probes, marked %v", l.f.probes, l.e.importedBlocks[l.a])
	}
	l = newLateNotice(t, false)
	l.f.applied = false
	l.s.engine.NotifyBlockPersisted(l.a, types.Hash{}, l.parent)
	if l.f.probes != 0 || !l.e.importedBlocks[l.a] {
		t.Fatalf("own block: %d probes, marked %v", l.f.probes, l.e.importedBlocks[l.a])
	}
}
