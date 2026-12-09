package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// The QC-jump path buffers its carrier through admitFutureMsg like every
// other path: with the buffer full of verified lower-view entries, the
// carrier still gets in by evicting the lowest view.
func TestAM48_JumpCarrierAdmittedIntoFullBuffer(t *testing.T) {
	setup := newTestSetup(t, 10)
	e, _ := newTestEngine(t, setup, 0)
	for i := 0; i < MaxFutureMessages+20; i++ {
		voter := ValidatorIndex(1 + i%9)
		view := ViewNumber(40 + i%12)
		h := types.Hash{0x31, byte(i), byte(i >> 8)}
		v := &Vote{View: view, BlockHash: h, Voter: voter, Signature: setup.keys[voter].Sign(e.voteSigningMessage(view, h)).Marshal()}
		if err := e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgVote, Payload: v}}); err != nil {
			t.Fatal(err)
		}
	}
	e.mu.Lock()
	full := len(e.futureMsgBuffer)
	e.mu.Unlock()
	if full != MaxFutureMessages {
		t.Fatalf("buffer holds %d, want it full (%d)", full, MaxFutureMessages)
	}
	const far ViewNumber = 60
	q := buildRealQC(t, setup, 30, types.Hash{0x32})
	tm := &TimeoutMessage{View: far, HighQC: *q, Sender: 1, Signature: setup.keys[1].Sign(e.timeoutSigningMessage(far)).Marshal()}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgTimeout, Payload: tm}}); err != nil {
		t.Fatal(err)
	}
	if got := e.CurrentView(); got != 31 {
		t.Fatalf("view %d after the jump, want 31", got)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	found := false
	for _, fm := range e.futureMsgBuffer {
		if fm.view == far && fm.msg.Type == MsgTimeout {
			found = true
		}
	}
	if !found {
		t.Fatal("the jump carrier was not buffered into the full buffer")
	}
}
