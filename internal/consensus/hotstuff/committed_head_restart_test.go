// Committed-head port review follow-ups: the restart C standing in for a
// missing marker (ruling 7; replay output) and checked against the marker
// (review (2)).
package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
)

// chStartWithChain is zzStart with the committed chain attached before the
// restore, as InitEngine does.
func chStartWithChain(t *testing.T, setup *testSetup, mode string, db kv.RwDB, chain CommittedChainReader) (*am48Node, error) {
	t.Helper()
	var e *ConsensusEngine
	var ch chan EngineOutput
	if mode == "p1" {
		e, ch = newP1Engine(t, setup, 0)
	} else {
		e, ch = newTestEngine(t, setup, 0)
		if mode == "legacy2p" {
			e.SetTwoPhaseVote(true)
		}
	}
	e.SetSelfAddress(setup.validators[0].Address)
	e.SetCommittedChain(chain)
	s := NewService(&HotStuff{engine: e}, nil, db, "test", "test")
	t.Cleanup(func() { s.cancel(); s.closeVoteStore() })
	if err := s.SetOperatorVoteFloor(0); err != nil {
		t.Fatal(err)
	}
	if err := s.openVoteStore(); err != nil {
		return nil, err
	}
	if err := s.recoverState(); err != nil {
		return nil, err
	}
	e.SetVoteJournal(s)
	return &am48Node{s: s, e: e, ch: ch}, nil
}

// Ruling 7 with no marker at all (replay output carries none): the restart
// record's verified CommitQC is C. Without it the chain with blocks waits.
func TestCommittedHeadMissingMarkerUsesRestartC(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	a := func(n byte) types.Hash { return chHash('a', n) }
	s := func(n byte) types.Hash { return chHash('s', n) }
	build := func() *fakeCommittedChain {
		c := newFakeCommittedChain(chHash(0, 0))
		c.add(a(1), chHash(0, 0))
		c.add(a(2), a(1))
		c.add(a(3), a(2))
		c.add(s(2), a(1))
		c.atGenesis = false // canonical rows written by replay, no marker
		return c
	}
	for _, mode := range lgModes {
		t.Run(mode, func(t *testing.T) {
			for _, withC := range []bool{true, false} {
				db := memdbFor(t)
				if withC {
					c := zzCommitQC(t, setup, mode, v-2, a(2))
					lgReplace(t, db, ConsensusState{View: v - 1, LockedQC: c, LastCommittedQC: c,
						LastVotedView: v - 2, LastVotedHash: a(2)})
				}
				n, err := chStartWithChain(t, setup, mode, db, build())
				if err != nil {
					t.Fatalf("withC=%v: start refused: %v", withC, err)
				}
				n.e.mu.Lock()
				child, _, _ := n.e.checkCommittedHead(a(3))
				sibling, _, _ := n.e.checkCommittedHead(s(2))
				n.e.mu.Unlock()
				wantChild, wantSibling := headWait, headWait
				if withC {
					wantChild, wantSibling = headAllow, headRefuse
				}
				if child != wantChild || sibling != wantSibling {
					t.Fatalf("withC=%v: child %v sibling %v, want %v / %v", withC, child, sibling, wantChild, wantSibling)
				}
			}
		})
	}
}
