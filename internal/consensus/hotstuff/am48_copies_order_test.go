package hotstuff

import (
	"math/rand"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// Review of ac34ac4a..325e70ec (B1'): copies of the leader's signed
// Proposal(v) with distinct bad TxRootHashes fill the copy group before
// the genuine copy arrives. The genuine copy must still be voted.

type coCopy struct {
	root        types.Hash
	justifyView ViewNumber // genuine justify: v-1 on the parent
	prepareView ViewNumber // 0: none
}

// coReplay offers the copies (in order) while the node is in v-1, enters
// v, imports the parent and the block with the genuine root and returns
// the votes cast, whether the genuine copy was buffered and the import
// error.
func coReplay(t *testing.T, copies []coCopy) (votes int, genuineKept bool, importErr error) {
	t.Helper()
	setup := newTestSetup(t, 4)
	e, out, v := pcFollowerBelow(t, setup, 20)
	blk, parent, good := types.Hash{0x81}, types.Hash{0x82}, types.Hash{0x83}
	leader := int(LeaderForView(v, setup.vs))
	genuine := p1Proposal(setup, p1TestIdentity, v, blk, p1VoteQC(t, setup, p1TestIdentity, v-1, parent), leader)
	genuine.TxRootHash = good
	for _, c := range copies {
		p := *genuine
		p.TxRootHash = c.root
		if c.justifyView != v-1 {
			p.JustifyQC = p1VoteQC(t, setup, p1TestIdentity, c.justifyView, types.Hash{0x95, byte(c.justifyView)})
		}
		if c.prepareView > 0 {
			q := p1VoteQC(t, setup, p1TestIdentity, c.prepareView, types.Hash{0x96, byte(c.prepareView)})
			p.PrepareQC = &q
		}
		if err := p1Deliver(e, MsgProposal, &p); err != nil {
			t.Fatal(err)
		}
		fbBounds(t, e, "offer")
	}
	e.mu.Lock()
	for _, fm := range e.futureMsgBuffer {
		if q, ok := fm.msg.Payload.(*Proposal); ok && q.TxRootHash == good && q.JustifyQC.View == v-1 && q.PrepareQC == nil {
			genuineKept = true
		}
	}
	err := e.advanceToView(v)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: blk, ParentHash: parent, TxRootHash: good, PrePersist: true, Executed: true})
	importErr = f2Imported(t, e, blk, parent, good)
	p1Event(t, e, EventBlockChecked, blk, parent)
	return p1Votes(out, MsgVote), genuineKept, importErr
}

const coV = ViewNumber(20) // pcFollowerBelow(t, setup, 20) picks v >= 20; offsets below are relative

// BBBBG, the reviewer's probe: four bad roots, each copy with a valid
// stale justify, then the genuine copy: it is kept and voted.
func TestAM48_CopiesFourBadRootsStaleJustifyThenGenuine(t *testing.T) {
	v := coLeaderView(t)
	var copies []coCopy
	for i := 1; i <= maxFutureProposalCopies; i++ {
		copies = append(copies, coCopy{root: types.Hash{0x90, byte(i)}, justifyView: v - 1 - ViewNumber(i)})
	}
	copies = append(copies, coCopy{root: types.Hash{0x83}, justifyView: v - 1})
	votes, kept, err := coReplay(t, copies)
	if !kept || votes != 1 || err != nil {
		t.Fatalf("genuine kept %v, votes %d, import err %v; want kept, 1 vote, no error", kept, votes, err)
	}
}

// BBBBG where the bad copies carry the genuine justify: the genuine copy
// may be dropped, but the kept copies carry the parent's justify, their
// differing roots cancel the DA expectation, and the block is voted.
func TestAM48_CopiesFourBadRootsGenuineJustifyThenGenuine(t *testing.T) {
	v := coLeaderView(t)
	var copies []coCopy
	for i := 1; i <= maxFutureProposalCopies; i++ {
		copies = append(copies, coCopy{root: types.Hash{0x90, byte(i)}, justifyView: v - 1, prepareView: v - 1 - ViewNumber(i)})
	}
	copies = append(copies, coCopy{root: types.Hash{0x83}, justifyView: v - 1})
	votes, _, err := coReplay(t, copies)
	if votes != 1 || err != nil {
		t.Fatalf("votes %d, import err %v; want 1 vote, no error (DA cancelled)", votes, err)
	}
}

// coLeaderView is the v that pcFollowerBelow(t, setup, 20) picks for a
// 4-validator set.
func coLeaderView(t *testing.T) ViewNumber {
	setup := newTestSetup(t, 4)
	v := coV
	for LeaderForView(v, setup.vs) == 0 {
		v++
	}
	return v
}

// Random adversarial orders over five seeds: up to 12 copies with random
// bad or genuine roots, stale or genuine justifies and random PrepareQCs,
// resends included, with the genuine copy offered at a random position.
// Whenever the genuine copy was offered, the node votes for the block at
// replay and the import does not fail DA.
func TestAM48_CopiesRandomOrderGenuineVoted(t *testing.T) {
	trials := 12
	if testing.Short() {
		trials = 4
	}
	v := coLeaderView(t)
	for _, seed := range []int64{1, 2, 3, 42, 1234} {
		r := rand.New(rand.NewSource(seed))
		for trial := 0; trial < trials; trial++ {
			n := 1 + r.Intn(12)
			var copies []coCopy
			for i := 0; i < n; i++ {
				if len(copies) > 0 && r.Intn(5) == 0 {
					copies = append(copies, copies[r.Intn(len(copies))]) // resend
					continue
				}
				c := coCopy{root: types.Hash{0x90, byte(r.Intn(6))}, justifyView: v - 1}
				if r.Intn(2) == 0 {
					c.justifyView = v - 2 - ViewNumber(r.Intn(8))
				}
				if r.Intn(2) == 0 {
					c.prepareView = v - 1 - ViewNumber(r.Intn(8))
				}
				copies = append(copies, c)
			}
			at := r.Intn(len(copies) + 1)
			genuine := coCopy{root: types.Hash{0x83}, justifyView: v - 1}
			copies = append(copies[:at], append([]coCopy{genuine}, copies[at:]...)...)
			votes, _, err := coReplay(t, copies)
			if votes != 1 || err != nil {
				t.Fatalf("seed %d trial %d order %+v: votes %d, import err %v; want 1 vote, no error", seed, trial, copies, votes, err)
			}
		}
	}
}
