package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

func fbSendVote(t *testing.T, e *ConsensusEngine, v *Vote) {
	t.Helper()
	if err := e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgVote, Payload: v}}); err != nil {
		t.Fatalf("future vote: %v", err)
	}
}

func fbSignedVote(setup *testSetup, e *ConsensusEngine, voter ValidatorIndex, view ViewNumber, hash types.Hash) *Vote {
	return &Vote{View: view, BlockHash: hash, Voter: voter,
		Signature: setup.keys[voter].Sign(e.voteSigningMessage(view, hash)).Marshal()}
}

// A future message whose view's set is known is verified before it is
// buffered; a bad signature or a Proposal from a non-leader is dropped.
func TestAM48_FutureBufferDropsUnverifiedWhenSetKnown(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	fbSendVote(t, e, &Vote{View: 2, BlockHash: types.Hash{1}, Voter: 1, Signature: []byte{1, 2, 3}})
	e.mu.Lock()
	notLeader := (e.LeaderForView(3, e.validatorSet()) + 1) % 4
	e.mu.Unlock()
	h := types.Hash{2}
	prop := &Proposal{View: 3, BlockHash: h, Proposer: notLeader,
		Signature: setup.keys[notLeader].Sign(e.proposalSigningMessage(3, h)).Marshal()}
	_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgProposal, Payload: prop}})
	e.mu.Lock()
	defer e.mu.Unlock()
	if n := len(e.futureMsgBuffer); n != 0 {
		t.Fatalf("buffered %d unverifiable future message(s), want 0", n)
	}
}

// A sender at its cap whose new verified message ties its highest buffered
// view keeps the new message (the old one at that view is replaced).
func TestAM48_FutureBufferTieAtSenderHighestKeepsNew(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	for i := 0; i < MaxFutureMessagesPerSender; i++ {
		fbSendVote(t, e, fbSignedVote(setup, e, 2, 2, types.Hash{0x10, byte(i)}))
	}
	last := types.Hash{0x20}
	fbSendVote(t, e, fbSignedVote(setup, e, 2, 2, last))
	fbSendVote(t, e, fbSignedVote(setup, e, 2, 3, types.Hash{0x30})) // above its highest: dropped
	e.mu.Lock()
	defer e.mu.Unlock()
	held, found := 0, false
	for _, fm := range e.futureMsgBuffer {
		if fm.sender != 2 {
			continue
		}
		held++
		if fm.view != 2 {
			t.Fatalf("sender 2 holds view %d, want only view 2", fm.view)
		}
		if fm.msg.Payload.(*Vote).BlockHash == last {
			found = true
		}
	}
	if held != MaxFutureMessagesPerSender || !found {
		t.Fatalf("sender 2 holds %d (want %d), newest kept %v", held, MaxFutureMessagesPerSender, found)
	}
}

// Messages whose view's set is not known yet go to their own bounded
// bucket and never evict a verified message; the whole buffer stays within
// MaxFutureMessages.
func TestAM48_FutureBufferUnknownSetBucketNeverEvictsVerified(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.mu.Lock()
	e.epochManager = NewEpochManagerWithLength(setup.vs, 10)
	e.mu.Unlock()
	verified := types.Hash{0x77}
	fbSendVote(t, e, fbSignedVote(setup, e, 1, 2, verified))
	for i := 0; i < MaxFutureUnverified+40; i++ {
		// Views 25..44 lie two or more epochs ahead: no exact set.
		fbSendVote(t, e, &Vote{View: ViewNumber(25 + i%20), BlockHash: types.Hash{0x88, byte(i)}, Voter: 1, Signature: []byte{byte(i)}})
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	unverified, found := 0, false
	for _, fm := range e.futureMsgBuffer {
		if !fm.verified {
			unverified++
			continue
		}
		if fm.msg.Payload.(*Vote).BlockHash == verified {
			found = true
		}
	}
	if !found {
		t.Fatal("the verified future vote was evicted by unknown-set messages")
	}
	if unverified != MaxFutureUnverified {
		t.Fatalf("unknown-set bucket holds %d, want %d", unverified, MaxFutureUnverified)
	}
	if err := e.futureBufferBoundsErr(); err != nil {
		t.Fatal(err)
	}
	if n := len(e.futureMsgBuffer); n > MaxFutureMessages {
		t.Fatalf("buffer holds %d, above the bound %d", n, MaxFutureMessages)
	}
}

// A byte-identical copy is dropped before any check, also in the
// unknown-set bucket, which has no other dedup (second review, finding 4).
func TestAM48_FutureBufferByteIdenticalDroppedBeforeCheck(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.mu.Lock()
	e.epochManager = NewEpochManagerWithLength(setup.vs, 10)
	e.mu.Unlock()
	v := &Vote{View: 25, BlockHash: types.Hash{0x91}, Voter: 1, Signature: []byte{1, 2, 3}}
	for i := 0; i < 5; i++ {
		fbSendVote(t, e, v)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if n := len(e.futureMsgBuffer); n != 1 {
		t.Fatalf("buffered %d byte-identical copies, want 1", n)
	}
}
