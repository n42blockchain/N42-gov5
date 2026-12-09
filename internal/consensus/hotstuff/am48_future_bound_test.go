package hotstuff

import (
	"math/rand"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// Bounds of the future buffer under adversarial input (n42-52, B1 and the
// single-append redesign): after every message the buffer holds at most
// MaxFutureMessages, each sender at most MaxFutureMessagesPerSender
// verified entries and each signed Proposal at most
// maxFutureProposalCopies copies (futureBufferBoundsErr).

func fbBounds(t *testing.T, e *ConsensusEngine, step string) {
	t.Helper()
	e.mu.Lock()
	err := e.futureBufferBoundsErr()
	e.mu.Unlock()
	if err != nil {
		t.Fatalf("%s: %v", step, err)
	}
}

// The reviewer's probe: one member leading a view in the window fills its
// cap, then repeats (a fresh lower-view Vote, the evicted Proposal copy
// sent again). The buffer stays bounded after 1000 cycles.
func TestAM48_FutureBufferEvictResendCycleBounded(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _, v := pcFollowerBelow(t, setup, 20)
	leader := int(LeaderForView(v, setup.vs))
	blk := types.Hash{0x5a}
	var copies []*Proposal
	for i := 0; i < maxFutureProposalCopies+1; i++ {
		copies = append(copies, p1Proposal(setup, p1TestIdentity, v, blk,
			p1VoteQC(t, setup, p1TestIdentity, v-2-ViewNumber(i), types.Hash{0x5b, byte(i)}), leader))
	}
	send := func(typ ConsensusMsgType, p interface{}) {
		t.Helper()
		if err := p1Deliver(e, typ, p); err != nil {
			t.Fatal(err)
		}
	}
	vote := func(view ViewNumber, i int) *Vote {
		h := types.Hash{0x5c, byte(i), byte(i >> 8)}
		return &Vote{View: view, BlockHash: h, Voter: ValidatorIndex(leader),
			Signature: setup.keys[leader].Sign(H2V4VoteSigningMessage(p1TestIdentity, view, h)).Marshal()}
	}
	for _, c := range copies {
		send(MsgProposal, c)
	}
	for i := 0; i < MaxFutureMessagesPerSender; i++ {
		send(MsgVote, vote(v+1+ViewNumber(i%20), i))
	}
	fbBounds(t, e, "after the fill")
	for c := 0; c < 1000; c++ {
		send(MsgVote, vote(v+ViewNumber(c%3), 1000+c))
		send(MsgProposal, copies[c%len(copies)])
		if c%50 == 0 {
			fbBounds(t, e, "cycle")
		}
	}
	fbBounds(t, e, "after 1000 cycles")
	e.mu.Lock()
	n := len(e.futureMsgBuffer)
	e.mu.Unlock()
	if n > MaxFutureMessagesPerSender {
		t.Fatalf("one member holds %d entries, above its cap %d", n, MaxFutureMessagesPerSender)
	}
}

// A random adversarial sequence over several senders and views: forged
// signatures, byte duplicates, copies of one signed Proposal with other
// justifies, TxRootHash or PrepareQC, evicted-then-resent messages and
// unknown-set messages. The bounds hold after every step, for several
// seeds, and once a genuine copy of a signed Proposal (here: the zero
// root and the highest justify view offered, v-2) was admitted, a copy
// with that root and justify stays while any copy of that proposal is
// buffered.
func TestAM48_FutureBufferRandomSequenceBounded(t *testing.T) {
	steps := 3000
	if testing.Short() {
		steps = 600
	}
	for _, seed := range []int64{1, 2, 3, 42, 1234} {
		seed := seed
		t.Run("seed", func(t *testing.T) {
			r := rand.New(rand.NewSource(seed))
			setup := newTestSetup(t, 7)
			e, _, v := pcFollowerBelow(t, setup, 8)
			var sent []ConsensusMsg
			type ident struct {
				view   ViewNumber
				sender ValidatorIndex
				block  types.Hash
			}
			genuineIn := map[ident]bool{}
			checkGenuine := func() {
				t.Helper()
				e.mu.Lock()
				defer e.mu.Unlock()
				present, genuine := map[ident]bool{}, map[ident]bool{}
				for _, fm := range e.futureMsgBuffer {
					if p, ok := fm.msg.Payload.(*Proposal); ok && fm.verified {
						id := ident{fm.view, fm.sender, p.BlockHash}
						present[id] = true
						if p.TxRootHash == (types.Hash{}) && p.JustifyQC.View == v-2 {
							genuine[id] = true
						}
					}
				}
				for id := range genuineIn {
					if !present[id] {
						delete(genuineIn, id)
					} else if !genuine[id] {
						t.Fatalf("proposal %x at view %d lost its genuine-root copy", id.block[:2], id.view)
					}
				}
				for id := range genuine {
					genuineIn[id] = true
				}
			}
			qcs := map[ViewNumber]QuorumCertificate{}
			qc := func(view ViewNumber, b byte) QuorumCertificate {
				if q, ok := qcs[view]; ok && b == 0 {
					return q
				}
				h := types.Hash{0x60, b, byte(view)}
				q := p1QC(t, setup.keys, setup.vs, view, h, H2V4VoteSigningMessage(p1TestIdentity, view, h), 0, 1, 2, 3, 4)
				if b == 0 {
					qcs[view] = q
				}
				return q
			}
			for i := 0; i < steps; i++ {
				view := v + ViewNumber(r.Intn(FutureViewWindow-1))
				sender := r.Intn(7)
				var msg ConsensusMsg
				switch k := r.Intn(10); {
				case k < 3: // proposal copy by the view's leader, unsigned fields varied
					leader := int(LeaderForView(view, setup.vs))
					p := p1Proposal(setup, p1TestIdentity, view, types.Hash{0x61, byte(r.Intn(3))},
						qc(ViewNumber(1+r.Intn(int(v)-2)), 0), leader)
					p.TxRootHash = types.Hash{byte(r.Intn(4))}
					if r.Intn(2) == 0 {
						q := qc(ViewNumber(1+r.Intn(int(v)-2)), 0)
						p.PrepareQC = &q
					}
					msg = ConsensusMsg{Type: MsgProposal, Payload: p}
				case k < 6: // genuine vote
					h := types.Hash{0x62, byte(r.Intn(8))}
					msg = ConsensusMsg{Type: MsgVote, Payload: &Vote{View: view, BlockHash: h, Voter: ValidatorIndex(sender),
						Signature: setup.keys[sender].Sign(H2V4VoteSigningMessage(p1TestIdentity, view, h)).Marshal()}}
				case k < 7: // forged vote claiming sender
					msg = ConsensusMsg{Type: MsgVote, Payload: &Vote{View: view, BlockHash: types.Hash{0x63, byte(i)},
						Voter: ValidatorIndex(sender), Signature: []byte{byte(i), 1, 2}}}
				default: // resend an earlier message (duplicate or evicted-then-resent)
					if len(sent) == 0 {
						continue
					}
					msg = sent[r.Intn(len(sent))]
				}
				sent = append(sent, msg)
				_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: msg})
				fbBounds(t, e, "random step")
				checkGenuine()
			}
		})
	}
}
