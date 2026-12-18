// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"strings"
	"testing"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

// guardOnP2P reports the consensus gossip guard on and exposes no pubsub router.
type guardOnP2P struct{}

func (guardOnP2P) ConsensusGossipGuardEnabled() bool { return true }

// Section 5 unit cases for the consensus gossip guard, through the real topic
// validator: a valid message of every type is Accepted once; a forged
// signature is Ignored and not delivered; a valid signature rewrapped with
// an invalid certificate is Ignored, delivered locally and does not take
// the key, so the honest copy is still Accepted; a far-future message is
// delivered locally only; an own message bypasses the guard.
func TestGossipGuardVerdicts(t *testing.T) {
	setup := newTestSetup(t, floodN)
	e, _ := newTestEngine(t, setup, 0)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	k := &floodKeys{setup: setup, ref: e}
	s := vtfService(t, e)
	s.p2p = struct {
		guardOnP2P
		vtfSelfP2P
	}{vtfSelfP2P: vtfSelfP2P{id: "self"}}
	s.guard = newGossipGuard()
	late := make(chan lateGossip, 64)
	s.guard.local = late
	val := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, late)
	ctx := context.Background()
	const v = ViewNumber(50)
	e.viewHint.Store(uint64(v))
	certs := map[ViewNumber]QuorumCertificate{v - 2: k.voteQC(v - 2), v - 1: k.voteQC(v - 1), v: k.voteQC(v)}
	msgs := k.honestView(t, v, certs)
	from := peer.ID("relay")
	pm := func(m *ConsensusMsg) *pubsub.Message {
		x := vtfPubsubMsg(vtfGossip(t, m), false)
		x.ReceivedFrom = from
		return x
	}
	drainLate := func() int {
		n := 0
		for {
			select {
			case <-late:
				n++
			default:
				return n
			}
		}
	}

	// Rewrapped first: valid signature, invalid HighTC.
	vote := msgs[1].msg.Payload.(*Vote)
	bad := *vote
	bad.HighTC = &TimeoutCertificate{View: v - 1, AggregateSignature: k.sign(floodByz, []byte("x")), Signers: floodQuorumBitmap()}
	if r := val(ctx, from, pm(&ConsensusMsg{Type: MsgVote, Payload: &bad})); r != pubsub.ValidationIgnore {
		t.Fatalf("rewrapped vote: %v, want ignore", r)
	}
	if n := drainLate(); n != 1 {
		t.Fatalf("rewrapped vote handed to the engine %d times, want 1", n)
	}
	// Every honest message is Accepted once, the second copy Ignored.
	for _, m := range msgs {
		if r := val(ctx, from, pm(m.msg)); r != pubsub.ValidationAccept {
			t.Fatalf("%v from %d: %v, want accept", m.msg.Type, m.origin, r)
		}
		if r := val(ctx, from, pm(m.msg)); r != pubsub.ValidationIgnore {
			t.Fatalf("second %v: %v, want ignore", m.msg.Type, r)
		}
	}
	// Forged signature: a fresh key slot (view v+1), wrong signature.
	forged := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v + 1, BlockHash: floodBlock(v + 1), Voter: 2,
		Signature: k.sign(3, e.voteSigningMessage(v+1, floodBlock(v+1)))}}
	if r := val(ctx, from, pm(forged)); r != pubsub.ValidationIgnore {
		t.Fatalf("forged: %v, want ignore", r)
	}
	if n := drainLate(); n != 0 {
		t.Fatalf("forged vote handed to the engine %d times", n)
	}
	// The real one for that slot still passes.
	good := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v + 1, BlockHash: floodBlock(v + 1), Voter: 2,
		Signature: k.sign(2, e.voteSigningMessage(v+1, floodBlock(v+1)))}}
	if r := val(ctx, from, pm(good)); r != pubsub.ValidationAccept {
		t.Fatalf("good after forged: %v, want accept", r)
	}
	// Far future: delivered locally, not forwarded.
	far := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v + 10, BlockHash: floodBlock(v + 10), Voter: 2,
		Signature: k.sign(2, e.voteSigningMessage(v+10, floodBlock(v+10)))}}
	if r := val(ctx, from, pm(far)); r != pubsub.ValidationIgnore {
		t.Fatalf("far future: %v, want ignore", r)
	}
	if n := drainLate(); n != 1 {
		t.Fatalf("far future handed to the engine %d times, want 1", n)
	}
	// Own message: not judged by the guard, even a duplicate key.
	own := pm(msgs[1].msg)
	own.ReceivedFrom = "self"
	if r := val(ctx, "self", own); r != pubsub.ValidationAccept {
		t.Fatalf("own: %v, want accept", r)
	}
	st := s.guard.stats()
	if st.BadSig != 1 || st.BadCert != 1 || st.FarFuture != 1 || st.Forward != uint64(len(msgs))+1 {
		t.Fatalf("stats %+v", st)
	}
}

// With the guard off (no ConsensusGossipGuardEnabled, or reporting false),
// no guard is set up, the validator is registered with no options (not
// inline), a forged signature is Accepted as on a guard-less node, and no
// copy carries the verified flag.
func TestGossipGuardOffIsMain(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.SetProfile1(setup.vs)
	s := vtfService(t, e)
	for _, p := range []any{nil, vtfSelfP2P{id: "self"}, struct {
		guardOffP2P
		vtfSelfP2P
	}{vtfSelfP2P: vtfSelfP2P{id: "self"}}} {
		if p != nil {
			s.p2p = p.(P2PPublisher)
		}
		if gossipGuardOn(s.p2p) {
			t.Fatal("guard on without the switch")
		}
		if opts := s.setupGossipGuard("topic", &encoder.SszNetworkEncoder{}); opts != nil || s.guard != nil {
			t.Fatalf("guard off: %d validator options, guard %v; want none", len(opts), s.guard != nil)
		}
	}
	val := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, nil)
	forged := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: e.CurrentView(), Voter: 1, Signature: make([]byte, 96)}}
	m := vtfPubsubMsg(vtfGossip(t, forged), false)
	if r := val(context.Background(), "p", m); r != pubsub.ValidationAccept {
		t.Fatalf("guard off: %v, want accept (guard-less behaviour)", r)
	}
	if dg, ok := m.ValidatorData.(*decodedGossip); !ok || dg.verified {
		t.Fatalf("guard off: validator data %+v, want unverified", m.ValidatorData)
	}
}

// guardOffP2P has the switch and reports it off.
type guardOffP2P struct{}

func (guardOffP2P) ConsensusGossipGuardEnabled() bool { return false }

// Amendment 1 point 2: the guard flags every copy whose signer signature it
// verified (forwarded or handed to the engine locally), and no other.
func TestGossipGuardVerifiedFlag(t *testing.T) {
	k, e, s, val, late := guardFixture(t)
	ctx := context.Background()
	const v = ViewNumber(50)
	certs := map[ViewNumber]QuorumCertificate{v - 2: k.voteQC(v - 2), v - 1: k.voteQC(v - 1), v: k.voteQC(v)}
	for _, m := range k.honestView(t, v, certs) {
		pm := guardMsg(t, m.msg, "relay")
		if r := val(ctx, "relay", pm); r != pubsub.ValidationAccept {
			t.Fatalf("%v: %v, want accept", m.msg.Type, r)
		}
		_, _, _, signing := gossipGuardKey(e, m.msg)
		if dg := pm.ValidatorData.(*decodedGossip); dg.verified != (signing != nil) {
			t.Fatalf("%v: verified %v, want %v", m.msg.Type, dg.verified, signing != nil)
		}
	}
	// A valid signature with an invalid carried certificate: delivered
	// locally, flagged (the signature itself verified).
	vote := &Vote{View: v + 1, BlockHash: floodBlock(v + 1), Voter: 2, Signature: k.sign(2, e.voteSigningMessage(v+1, floodBlock(v+1))),
		HighTC: &TimeoutCertificate{View: v - 1, AggregateSignature: k.sign(floodByz, []byte("x")), Signers: floodQuorumBitmap()}}
	if r := val(ctx, "relay", guardMsg(t, &ConsensusMsg{Type: MsgVote, Payload: vote}, "relay")); r != pubsub.ValidationIgnore {
		t.Fatalf("rewrapped vote: %v, want ignore", r)
	}
	if g := <-late; !g.verified {
		t.Fatal("rewrapped vote with a valid signature handed over unflagged")
	}
	// A re-forward of a known root (a Timeout whose HighQC is raised): the
	// signature bytes are those verified before, so it is flagged without
	// a second pairing.
	tsig := k.sign(3, e.timeoutSigningMessage(v+1))
	tm := func(high ViewNumber) *pubsub.Message {
		return guardMsg(t, &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: v + 1, HighQC: k.voteQC(high), Sender: 3, Signature: tsig}}, "relay")
	}
	if r := val(ctx, "relay", tm(v-2)); r != pubsub.ValidationAccept {
		t.Fatalf("timeout: %v, want accept", r)
	}
	bls := s.guard.stats().BLSVerified
	pm := tm(v - 1)
	if r := val(ctx, "relay", pm); r != pubsub.ValidationAccept {
		t.Fatalf("raised timeout: %v, want accept (re-forward)", r)
	}
	if !pm.ValidatorData.(*decodedGossip).verified || s.guard.stats().BLSVerified != bls {
		t.Fatal("re-forward of a verified signature not flagged without a pairing")
	}
	// Far future: not forwarded, but the vote's signature is checked
	// (review S6), so it is handed over flagged. A far-future Timeout is
	// handed over unchecked, unflagged.
	far := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v + 10, BlockHash: floodBlock(v + 10), Voter: 2,
		Signature: k.sign(2, e.voteSigningMessage(v+10, floodBlock(v+10)))}}
	if r := val(ctx, "relay", guardMsg(t, far, "relay")); r != pubsub.ValidationIgnore {
		t.Fatalf("far future: %v, want ignore", r)
	}
	if g := <-late; !g.verified {
		t.Fatal("far-future vote handed over unflagged")
	}
	farTm := &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: v + 10, HighQC: k.voteQC(v - 1), Sender: 2,
		Signature: k.sign(2, e.timeoutSigningMessage(v+10))}}
	if r := val(ctx, "relay", guardMsg(t, farTm, "relay")); r != pubsub.ValidationIgnore {
		t.Fatalf("far-future timeout: %v, want ignore", r)
	}
	if g := <-late; g.verified {
		t.Fatal("far-future timeout flagged without a check")
	}
}

// Review S6: stale (late window) and far-ahead votes and commit votes get
// the guard's signature check without forwarding state. Forged copies are
// dropped before the engine; genuine ones are handed over flagged. Guard
// off: stale copies are handed over unchecked and unflagged, as before.
func TestGossipGuardStaleAndFarVotesChecked(t *testing.T) {
	k, e, s, val, late := guardFixture(t)
	ctx := context.Background()
	const v = ViewNumber(50)
	mk := func(commit bool, view ViewNumber, signer int) *ConsensusMsg {
		b := floodBlock(view)
		if commit {
			return &ConsensusMsg{Type: MsgCommitVote, Payload: &CommitVote{View: view, BlockHash: b, Voter: 2, Signature: k.sign(signer, e.commitSigningMessage(view, b))}}
		}
		return &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: view, BlockHash: b, Voter: 2, Signature: k.sign(signer, e.voteSigningMessage(view, b))}}
	}
	for _, commit := range []bool{false, true} {
		for _, view := range []ViewNumber{v - 2, v + 10} {
			if r := val(ctx, "byz", guardMsg(t, mk(commit, view, 3), "byz")); r != pubsub.ValidationIgnore {
				t.Fatalf("forged commit=%v view %d: %v, want ignore", commit, view, r)
			}
			select {
			case <-late:
				t.Fatalf("forged commit=%v view %d handed to the engine", commit, view)
			default:
			}
			if r := val(ctx, "relay", guardMsg(t, mk(commit, view, 2), "relay")); r != pubsub.ValidationIgnore {
				t.Fatalf("genuine commit=%v view %d: %v, want ignore (not forwarded)", commit, view, r)
			}
			select {
			case g := <-late:
				if !g.verified {
					t.Fatalf("genuine commit=%v view %d handed over unflagged", commit, view)
				}
			default:
				t.Fatalf("genuine commit=%v view %d not handed to the engine", commit, view)
			}
		}
	}
	s.guard.mu.Lock()
	n := len(s.guard.forwarded)
	s.guard.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d keys kept for copies that are not forwarded", n)
	}

	// Guard off: a stale forged vote reaches the late path unflagged.
	s.guard = nil
	off := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, late)
	_ = off(ctx, "byz", guardMsg(t, mk(false, v-2, 3), "byz"))
	select {
	case g := <-late:
		if g.verified {
			t.Fatal("guard off: stale copy flagged")
		}
	default:
		t.Fatal("guard off: stale copy not handed to the late path")
	}
}

// guardFixture is a guard-on validator at view 50 of a seven-member set.
func guardFixture(t *testing.T) (*floodKeys, *ConsensusEngine, *Service, pubsub.ValidatorEx, chan lateGossip) {
	t.Helper()
	setup := newTestSetup(t, floodN)
	e, _ := newTestEngine(t, setup, 0)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	s := vtfService(t, e)
	s.p2p = struct {
		guardOnP2P
		vtfSelfP2P
	}{vtfSelfP2P: vtfSelfP2P{id: "self"}}
	s.guard = newGossipGuard()
	late := make(chan lateGossip, 64)
	// The tests read stale and guard hand-offs from one channel; the
	// separate queues are tested in TestGossipGuardOwnHandOffQueue.
	s.guard.local = late
	e.viewHint.Store(50)
	return &floodKeys{setup: setup, ref: e}, e, s, s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, late), late
}

func guardMsg(t *testing.T, m *ConsensusMsg, from peer.ID) *pubsub.Message {
	x := vtfPubsubMsg(vtfGossip(t, m), false)
	x.ReceivedFrom = from
	return x
}

// Ruling item 1: per (type, view, signer) two distinct roots are
// forwarded (the second is equivocation evidence); a third valid root is
// delivered locally only.
func TestGossipGuardTwoRoots(t *testing.T) {
	k, e, s, val, late := guardFixture(t)
	ctx := context.Background()
	const v = ViewNumber(50)
	for _, typ := range []ConsensusMsgType{MsgProposal, MsgVote, MsgCommitVote} {
		var got []pubsub.ValidationResult
		for j := 0; j < 3; j++ {
			h := floodBlock(1000 + ViewNumber(j))
			var m *ConsensusMsg
			switch typ {
			case MsgProposal:
				m = &ConsensusMsg{Type: typ, Payload: &Proposal{View: v, BlockHash: h, Proposer: floodByz,
					JustifyQC: k.voteQC(v - 1), Signature: k.sign(floodByz, e.proposalSigningMessage(v, h))}}
			case MsgVote:
				m = &ConsensusMsg{Type: typ, Payload: &Vote{View: v, BlockHash: h, Voter: floodByz,
					Signature: k.sign(floodByz, e.voteSigningMessage(v, h))}}
			default:
				m = &ConsensusMsg{Type: typ, Payload: &CommitVote{View: v, BlockHash: h, Voter: floodByz,
					Signature: k.sign(floodByz, e.commitSigningMessage(v, h))}}
			}
			got = append(got, val(ctx, "relay", guardMsg(t, m, "relay")))
		}
		want := []pubsub.ValidationResult{pubsub.ValidationAccept, pubsub.ValidationAccept, pubsub.ValidationIgnore}
		for j := range want {
			if got[j] != want[j] {
				t.Fatalf("%v root %d: %v, want %v", typ, j+1, got[j], want[j])
			}
		}
		if n := s.guard.forwardedRoots(guardKey{typ: typ, view: v, signer: floodByz}); n != 2 {
			t.Fatalf("%v: %d roots forwarded, want 2", typ, n)
		}
		select {
		case <-late:
		default:
			t.Fatalf("%v: third root not handed to the engine", typ)
		}
	}
	st := s.guard.stats()
	if st.SecondRoot != 3 || st.ExtraRoot != 3 {
		t.Fatalf("stats %+v", st)
	}
}

// Ruling item 2 (section 8): a Timeout re-sent with a strictly higher
// HighQC is re-forwarded, at most twice per (key, root); a lower one is not;
// the signer's own copy is forwarded and counts only when it adds nothing.
func TestGossipGuardReforwardHigherCert(t *testing.T) {
	k, e, s, val, _ := guardFixture(t)
	ctx := context.Background()
	const v = ViewNumber(50)
	signerPeer := peer.ID("member-2")
	s.guard.signerPeer = map[ValidatorIndex]peer.ID{2: signerPeer}
	sig := k.sign(2, e.timeoutSigningMessage(v))
	tm := func(high ViewNumber) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: v, HighQC: k.voteQC(high), Sender: 2, Signature: sig}}
	}
	steps := []struct {
		name string
		high ViewNumber
		from peer.ID
		want pubsub.ValidationResult
	}{
		{"first", v - 3, "relay", pubsub.ValidationAccept},
		{"lower", v - 4, "relay", pubsub.ValidationIgnore},
		{"same", v - 3, "relay", pubsub.ValidationIgnore},
		{"higher 1", v - 2, "relay", pubsub.ValidationAccept},
		{"higher 2", v - 1, "relay", pubsub.ValidationAccept},
		{"higher 3, bound reached", v, "relay", pubsub.ValidationIgnore},
		{"signer's own, higher, past the bound (exemption)", v, signerPeer, pubsub.ValidationAccept},
		{"signer's own, nothing higher", v, signerPeer, pubsub.ValidationIgnore},
	}
	for _, st := range steps {
		if r := val(ctx, st.from, guardMsg(t, tm(st.high), st.from)); r != st.want {
			t.Fatalf("%s: %v, want %v", st.name, r, st.want)
		}
	}
	if st := s.guard.stats(); st.Reforward != 3 || st.BLSVerified != 1 {
		t.Fatalf("stats %+v (want 3 re-forwards and one pairing for the one signature)", st)
	}

	// A fresh key: the signer's own copy that adds nothing is not
	// re-forwarded (amendment 2 point B, strict reading).
	sig3 := k.sign(3, e.timeoutSigningMessage(v))
	t3 := &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: v, HighQC: k.voteQC(v - 1), Sender: 3, Signature: sig3}}
	s.guard.signerPeer[3] = "member-3"
	for j, want := range []pubsub.ValidationResult{pubsub.ValidationAccept, pubsub.ValidationIgnore, pubsub.ValidationIgnore} {
		if r := val(ctx, "member-3", guardMsg(t, t3, "member-3")); r != want {
			t.Fatalf("own copy %d: %v, want %v", j, r, want)
		}
	}
	// Without a mapping there is no exemption: the bound of two holds for
	// a strictly higher copy from the signer's (unmapped) peer.
	sig4 := k.sign(4, e.timeoutSigningMessage(v))
	t4 := func(high ViewNumber) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: v, HighQC: k.voteQC(high), Sender: 4, Signature: sig4}}
	}
	for j, st := range []struct {
		high ViewNumber
		want pubsub.ValidationResult
	}{{v - 4, pubsub.ValidationAccept}, {v - 3, pubsub.ValidationAccept}, {v - 2, pubsub.ValidationAccept}, {v - 1, pubsub.ValidationIgnore}} {
		if r := val(ctx, "member-4", guardMsg(t, t4(st.high), "member-4")); r != st.want {
			t.Fatalf("unmapped signer copy %d: %v, want %v", j, r, st.want)
		}
	}
}

// Section 8: a proposal copy of a forwarded root with another TxRootHash is
// delivered locally only, never forwarded.
func TestGossipGuardProposalTxRoot(t *testing.T) {
	k, e, _, val, late := guardFixture(t)
	ctx := context.Background()
	const v = ViewNumber(50)
	h := floodBlock(v)
	p := &Proposal{View: v, BlockHash: h, Proposer: 2, JustifyQC: k.voteQC(v - 1), TxRootHash: floodBlock(1),
		Signature: k.sign(2, e.proposalSigningMessage(v, h))}
	if r := val(ctx, "relay", guardMsg(t, &ConsensusMsg{Type: MsgProposal, Payload: p}, "relay")); r != pubsub.ValidationAccept {
		t.Fatalf("first: %v", r)
	}
	q := *p
	q.TxRootHash = floodBlock(2)
	if r := val(ctx, "relay", guardMsg(t, &ConsensusMsg{Type: MsgProposal, Payload: &q}, "relay")); r != pubsub.ValidationIgnore {
		t.Fatalf("other TxRootHash: %v, want ignore", r)
	}
	select {
	case <-late:
	default:
		t.Fatal("other TxRootHash not handed to the engine")
	}
}

// Section 8 (a)/(b) (coordinator ruling): once a Timeout's forward bound is
// burnt, (a) the signer's own copy is still handed to the engine, once per
// carried certificate, and (b) a relayed copy whose HighQC is higher than
// every one delivered locally is handed to the engine; neither is
// forwarded, and anything else is dropped.
func TestGossipGuardLocalDelivery(t *testing.T) {
	k, e, s, val, late := guardFixture(t)
	ctx := context.Background()
	const v = ViewNumber(50)
	h := peer.ID("member-4")
	s.guard.signerPeer = map[ValidatorIndex]peer.ID{4: h}
	sig := k.sign(4, e.timeoutSigningMessage(v))
	tm := func(high ViewNumber) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: v, HighQC: k.voteQC(high), Sender: 4, Signature: sig}}
	}
	handed := func() int {
		n := 0
		for {
			select {
			case <-late:
				n++
			default:
				return n
			}
		}
	}
	// The attacker burns the first copy and both re-forwards.
	for _, high := range []ViewNumber{v - 4, v - 3, v - 2} {
		if r := val(ctx, "byz", guardMsg(t, tm(high), "byz")); r != pubsub.ValidationAccept {
			t.Fatalf("attacker copy %d: %v, want accept", high, r)
		}
	}
	steps := []struct {
		name   string
		high   ViewNumber
		from   peer.ID
		handed int
	}{
		{"(b) relayed, higher than every local delivery", v - 1, "relay", 1},
		{"(b) same certificate again", v - 1, "relay", 0},
		{"lower, relayed", v - 3, "relay", 0},
		{"(a) the signer's own copy, lower", v - 3, h, 1},
		{"(a) the same own copy again", v - 3, h, 0},
		{"(a) the signer's own copy, another certificate", v - 4, h, 1},
	}
	for _, st := range steps {
		if r := val(ctx, st.from, guardMsg(t, tm(st.high), st.from)); r != pubsub.ValidationIgnore {
			t.Fatalf("%s: %v, want ignore (not forwarded)", st.name, r)
		}
		if n := handed(); n != st.handed {
			t.Fatalf("%s: handed to the engine %d times, want %d", st.name, n, st.handed)
		}
	}
	if got := s.guard.stats().LocalDeliver; got != 3 {
		t.Fatalf("local deliveries %d, want 3", got)
	}
}

// The own-signed lane decoder reads the signer from the wire bytes of each
// signed type, and reports none for certificate-only messages, for another
// topic and for bytes that do not decode.
func TestGossipGuardSignerDecoder(t *testing.T) {
	s := &Service{engine: &HotStuff{chainConfig: vtfProfile1Config()}}
	const topic = "/n42/consensus/ssz_snappy"
	dec := s.consensusSignerDecoder(topic)
	var h [32]byte
	h[0] = 1
	sig := make([]byte, 96)
	cases := []struct {
		msg  *ConsensusMsg
		want int
		ok   bool
	}{
		{&ConsensusMsg{Type: MsgProposal, Payload: &Proposal{View: 9, BlockHash: h, Proposer: 3, Signature: sig}}, 3, true},
		{&ConsensusMsg{Type: MsgVote, Payload: &Vote{View: 9, BlockHash: h, Voter: 4, Signature: sig}}, 4, true},
		{&ConsensusMsg{Type: MsgCommitVote, Payload: &CommitVote{View: 9, BlockHash: h, Voter: 5, Signature: sig}}, 5, true},
		{&ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: 9, Sender: 6, Signature: sig}}, 6, true},
		{&ConsensusMsg{Type: MsgNewView, Payload: &NewViewMsg{View: 9, Leader: 2, Signature: sig}}, 2, true},
		{&ConsensusMsg{Type: MsgPrepareQC, Payload: &PrepareQCMsg{View: 9, BlockHash: h}}, 0, false},
	}
	for _, c := range cases {
		w := vtfGossipTB(t, c.msg)
		got, ok := dec(topic, w)
		if ok != c.ok || (ok && got != c.want) {
			t.Fatalf("%v: signer %d ok %v, want %d %v", c.msg.Type, got, ok, c.want, c.ok)
		}
		if _, ok := dec(topic+"x", w); ok {
			t.Fatalf("%v: decoded on another topic", c.msg.Type)
		}
	}
	if _, ok := dec(topic, []byte{0xff, 0x00, 0x01}); ok {
		t.Fatal("garbage decoded")
	}
}

// Amendment 2 point A (review B1): a certificate-only message is forwarded
// only when its certificate verifies in its type's domain and is bound to
// it (same view, same block hash, view not 0). A copy failing this is
// Ignored, not handed to the engine, and takes no root slot, so two forged
// copies cannot crowd out the genuine one. No key state is kept above the
// forward window, Decide included.
func TestGossipGuardCertOnlyBinding(t *testing.T) {
	k, e, s, val, late := guardFixture(t)
	ctx := context.Background()
	const v = ViewNumber(50)
	b := floodBlock(v)
	other := floodBlock(v - 7)
	pqc := k.voteQC(v)
	cqc := k.commitQC(v)
	zero := QuorumCertificate{BlockHash: b, AggregateSignature: pqc.AggregateSignature, Signers: pqc.Signers}
	mismatchedView := k.voteQC(v - 1)
	forged := []struct {
		name string
		msg  *ConsensusMsg
	}{
		{"decide, QC view 0", &ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: v, BlockHash: b, CommitQC: zero}}},
		{"decide, QC of another view", &ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: v, BlockHash: mismatchedView.BlockHash, CommitQC: k.commitQC(v - 1)}}},
		{"decide, other block hash", &ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: v, BlockHash: other, CommitQC: cqc}}},
		{"decide, vote-domain QC", &ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: v, BlockHash: b, CommitQC: pqc}}},
		{"prepareQC, QC view 0", &ConsensusMsg{Type: MsgPrepareQC, Payload: &PrepareQCMsg{View: v, BlockHash: b, QC: zero}}},
		{"prepareQC, QC of another view", &ConsensusMsg{Type: MsgPrepareQC, Payload: &PrepareQCMsg{View: v, BlockHash: mismatchedView.BlockHash, QC: mismatchedView}}},
		{"prepareQC, commit-domain QC", &ConsensusMsg{Type: MsgPrepareQC, Payload: &PrepareQCMsg{View: v, BlockHash: b, QC: cqc}}},
	}
	for _, f := range forged {
		if r := val(ctx, "byz", guardMsg(t, f.msg, "byz")); r != pubsub.ValidationIgnore {
			t.Fatalf("%s: %v, want ignore", f.name, r)
		}
		select {
		case <-late:
			t.Fatalf("%s: handed to the engine", f.name)
		default:
		}
	}
	for _, typ := range []ConsensusMsgType{MsgDecide, MsgPrepareQC} {
		if n := s.guard.forwardedRoots(guardKey{typ: typ, view: v, signer: guardCertOnlySigner}); n != 0 {
			t.Fatalf("%v: %d root slots taken by forged copies", typ, n)
		}
	}
	// The genuine messages are forwarded.
	for _, m := range []*ConsensusMsg{
		{Type: MsgDecide, Payload: &Decide{View: v, BlockHash: b, CommitQC: cqc}},
		{Type: MsgPrepareQC, Payload: &PrepareQCMsg{View: v, BlockHash: b, QC: pqc}},
	} {
		if r := val(ctx, "relay", guardMsg(t, m, "relay")); r != pubsub.ValidationAccept {
			t.Fatalf("genuine %v: %v, want accept", m.Type, r)
		}
	}
	// Far ahead: no key state. A forged Decide is dropped; a genuine one
	// is forwarded without a key.
	far := v + 1_000_000
	if r := val(ctx, "byz", guardMsg(t, &ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: far, BlockHash: b, CommitQC: QuorumCertificate{View: far, BlockHash: b, AggregateSignature: cqc.AggregateSignature, Signers: cqc.Signers}}}, "byz")); r != pubsub.ValidationIgnore {
		t.Fatalf("forged far Decide: %v, want ignore", r)
	}
	fv := v + 3
	if r := val(ctx, "relay", guardMsg(t, &ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: fv, BlockHash: floodBlock(fv), CommitQC: k.commitQC(fv)}}, "relay")); r != pubsub.ValidationAccept {
		t.Fatalf("genuine far Decide: %v, want accept", r)
	}
	s.guard.mu.Lock()
	for key := range s.guard.forwarded {
		if key.view > v+guardForwardAhead {
			t.Errorf("key state at view %d above the forward window", key.view)
		}
	}
	s.guard.mu.Unlock()
	_ = e
}

// Review S1: a carried certificate at view 0 counts as absent, so a copy
// re-wrapped with one is not "higher" and burns no re-forward (and no
// pairing).
func TestGossipGuardViewZeroCertIsAbsent(t *testing.T) {
	k, e, s, val, _ := guardFixture(t)
	ctx := context.Background()
	const v = ViewNumber(50)
	sig := k.sign(2, e.voteSigningMessage(v, floodBlock(v)))
	vote := func(tc *TimeoutCertificate) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: floodBlock(v), Voter: 2, Signature: sig, HighTC: tc}}
	}
	if r := val(ctx, "relay", guardMsg(t, vote(nil), "relay")); r != pubsub.ValidationAccept {
		t.Fatalf("first: %v, want accept", r)
	}
	zero := &TimeoutCertificate{View: 0}
	for i := 0; i < 3; i++ {
		if r := val(ctx, "byz", guardMsg(t, vote(zero), "byz")); r != pubsub.ValidationIgnore {
			t.Fatalf("view-0 HighTC copy %d: %v, want ignore", i, r)
		}
	}
	k0, _, _, signing := gossipGuardKey(e, vote(nil))
	if n := s.guard.reforwardsOf(k0, string(signing)); n != 0 {
		t.Fatalf("view-0 certificate burned %d re-forwards", n)
	}
	if carriedOf(vote(zero)) != carriedOf(vote(nil)) || carriedID(vote(zero)) != carriedID(vote(nil)) {
		t.Fatal("a view-0 certificate is not absent in carriedOf / carriedID")
	}
}

// Review S9: local deliveries outside the forward path are bounded. Other
// TxRootHashes of a forwarded proposal root: at most guardMaxLocalTxRoots
// distinct ones, a repeat never; copies with a failing optional
// certificate: once per (key, root), stripped (amendment 4); a third root:
// under rule (a)/(b) only.
func TestGossipGuardLocalDeliveryBounds(t *testing.T) {
	k, e, s, val, late := guardFixture(t)
	ctx := context.Background()
	const v = ViewNumber(50)
	handed := func() int {
		n := 0
		for {
			select {
			case <-late:
				n++
			default:
				return n
			}
		}
	}
	h := floodBlock(v)
	p := &Proposal{View: v, BlockHash: h, Proposer: 2, JustifyQC: k.voteQC(v - 1), TxRootHash: floodBlock(1),
		Signature: k.sign(2, e.proposalSigningMessage(v, h))}
	if r := val(ctx, "relay", guardMsg(t, &ConsensusMsg{Type: MsgProposal, Payload: p}, "relay")); r != pubsub.ValidationAccept {
		t.Fatalf("first: %v", r)
	}
	for i := 0; i < 5; i++ {
		q := *p
		q.TxRootHash = floodBlock(ViewNumber(10 + i))
		for rep := 0; rep < 2; rep++ {
			if r := val(ctx, "relay", guardMsg(t, &ConsensusMsg{Type: MsgProposal, Payload: &q}, "relay")); r != pubsub.ValidationIgnore {
				t.Fatalf("other TxRootHash %d: %v, want ignore", i, r)
			}
		}
	}
	if n := handed(); n != guardMaxLocalTxRoots {
		t.Fatalf("%d other-TxRootHash copies handed to the engine, want %d", n, guardMaxLocalTxRoots)
	}

	// Bad optional certificate (amendment 4): delivered stripped once per
	// (key, root), whatever certificate each copy forges and whichever
	// peer sends it.
	s.guard.signerPeer = map[ValidatorIndex]peer.ID{3: "member-3"}
	sig := k.sign(3, e.voteSigningMessage(v, floodBlock(v)))
	bad := func(view ViewNumber) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: floodBlock(v), Voter: 3, Signature: sig,
			HighTC: &TimeoutCertificate{View: view, AggregateSignature: k.sign(floodByz, []byte("x")), Signers: floodQuorumBitmap()}}}
	}
	for i := 0; i < 4; i++ {
		_ = val(ctx, "relay", guardMsg(t, bad(v-1-ViewNumber(i)), "relay"))
	}
	if n := handed(); n != 1 {
		t.Fatalf("%d relayed bad-certificate copies handed over, want 1 (stripped)", n)
	}
	for i := 0; i < 2; i++ {
		_ = val(ctx, "member-3", guardMsg(t, bad(v-1-ViewNumber(i)), "member-3"))
	}
	if n := handed(); n != 0 {
		t.Fatalf("signer's bad-certificate copies handed over %d more times, want 0", n)
	}
	// Third and later roots: each distinct one once, at most
	// guardMaxExtraRootsLocal per key.
	for j := 0; j < 6; j++ {
		h := floodBlock(v + ViewNumber(200+j))
		m := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: h, Voter: 5, Signature: k.sign(5, e.voteSigningMessage(v, h))}}
		_ = val(ctx, "relay", guardMsg(t, m, "relay"))
	}
	if n := handed(); n != guardMaxExtraRootsLocal {
		t.Fatalf("%d extra roots handed over, want %d", n, guardMaxExtraRootsLocal)
	}
	// None of them took a root slot: the genuine vote is still forwarded.
	good := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: floodBlock(v), Voter: 3, Signature: sig}}
	if r := val(ctx, "relay", guardMsg(t, good, "relay")); r != pubsub.ValidationAccept {
		t.Fatalf("genuine vote after bad-certificate copies: %v, want accept", r)
	}
}

// Review S8: guard hand-offs have their own queue. A full stale late queue
// does not stop a local-only copy from reaching the engine, and a full
// guard queue is counted.
func TestGossipGuardOwnHandOffQueue(t *testing.T) {
	k, e, s, _, _ := guardFixture(t)
	ctx := context.Background()
	const v = ViewNumber(50)
	stale := make(chan lateGossip) // unbuffered, nobody reads: always full
	s.guard.local = make(chan lateGossip, 1)
	val := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, stale)
	bad := func(voter int) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: floodBlock(v), Voter: ValidatorIndex(voter),
			Signature: k.sign(voter, e.voteSigningMessage(v, floodBlock(v))),
			HighTC:    &TimeoutCertificate{View: v - 1, AggregateSignature: k.sign(floodByz, []byte("x")), Signers: floodQuorumBitmap()}}}
	}
	_ = val(ctx, "relay", guardMsg(t, bad(1), "relay"))
	select {
	case <-s.guard.local:
	default:
		t.Fatal("local-only copy lost while the stale queue was full")
	}
	_ = val(ctx, "relay", guardMsg(t, bad(2), "relay"))
	_ = val(ctx, "relay", guardMsg(t, bad(3), "relay"))
	if st := s.guard.stats(); st.LateFull != 1 || st.LocalHandoff != 2 {
		t.Fatalf("stats %+v, want 2 hand-offs and 1 counted drop", st)
	}
}

// Review N2, N3: the guard warns when it is on without member index
// entries, or on a chain that is not profile 1, and is silent otherwise.
func TestGossipGuardSetupWarnings(t *testing.T) {
	if w := gossipGuardSetupWarnings(true, 7); len(w) != 0 {
		t.Fatalf("profile 1 with entries: %q", w)
	}
	if w := gossipGuardSetupWarnings(true, 0); len(w) != 1 || !strings.Contains(w[0], "<index>=<peer id>") {
		t.Fatalf("no entries: %q", w)
	}
	if w := gossipGuardSetupWarnings(false, 0); len(w) != 1 || !strings.Contains(w[0], "not profile 1") {
		t.Fatalf("not profile 1: %q", w)
	}
}

// Amendment 2 point A, review N1: with the guard on, the H2-v4 Decide topic
// forwards only a Decide whose CommitQC verifies and is bound to it; a
// failing one is Ignored (a guard check). Without the guard it is Accepted
// as before (the handler verifies). The existing Rejects stay.
func TestDecideTopicValidatorGuard(t *testing.T) {
	setup := newTestSetup(t, 4)
	identity := H2V4ChainIdentity{ChainID: 94, GenesisHash: repeatedHash(0x11)}
	f, err := NewDecideFollower(newFollowerTestEngine(t, setup), &followerChain{missing: map[types.Hash]bool{}}, noopFollowerP2P{}, identity)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	b := repeatedHash(0x01)
	short := followerDecideGossip(t, setup, identity, 2, b, []int{0}) // below quorum
	// A quorum bitmap, but the aggregate signs another block.
	other := followerDecideGossip(t, setup, identity, 2, repeatedHash(0x02), []int{0, 1, 2})
	envOther, err := DecodeH2V4Gossip(other, identity)
	if err != nil {
		t.Fatal(err)
	}
	d := envOther.Message.Payload.(*Decide)
	d.BlockHash, d.CommitQC.BlockHash = b, b
	wrongSig, err := EncodeH2V4Gossip(*envOther)
	if err != nil {
		t.Fatal(err)
	}
	good := followerDecideGossip(t, setup, identity, 2, b, []int{0, 1, 2})

	off := f.decideTopicValidator()
	if r := off(ctx, "p", vtfPubsubMsg(short, false)); r != pubsub.ValidationAccept {
		t.Fatalf("guard off, below quorum: %v, want accept (handler verifies)", r)
	}
	f.guard = true
	on := f.decideTopicValidator()
	for name, data := range map[string][]byte{"below quorum": short, "signs another block": wrongSig} {
		if r := on(ctx, "p", vtfPubsubMsg(data, false)); r != pubsub.ValidationIgnore {
			t.Fatalf("guard on, %s: %v, want ignore", name, r)
		}
	}
	if r := on(ctx, "p", vtfPubsubMsg(good, false)); r != pubsub.ValidationAccept {
		t.Fatalf("guard on, genuine: %v, want accept", r)
	}
	if r := on(ctx, "p", vtfPubsubMsg([]byte{0x01, 0x02}, false)); r != pubsub.ValidationReject {
		t.Fatalf("guard on, garbage: %v, want reject (unchanged)", r)
	}
}

// Amendment 2, review N4: with the guard on, malformed and field-invalid
// messages are still Rejected as without it; every check the guard adds
// (signature, carried certificate, certificate-only binding, far ahead,
// root bound, re-forward bound) answers Ignore, never Reject.
func TestGossipGuardRejectsUnchangedAddsIgnoreOnly(t *testing.T) {
	k, e, s, val, _ := guardFixture(t)
	ctx := context.Background()
	const v = ViewNumber(50)
	rejects := map[string]*pubsub.Message{
		"garbage": vtfPubsubMsg([]byte{0x01, 0x02, 0x03}, false),
		"signer out of range": guardMsg(t, &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: floodBlock(v), Voter: 99,
			Signature: k.sign(1, e.voteSigningMessage(v, floodBlock(v)))}}, "byz"),
		"view 2^64-1": guardMsg(t, &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: ^ViewNumber(0), BlockHash: floodBlock(v), Voter: 1,
			Signature: k.sign(1, e.voteSigningMessage(v, floodBlock(v)))}}, "byz"),
	}
	for name, m := range rejects {
		m.ReceivedFrom = "byz"
		if r := val(ctx, "byz", m); r != pubsub.ValidationReject {
			t.Fatalf("guard on, %s: %v, want reject (unchanged)", name, r)
		}
		guard := s.guard
		s.guard = nil
		off := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, make(chan lateGossip, 4))
		if r := off(ctx, "byz", m); r != pubsub.ValidationReject {
			t.Fatalf("guard off, %s: %v, want reject", name, r)
		}
		s.guard = guard
	}

	b := floodBlock(v)
	badAgg := k.sign(floodByz, []byte("x"))
	ignores := map[string]*ConsensusMsg{
		"bad signature": {Type: MsgVote, Payload: &Vote{View: v, BlockHash: b, Voter: 2, Signature: k.sign(3, e.voteSigningMessage(v, b))}},
		"bad carried certificate": {Type: MsgTimeout, Payload: &TimeoutMessage{View: v, Sender: 2, Signature: k.sign(2, e.timeoutSigningMessage(v)),
			HighQC: QuorumCertificate{View: v - 1, BlockHash: floodBlock(v - 1), AggregateSignature: badAgg, Signers: floodQuorumBitmap()}}},
		"certificate-only, unbound": {Type: MsgDecide, Payload: &Decide{View: v, BlockHash: floodBlock(v - 3), CommitQC: k.commitQC(v)}},
		"certificate-only, bad certificate": {Type: MsgPrepareQC, Payload: &PrepareQCMsg{View: v, BlockHash: b,
			QC: QuorumCertificate{View: v, BlockHash: b, AggregateSignature: badAgg, Signers: floodQuorumBitmap()}}},
		"far ahead": {Type: MsgTimeout, Payload: &TimeoutMessage{View: v + 1000, HighQC: k.voteQC(v - 1), Sender: 2,
			Signature: k.sign(2, e.timeoutSigningMessage(v+1000))}},
	}
	for name, m := range ignores {
		if r := val(ctx, "byz", guardMsg(t, m, "byz")); r != pubsub.ValidationIgnore {
			t.Fatalf("%s: %v, want ignore", name, r)
		}
	}
	// Root bound: a third root of one key.
	for i, want := range []pubsub.ValidationResult{pubsub.ValidationAccept, pubsub.ValidationAccept, pubsub.ValidationIgnore} {
		h := floodBlock(v + ViewNumber(100+i))
		m := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: h, Voter: 4, Signature: k.sign(4, e.voteSigningMessage(v, h))}}
		if r := val(ctx, "relay", guardMsg(t, m, "relay")); r != want {
			t.Fatalf("root %d: %v, want %v", i, r, want)
		}
	}
	// Duplicate of a known root, nothing higher.
	h := floodBlock(v + 100)
	dup := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: h, Voter: 4, Signature: k.sign(4, e.voteSigningMessage(v, h))}}
	if r := val(ctx, "relay2", guardMsg(t, dup, "relay2")); r != pubsub.ValidationIgnore {
		t.Fatalf("duplicate root: %v, want ignore", r)
	}
}

// Third review NB2: with the guard on, a replayed genuine Decide or NewView
// below the committed floor (committed view minus lateVoteWindow) is
// Ignored, not handed to the engine, and creates no key; at or above the
// floor it is forwarded as before.
func TestGossipGuardStaleDecideNewViewReplay(t *testing.T) {
	k, e, s, val, late := guardFixture(t)
	ctx := context.Background()
	const current = ViewNumber(100)
	e.viewHint.Store(uint64(current))
	e.committedHint.Store(uint64(current - 1))
	floor := staleFloor(current - 1)
	if floor != current-1-lateVoteWindow {
		t.Fatalf("floor %d", floor)
	}
	decide := func(v ViewNumber) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: v, BlockHash: floodBlock(v), CommitQC: k.commitQC(v)}}
	}
	newView := func(v ViewNumber) *ConsensusMsg {
		leader := int(v % floodByz)
		return &ConsensusMsg{Type: MsgNewView, Payload: &NewViewMsg{View: v, TimeoutCert: k.tc(v-1, k.voteQC(v-2)),
			Leader: ValidatorIndex(leader), Signature: k.sign(leader, e.newViewSigningMessage(v))}}
	}
	for _, v := range []ViewNumber{10, 50, floor - 1} {
		for _, m := range []*ConsensusMsg{decide(v), newView(v)} {
			if r := val(ctx, "byz", guardMsg(t, m, "byz")); r != pubsub.ValidationIgnore {
				t.Fatalf("replayed %v at view %d (floor %d): %v, want ignore", m.Type, v, floor, r)
			}
			select {
			case <-late:
				t.Fatalf("replayed %v at view %d handed to the engine", m.Type, v)
			default:
			}
		}
	}
	s.guard.mu.Lock()
	n := len(s.guard.forwarded)
	s.guard.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d keys created by replays", n)
	}
	if st := s.guard.stats(); st.Stale != 6 || st.BLSVerified != 0 {
		t.Fatalf("stats %+v, want 6 stale and no verification", st)
	}
	// At the floor and in the current window: forwarded.
	for _, m := range []*ConsensusMsg{decide(floor), decide(current - 1), newView(current)} {
		if r := val(ctx, "relay", guardMsg(t, m, "relay")); r != pubsub.ValidationAccept {
			t.Fatalf("%v at view %d: %v, want accept", m.Type, messageView(*m), r)
		}
	}
}

// Third review NB2 on the H2-v4 Decide topic: with the guard on, a Decide
// below the follower's committed floor is Ignored, verified or not; above
// it, Accepted. Guard off: unchanged (Accepted, the handler decides).
func TestDecideTopicValidatorGuardStaleFloor(t *testing.T) {
	setup := newTestSetup(t, 4)
	identity := H2V4ChainIdentity{ChainID: 94, GenesisHash: repeatedHash(0x11)}
	f, err := NewDecideFollower(newFollowerTestEngine(t, setup), &followerChain{missing: map[types.Hash]bool{}}, noopFollowerP2P{}, identity)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	f.committedView.Store(40)
	old := followerDecideGossip(t, setup, identity, 5, repeatedHash(0x05), []int{0, 1, 2})
	recent := followerDecideGossip(t, setup, identity, 40-lateVoteWindow, repeatedHash(0x06), []int{0, 1, 2})
	if r := f.decideTopicValidator()(ctx, "p", vtfPubsubMsg(old, false)); r != pubsub.ValidationAccept {
		t.Fatalf("guard off, old Decide: %v, want accept (unchanged)", r)
	}
	f.guard = true
	on := f.decideTopicValidator()
	if r := on(ctx, "p", vtfPubsubMsg(old, false)); r != pubsub.ValidationIgnore {
		t.Fatalf("guard on, replayed Decide at view 5 (committed 40): %v, want ignore", r)
	}
	if r := on(ctx, "p", vtfPubsubMsg(recent, false)); r != pubsub.ValidationAccept {
		t.Fatalf("guard on, Decide at the floor: %v, want accept", r)
	}
	// The floor follows the follower's commits.
	chain := &followerChain{missing: map[types.Hash]bool{}}
	g, err := NewDecideFollower(newFollowerTestEngine(t, setup), chain, noopFollowerP2P{}, identity)
	if err != nil {
		t.Fatal(err)
	}
	env, err := DecodeH2V4Gossip(followerDecideGossip(t, setup, identity, 30, repeatedHash(0x07), []int{0, 1, 2}), identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.handleEnvelope(env); err != nil {
		t.Fatal(err)
	}
	if v := g.committedView.Load(); v != 30 {
		t.Fatalf("committed view %d after committing view 30", v)
	}
}

// Coordinator ruling on the third review: only a copy whose BLS check
// passed takes one of the guardMaxExtraRootsLocal extra-root slots. A
// forged (bad signature), undecidable (no profile-1 set) or unverified
// copy never does, so the two slots stay for genuine roots.
func TestGossipGuardExtraRootSlotsVerifiedOnly(t *testing.T) {
	k, e, s, val, late := guardFixture(t)
	ctx := context.Background()
	const v = ViewNumber(50)
	drain := func() int {
		n := 0
		for {
			select {
			case <-late:
				n++
			default:
				return n
			}
		}
	}
	vote := func(j int, signer int) *ConsensusMsg {
		h := floodBlock(v + ViewNumber(300+j))
		return &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: h, Voter: 2, Signature: k.sign(signer, e.voteSigningMessage(v, h))}}
	}
	key := guardKey{typ: MsgVote, view: v, signer: 2}
	for j := 0; j < 2; j++ {
		if r := val(ctx, "relay", guardMsg(t, vote(j, 2), "relay")); r != pubsub.ValidationAccept {
			t.Fatalf("root %d: %v", j, r)
		}
	}
	drain()
	extraSlots := func() int {
		s.guard.mu.Lock()
		defer s.guard.mu.Unlock()
		return len(s.guard.forwarded[key].extraLocal)
	}
	// Forged third roots: dropped, no slot.
	for j := 2; j < 6; j++ {
		_ = val(ctx, "byz", guardMsg(t, vote(j, 3), "byz"))
	}
	// Undecidable: no profile-1 set known.
	set := e.p1SetHint.Load()
	e.p1SetHint.Store(nil)
	for j := 6; j < 9; j++ {
		_ = val(ctx, "byz", guardMsg(t, vote(j, 2), "byz"))
	}
	e.p1SetHint.Store(set)
	// Unverified, straight to the slot decision.
	_ = s.guard.extraRootOrDrop(key, "unverified-root", "", guardCarried{}, false, false)
	if n := extraSlots(); n != 0 {
		t.Fatalf("%d extra-root slots taken by forged, undecidable or unverified copies", n)
	}
	drain()
	// Genuine third and fourth roots take the two slots; a fifth does not.
	for j := 10; j < 13; j++ {
		_ = val(ctx, "relay", guardMsg(t, vote(j, 2), "relay"))
	}
	if n := extraSlots(); n != guardMaxExtraRootsLocal {
		t.Fatalf("%d extra-root slots after genuine roots, want %d", n, guardMaxExtraRootsLocal)
	}
	if n := drain(); n != guardMaxExtraRootsLocal {
		t.Fatalf("%d genuine extra roots handed over, want %d", n, guardMaxExtraRootsLocal)
	}
}

// Nit N-d: an extra root delivered from a relay is recorded under rule (a),
// so the same copy from the signer's own peer is not delivered again.
func TestGossipGuardExtraRootRecordsSignerCopy(t *testing.T) {
	k, e, s, val, late := guardFixture(t)
	ctx := context.Background()
	const v = ViewNumber(50)
	s.guard.signerPeer = map[ValidatorIndex]peer.ID{2: "member-2"}
	vote := func(j int) *ConsensusMsg {
		h := floodBlock(v + ViewNumber(400+j))
		return &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: h, Voter: 2, Signature: k.sign(2, e.voteSigningMessage(v, h))}}
	}
	for j := 0; j < 2; j++ {
		_ = val(ctx, "relay", guardMsg(t, vote(j), "relay"))
	}
	for len(late) > 0 {
		<-late
	}
	third := vote(2)
	_ = val(ctx, "relay", guardMsg(t, third, "relay"))
	_ = val(ctx, "member-2", guardMsg(t, third, "member-2"))
	if n := len(late); n != 1 {
		t.Fatalf("the extra root handed over %d times (relay, then the signer's peer), want 1", n)
	}
}

// Coordinator ruling F2: commits stall at view 100 while views advance by
// TC to 130. NewViews of the stall views below current - lateVoteWindow - 1
// (replays) are not forwarded and keep no key, though they still reach
// the engine (a forwarding floor only); NewViews near the current view are
// forwarded. A node lagging at view 110 still forwards the stall views it
// has not passed and takes the leaders' later NewViews to catch up.
func TestGossipGuardNewViewFloorDuringCommitStall(t *testing.T) {
	k, e, s, val, late := guardFixture(t)
	ctx := context.Background()
	const committed, current = ViewNumber(100), ViewNumber(130)
	newView := func(v ViewNumber) *ConsensusMsg {
		leader := int(e.LeaderForView(v, e.p1SetHint.Load()))
		return &ConsensusMsg{Type: MsgNewView, Payload: &NewViewMsg{View: v, TimeoutCert: k.tc(v-1, k.voteQC(committed)),
			Leader: ValidatorIndex(leader), Signature: k.sign(leader, e.newViewSigningMessage(v))}}
	}
	drain := func() int {
		n := 0
		for {
			select {
			case g := <-late:
				if !g.verified {
					t.Fatalf("stall NewView %d handed off unverified", messageView(*g.msg))
				}
				n++
			default:
				return n
			}
		}
	}
	e.committedHint.Store(uint64(committed))
	e.viewHint.Store(uint64(current))
	floor := current - lateVoteWindow - 1
	for v := committed - lateVoteWindow; v < floor; v++ {
		if r := val(ctx, "byz", guardMsg(t, newView(v), "byz")); r != pubsub.ValidationIgnore {
			t.Fatalf("replayed stall NewView %d (floor %d): %v, want ignore", v, floor, r)
		}
	}
	if n, want := drain(), int(floor-(committed-lateVoteWindow)); n != want {
		t.Fatalf("%d stall NewViews handed to the engine, want %d (local delivery unchanged)", n, want)
	}
	s.guard.mu.Lock()
	keys := len(s.guard.forwarded)
	s.guard.mu.Unlock()
	if keys != 0 {
		t.Fatalf("%d keys kept for replayed stall NewViews", keys)
	}
	if st := s.guard.stats(); st.StaleNewView != uint64(floor-(committed-lateVoteWindow)) ||
		st.BLSVerified != uint64(floor-(committed-lateVoteWindow)) {
		t.Fatalf("stats %+v", st)
	}
	// Fifth and sixth review S1: in the stall window, a forged-signature
	// NewView, a genuine one re-wrapped around a forged HighQC, and one
	// signed by a member that does not lead its view are all dropped
	// before the engine (whose checks would run under e.mu).
	sv := floor - 2
	leader := int(e.LeaderForView(sv, e.p1SetHint.Load()))
	other := (leader + 1) % floodByz
	forged := newView(sv)
	forged.Payload.(*NewViewMsg).Signature = k.sign(other, e.newViewSigningMessage(sv))
	rewrapped := newView(sv)
	badHigh := k.voteQC(committed)
	badHigh.AggregateSignature = k.sign(0, []byte("not a quorum"))
	rewrapped.Payload.(*NewViewMsg).TimeoutCert.HighQC = badHigh
	nonLeader := newView(sv)
	nonLeader.Payload.(*NewViewMsg).Leader = ValidatorIndex(other)
	nonLeader.Payload.(*NewViewMsg).Signature = k.sign(other, e.newViewSigningMessage(sv))
	// Seventh review S1: a genuine NewView re-wrapped around a view-0 TC
	// (treated as absent by verifyCarriedCerts) carrying a forged HighQC;
	// and one whose real TC is for another view.
	tc0 := newView(sv)
	tc0.Payload.(*NewViewMsg).TimeoutCert = TimeoutCertificate{View: 0, HighQC: badHigh}
	wrongTC := newView(sv)
	wrongTC.Payload.(*NewViewMsg).TimeoutCert = k.tc(sv-2, k.voteQC(committed))
	for name, m := range map[string]*ConsensusMsg{"forged signature": forged, "forged HighQC": rewrapped, "non-leader": nonLeader,
		"view-0 TC, forged HighQC": tc0, "TC for another view": wrongTC} {
		if r := val(ctx, "byz", guardMsg(t, m, "byz")); r != pubsub.ValidationIgnore {
			t.Fatalf("%s stall NewView: %v, want ignore", name, r)
		}
		if n := drain(); n != 0 {
			t.Fatalf("%s stall NewView handed to the engine (%d)", name, n)
		}
	}
	if r := val(ctx, "relay", guardMsg(t, newView(sv), "relay")); r != pubsub.ValidationIgnore {
		t.Fatalf("genuine stall NewView: %v, want ignore", r)
	}
	if n := drain(); n != 1 {
		t.Fatalf("genuine stall NewView: %d handed to the engine, want 1 (verified)", n)
	}
	for _, v := range []ViewNumber{floor, current - 1, current} {
		if r := val(ctx, "relay", guardMsg(t, newView(v), "relay")); r != pubsub.ValidationAccept {
			t.Fatalf("NewView %d at the floor or above: %v, want accept", v, r)
		}
	}

	// A lagging node (same commit stall, view 110).
	k2, e2, s2, val2, late2 := guardFixture(t)
	e2.committedHint.Store(uint64(committed))
	e2.viewHint.Store(110)
	for _, v := range []ViewNumber{105, 110, 111} {
		m := &ConsensusMsg{Type: MsgNewView, Payload: &NewViewMsg{View: v, TimeoutCert: k2.tc(v-1, k2.voteQC(committed)),
			Leader: e2.LeaderForView(v, e2.p1SetHint.Load()), Signature: k2.sign(int(e2.LeaderForView(v, e2.p1SetHint.Load())), e2.newViewSigningMessage(v))}}
		if r := val2(ctx, "relay", guardMsg(t, m, "relay")); r != pubsub.ValidationAccept {
			t.Fatalf("lagging node, NewView %d: %v, want accept", v, r)
		}
	}
	// The leaders' later NewViews (far ahead of it) reach its engine, so it
	// view-jumps.
	far := ViewNumber(129)
	m := &ConsensusMsg{Type: MsgNewView, Payload: &NewViewMsg{View: far, TimeoutCert: k2.tc(far-1, k2.voteQC(committed)),
		Leader: e2.LeaderForView(far, e2.p1SetHint.Load()), Signature: k2.sign(int(e2.LeaderForView(far, e2.p1SetHint.Load())), e2.newViewSigningMessage(far))}}
	_ = val2(ctx, "relay", guardMsg(t, m, "relay"))
	select {
	case g := <-late2:
		if messageView(*g.msg) != far {
			t.Fatalf("lagging node got view %d", messageView(*g.msg))
		}
	default:
		t.Fatal("lagging node: the leaders' later NewView did not reach its engine")
	}
	_ = s2
}

// Fourth review N1: an adopted Decide whose view entry cannot be journalled
// rolls the round state back, committed QC included; the guard's committed
// hint follows it back instead of staying one adoption jump above.
func TestCommittedHintFollowsAdoptionUnwind(t *testing.T) {
	setup := newTestSetup(t, 4)
	const v ViewNumber = 6
	e, out := am33bEngine(t, setup, 0, v, true)
	j := &v131OrderJournal{out: out, fail: true, newViewAt: map[ViewNumber]bool{}}
	e.SetVoteJournal(j)
	e.mu.Lock()
	before := e.roundState.LastCommittedQC().View
	qc := QuorumCertificate{View: v + 3, BlockHash: repeatedHash(0x33)}
	_, err := e.enterAdopted(&qc, v+4, adoptSrc{name: "test-decide", decide: true})
	after := e.roundState.LastCommittedQC().View
	e.mu.Unlock()
	if err == nil {
		t.Fatal("entry journalled despite the failing journal")
	}
	if after != before {
		t.Fatalf("committed QC %d after the unwind, want %d", after, before)
	}
	if h := ViewNumber(e.committedHint.Load()); h != after {
		t.Fatalf("committed hint %d, round state %d", h, after)
	}
}

// Sixth review N-a: both forms of the ssz_snappy encoder enable the lane.
func TestIsSnappySSZEncoding(t *testing.T) {
	if !isSnappySSZEncoding(encoder.SszNetworkEncoder{}) || !isSnappySSZEncoding(&encoder.SszNetworkEncoder{}) {
		t.Fatal("ssz_snappy encoder not recognised")
	}
	if isSnappySSZEncoding(nil) {
		t.Fatal("nil encoding recognised")
	}
}

// Seventh review S1 audit: a view-0 certificate counts as absent and is not
// verified, so it must be the empty one. A genuine vote re-wrapped with a
// view-0 HighTC around a forged HighQC, or a genuine timeout with a
// non-genesis view-0 HighQC, is not forwarded (bad-certificate path);
// the honest empty forms still are.
func TestGossipGuardViewZeroCertMustBeEmpty(t *testing.T) {
	k, e, _, val, _ := guardFixture(t)
	ctx := context.Background()
	const v = ViewNumber(50)
	e.viewHint.Store(uint64(v))
	forgedHigh := k.voteQC(v - 1)
	forgedHigh.AggregateSignature = k.sign(0, []byte("not a quorum"))
	vote := func(i int, tc *TimeoutCertificate) *pubsub.Message {
		return guardMsg(t, &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: floodBlock(v), Voter: ValidatorIndex(i),
			Signature: k.sign(i, e.voteSigningMessage(v, floodBlock(v))), HighTC: tc}}, "relay")
	}
	if r := val(ctx, "relay", vote(1, &TimeoutCertificate{View: 0, HighQC: forgedHigh})); r == pubsub.ValidationAccept {
		t.Fatal("vote with a view-0 HighTC around a forged HighQC forwarded")
	}
	if r := val(ctx, "relay", vote(2, nil)); r != pubsub.ValidationAccept {
		t.Fatalf("honest vote without HighTC: %v, want accept", r)
	}
	if r := val(ctx, "relay", vote(3, &TimeoutCertificate{View: 0, HighQC: GenesisQC()})); r != pubsub.ValidationAccept {
		t.Fatalf("vote with the empty view-0 HighTC: %v, want accept", r)
	}
	timeout := func(i int, high QuorumCertificate) *pubsub.Message {
		return guardMsg(t, &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: v, HighQC: high, Sender: ValidatorIndex(i),
			Signature: k.sign(i, e.timeoutSigningMessage(v))}}, "relay")
	}
	bad0 := GenesisQC()
	bad0.BlockHash = floodBlock(v - 1)
	if r := val(ctx, "relay", timeout(4, bad0)); r == pubsub.ValidationAccept {
		t.Fatal("timeout with a non-genesis view-0 HighQC forwarded")
	}
	if r := val(ctx, "relay", timeout(5, GenesisQC())); r != pubsub.ValidationAccept {
		t.Fatalf("timeout with the genesis HighQC: %v, want accept", r)
	}
}

// Eighth-round ruling: every copy handed to the engine off the forwarding
// path has its carried certificates verified first (view-0 ones must be
// empty). For each hand-off kind (stale and far-ahead votes and commit
// votes; far-ahead Proposal, Timeout and NewView inside the future
// window) a copy with a forged carried certificate is not handed off, and
// the same copy with a genuine certificate is.
func TestGossipGuardOffPathCarriedCerts(t *testing.T) {
	k, e, _, val, late := guardFixture(t)
	ctx := context.Background()
	const current = ViewNumber(50)
	e.viewHint.Store(uint64(current))
	var lastHanded *ConsensusMsg
	drain := func() int {
		n := 0
		for {
			select {
			case g := <-late:
				lastHanded = g.msg
				n++
			default:
				return n
			}
		}
	}
	forgedQC := func(v ViewNumber) QuorumCertificate {
		q := k.voteQC(v)
		q.AggregateSignature = k.sign(0, []byte("not a quorum"))
		return q
	}
	forgedTC := func(v ViewNumber) *TimeoutCertificate {
		tc := k.tc(v, k.voteQC(v-1))
		tc.HighQC = forgedQC(v - 1)
		return &tc
	}
	goodTC := func(v ViewNumber) *TimeoutCertificate {
		tc := k.tc(v, k.voteQC(v-1))
		return &tc
	}
	view0TC := func(v ViewNumber) *TimeoutCertificate {
		return &TimeoutCertificate{View: 0, HighQC: forgedQC(v - 1)}
	}
	stale, far := current-3, current+guardForwardAhead+5
	signer := 0
	vote := func(v ViewNumber, tc *TimeoutCertificate) *ConsensusMsg {
		signer++
		i := signer % floodByz
		return &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: floodBlock(v), Voter: ValidatorIndex(i),
			Signature: k.sign(i, e.voteSigningMessage(v, floodBlock(v))), HighTC: tc}}
	}
	commitVote := func(v ViewNumber, tc *TimeoutCertificate) *ConsensusMsg {
		signer++
		i := signer % floodByz
		return &ConsensusMsg{Type: MsgCommitVote, Payload: &CommitVote{View: v, BlockHash: floodBlock(v), Voter: ValidatorIndex(i),
			Signature: k.sign(i, e.commitSigningMessage(v, floodBlock(v))), HighTC: tc}}
	}
	proposal := func(justify QuorumCertificate) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgProposal, Payload: &Proposal{View: far, BlockHash: floodBlock(far), JustifyQC: justify,
			Proposer: e.LeaderForView(far, e.p1SetHint.Load()), Signature: k.sign(0, []byte("unchecked far ahead")), TxRootHash: floodBlock(1)}}
	}
	timeout := func(high QuorumCertificate) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: far, HighQC: high, Sender: 2,
			Signature: k.sign(2, e.timeoutSigningMessage(far))}}
	}
	timeoutTC := func(i int, tc *TimeoutCertificate) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: far, HighQC: k.voteQC(far - 3), Sender: ValidatorIndex(i),
			Signature: k.sign(i, e.timeoutSigningMessage(far)), HighTC: tc}}
	}
	newView := func(tc TimeoutCertificate) *ConsensusMsg {
		l := e.LeaderForView(far, e.p1SetHint.Load())
		return &ConsensusMsg{Type: MsgNewView, Payload: &NewViewMsg{View: far, TimeoutCert: tc, Leader: l,
			Signature: k.sign(int(l), e.newViewSigningMessage(far))}}
	}
	// stripped: the forged certificate is the optional HighTC (amendment
	// 4): the copy is handed off once, without it. Otherwise the forged
	// certificate defines validity and the copy is not handed off.
	cases := []struct {
		name         string
		forged, good *ConsensusMsg
		stripped     bool
	}{
		{"stale vote", vote(stale, forgedTC(stale-1)), vote(stale, goodTC(stale-1)), true},
		{"stale vote, view-0 HighTC", vote(stale, view0TC(stale)), vote(stale, nil), true},
		{"stale commit vote", commitVote(stale, forgedTC(stale-1)), commitVote(stale, goodTC(stale-1)), true},
		{"far-ahead vote", vote(far, forgedTC(far-1)), vote(far, goodTC(far-1)), true},
		{"far-ahead commit vote", commitVote(far, forgedTC(far-1)), commitVote(far, goodTC(far-1)), true},
		{"far-ahead timeout, HighTC", timeoutTC(4, forgedTC(far-1)), timeoutTC(5, goodTC(far-1)), true},
		{"far-ahead proposal", proposal(forgedQC(far - 1)), proposal(k.voteQC(far - 1)), false},
		{"far-ahead timeout, HighQC", timeout(forgedQC(far - 2)), timeout(k.voteQC(far - 2)), false},
		{"far-ahead new view", newView(*forgedTC(far - 1)), newView(*goodTC(far - 1)), false},
	}
	for _, c := range cases {
		if r := val(ctx, "relay", guardMsg(t, c.forged, "relay")); r == pubsub.ValidationAccept {
			t.Fatalf("%s with a forged certificate: forwarded", c.name)
		}
		n := drain()
		switch {
		case c.stripped && n != 1:
			t.Fatalf("%s with a forged HighTC: %d hand-offs, want 1 (stripped)", c.name, n)
		case c.stripped && *optionalCertSlot(lastHanded) != nil:
			t.Fatalf("%s handed off with its forged HighTC", c.name)
		case !c.stripped && n != 0:
			t.Fatalf("%s with a forged certificate handed to the engine", c.name)
		}
		_ = val(ctx, "relay", guardMsg(t, c.good, "relay"))
		if n := drain(); n != 1 {
			t.Fatalf("%s with a genuine certificate: %d hand-offs, want 1", c.name, n)
		}
	}
}

// Amendment 4: a genuine late vote whose optional HighTC is forged is
// handed off once, stripped; the same vote with another forged HighTC from
// the signer's own peer is not handed off again. A Timeout whose HighQC
// (validity-defining) fails is dropped, neither forwarded nor handed off.
func TestGossipGuardStripOptionalCert(t *testing.T) {
	k, e, s, val, late := guardFixture(t)
	ctx := context.Background()
	const current = ViewNumber(50)
	e.viewHint.Store(uint64(current))
	s.guard.signerPeer = map[ValidatorIndex]peer.ID{3: "member-3", 4: "member-4"}
	handed := func() []*ConsensusMsg {
		var out []*ConsensusMsg
		for {
			select {
			case g := <-late:
				out = append(out, g.msg)
			default:
				return out
			}
		}
	}
	forgedTC := func(v, salt ViewNumber) *TimeoutCertificate {
		return &TimeoutCertificate{View: v, AggregateSignature: k.sign(floodByz, []byte{byte(salt)}), Signers: floodQuorumBitmap(),
			HighQC: k.voteQC(v - 1)}
	}
	lateView := current - 2
	vote := func(tc *TimeoutCertificate) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: lateView, BlockHash: floodBlock(lateView), Voter: 3,
			Signature: k.sign(3, e.voteSigningMessage(lateView, floodBlock(lateView))), HighTC: tc}}
	}
	if r := val(ctx, "relay", guardMsg(t, vote(forgedTC(lateView-1, 1)), "relay")); r != pubsub.ValidationIgnore {
		t.Fatalf("late vote with a forged HighTC: %v, want ignore", r)
	}
	got := handed()
	if len(got) != 1 || got[0].Payload.(*Vote).HighTC != nil {
		t.Fatalf("late vote with a forged HighTC: %d hand-offs, want 1 stripped", len(got))
	}
	if r := val(ctx, "member-3", guardMsg(t, vote(forgedTC(lateView-1, 2)), "member-3")); r != pubsub.ValidationIgnore {
		t.Fatalf("signer's re-wrap: %v, want ignore", r)
	}
	if n := len(handed()); n != 0 {
		t.Fatalf("signer's re-wrapped late vote handed off again (%d)", n)
	}
	if st := s.guard.stats(); st.Stripped != 1 {
		t.Fatalf("stats %+v, want one stripped copy", st)
	}

	// Main path: a current-view Timeout from its signer's peer whose HighQC
	// fails is dropped; the same Timeout with a forged HighTC only is
	// delivered stripped, not forwarded.
	high := k.voteQC(current - 1)
	high.AggregateSignature = k.sign(0, []byte("not a quorum"))
	tm := func(hq QuorumCertificate, tc *TimeoutCertificate) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: current, HighQC: hq, Sender: 4,
			Signature: k.sign(4, e.timeoutSigningMessage(current)), HighTC: tc}}
	}
	if r := val(ctx, "member-4", guardMsg(t, tm(high, nil), "member-4")); r != pubsub.ValidationIgnore {
		t.Fatalf("timeout with a failing HighQC: %v, want ignore", r)
	}
	if n := len(handed()); n != 0 {
		t.Fatalf("timeout with a failing HighQC handed off (%d)", n)
	}
	if r := val(ctx, "member-4", guardMsg(t, tm(k.voteQC(current-1), forgedTC(current-1, 3)), "member-4")); r != pubsub.ValidationIgnore {
		t.Fatalf("timeout with a forged HighTC: %v, want ignore", r)
	}
	if got := handed(); len(got) != 1 || got[0].Payload.(*TimeoutMessage).HighTC != nil {
		t.Fatalf("timeout with a forged HighTC: %d hand-offs, want 1 stripped", len(got))
	}
	// The genuine Timeout is still forwarded afterwards: the dropped copies
	// took no slot.
	if r := val(ctx, "relay", guardMsg(t, tm(k.voteQC(current-1), nil), "relay")); r != pubsub.ValidationAccept {
		t.Fatalf("genuine timeout: %v, want accept", r)
	}
}
