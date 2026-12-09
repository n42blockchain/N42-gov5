package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// Review of 1299863b (finding 1): replayed copies of a member's genuine
// messages must not use up its future-buffer slots, and its buffered
// Proposal must not be evicted by its other messages at the same view.
func TestAM48_FutureBufferReplayCannotEvictLeaderProposal(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	const view ViewNumber = 3
	e.mu.Lock()
	leader := e.LeaderForView(view, e.validatorSet())
	e.mu.Unlock()
	send := func(typ ConsensusMsgType, p interface{}) {
		t.Helper()
		if err := e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: typ, Payload: p}}); err != nil {
			t.Fatalf("future message: %v", err)
		}
	}
	h := types.Hash{0x3a}
	prop := &Proposal{View: view, BlockHash: h, Proposer: leader,
		Signature: setup.keys[leader].Sign(e.proposalSigningMessage(view, h)).Marshal()}
	vote := fbSignedVote(setup, e, leader, view, h)
	send(MsgProposal, prop)
	for i := 0; i < 2*MaxFutureMessagesPerSender; i++ {
		send(MsgVote, vote) // replayed genuine vote
		send(MsgProposal, prop)
	}
	count := func() (props, votes int) {
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, fm := range e.futureMsgBuffer {
			if fm.sender != leader {
				continue
			}
			switch fm.msg.Type {
			case MsgProposal:
				props++
			case MsgVote:
				votes++
			}
		}
		return
	}
	if p, v := count(); p != 1 || v != 1 {
		t.Fatalf("after replays the leader holds %d proposal(s) and %d vote(s), want 1 and 1", p, v)
	}
	// Distinct genuine messages of the leader at the same view (here votes
	// for other hashes) fill its cap; the Proposal stays.
	for i := 0; i < 2*MaxFutureMessagesPerSender; i++ {
		send(MsgVote, fbSignedVote(setup, e, leader, view, types.Hash{0x4b, byte(i)}))
	}
	if p, _ := count(); p != 1 {
		t.Fatalf("the leader's buffered Proposal was evicted by its own votes at the same view (%d left)", p)
	}
}
