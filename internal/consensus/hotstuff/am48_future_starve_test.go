package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// Review of 3ebe9946 (finding 1): the per-sender cap was keyed on the
// claimed, unauthenticated sender index, so MaxFutureMessagesPerSender
// forged votes "from" a member at view 2 made the node drop that member's
// real vote for view 2. A forged message must cost the member nothing.
func TestAM48_FutureBufferForgedSenderCannotStarveMember(t *testing.T) {
	setup := newTestSetup(t, 4)
	engine, _ := newTestEngine(t, setup, 0)
	send := func(v *Vote) {
		t.Helper()
		if err := engine.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgVote, Payload: v}}); err != nil {
			t.Fatalf("future vote: %v", err)
		}
	}
	for i := 0; i < MaxFutureMessagesPerSender; i++ {
		send(&Vote{View: 2, BlockHash: types.Hash{0xf0, byte(i)}, Voter: 2, Signature: []byte{byte(i), 1, 2, 3}})
	}
	real := types.Hash{0xaa}
	send(&Vote{View: 2, BlockHash: real, Voter: 2, Signature: setup.keys[2].Sign(engine.voteSigningMessage(2, real)).Marshal()})

	engine.mu.Lock()
	defer engine.mu.Unlock()
	found := false
	for _, fm := range engine.futureMsgBuffer {
		if v, ok := fm.msg.Payload.(*Vote); ok && v.BlockHash == real {
			found = true
		}
	}
	if !found {
		t.Fatalf("the member's real future vote was dropped after %d forged ones (buffer %d)",
			MaxFutureMessagesPerSender, len(engine.futureMsgBuffer))
	}
}
