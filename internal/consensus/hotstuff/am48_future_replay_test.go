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

// Copies of the leader's Proposal that differ only in an unsigned field
// with no certificate (TxRootHash): up to two per key are kept, so a
// tampered copy that arrives first does not shut out the genuine one; a
// third copy with the same key is dropped.
func TestAM48_FutureBufferTamperedCopyKeepsGenuine(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	const view ViewNumber = 3
	e.mu.Lock()
	leader := e.LeaderForView(view, e.validatorSet())
	e.mu.Unlock()
	h := types.Hash{0x5c}
	sig := setup.keys[leader].Sign(e.proposalSigningMessage(view, h)).Marshal()
	mk := func(j byte) *Proposal {
		return &Proposal{View: view, BlockHash: h, Proposer: leader, Signature: sig, TxRootHash: types.Hash{j}}
	}
	for _, p := range []*Proposal{mk(0xee), mk(0x01), mk(0x02)} {
		if err := e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgProposal, Payload: p}}); err != nil {
			t.Fatalf("future proposal: %v", err)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var got []byte
	for _, fm := range e.futureMsgBuffer {
		if p, ok := fm.msg.Payload.(*Proposal); ok {
			got = append(got, p.TxRootHash[0])
		}
	}
	if len(got) != 2 || got[0] != 0xee || got[1] != 0x01 {
		t.Fatalf("buffered proposal copies %x, want the tampered one and the genuine one (ee 01)", got)
	}
}

// The cap-path guard: when the sender's highest view holds only its
// Proposals, another message of that sender at the same view does not
// evict one.
func TestAM48_FutureBufferCapKeepsProposalsAtHighestView(t *testing.T) {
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
	for i := 0; i < MaxFutureMessagesPerSender; i++ {
		h := types.Hash{0x6d, byte(i)}
		send(MsgProposal, &Proposal{View: view, BlockHash: h, Proposer: leader,
			Signature: setup.keys[leader].Sign(e.proposalSigningMessage(view, h)).Marshal()})
	}
	send(MsgVote, fbSignedVote(setup, e, leader, view, types.Hash{0x6e}))
	e.mu.Lock()
	defer e.mu.Unlock()
	props, votes := 0, 0
	for _, fm := range e.futureMsgBuffer {
		switch fm.msg.Type {
		case MsgProposal:
			props++
		case MsgVote:
			votes++
		}
	}
	if props != MaxFutureMessagesPerSender || votes != 0 {
		t.Fatalf("leader holds %d proposals and %d votes, want %d and 0", props, votes, MaxFutureMessagesPerSender)
	}
}
