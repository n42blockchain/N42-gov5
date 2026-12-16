// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Validate-then-forward for the profile-1 consensus gossip topics (AM36).
//
// go-libp2p-pubsub forwards a message only after every validator registered
// for its topic accepts it. Without a validator a member relays whatever it
// receives before decoding it. The validators here run the decode-level part
// of the handler before the forward:
//
//   - the message decodes as its topic's type with every field in range
//     (AM34 item 3's view bound included); otherwise Reject;
//   - a well-formed message for a view this node has already left is Ignored
//     (not forwarded, no penalty). Ignore also withholds local delivery, so a
//     stale message still inside the late-message window (AM34 item 6) is
//     handed to the engine's ordinary entry point here first, exactly as the
//     handler would have done;
//   - everything else is Accepted and the decoded message rides along in
//     pubsub's ValidatorData, so the handler does not decode it again.
//
// BLS is NOT verified before forwarding (AM36 item 2 makes it optional): the
// handler keeps its verification, batch paths included. The validators take
// no engine lock.

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/crypto/bls/blst"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/log"
)

// pubsubValidatorRegistrar is the optional P2P surface that registers topic
// validators: p2p.Service and the node's hotstuff adapter provide it; test
// doubles usually do not, and then no validator is registered.
type pubsubValidatorRegistrar interface {
	PubSub() *pubsub.PubSub
}

// registerTopicValidator registers val for topic when p exposes the pubsub
// router. It returns the matching unregister function, or nil when nothing
// was registered.
func registerTopicValidator(p any, topic string, val pubsub.ValidatorEx, opts ...pubsub.ValidatorOpt) (func(), error) {
	r, ok := p.(pubsubValidatorRegistrar)
	if !ok {
		return nil, nil
	}
	ps := r.PubSub()
	if ps == nil {
		return nil, nil
	}
	if err := ps.RegisterTopicValidator(topic, val, opts...); err != nil {
		return nil, err
	}
	return func() { _ = ps.UnregisterTopicValidator(topic) }, nil
}

// errConsensusField is the cause of every field-range refusal.
var errConsensusField = errors.New("consensus message field out of range")

// checkConsensusMsgFields checks the fields of a decoded consensus message
// that are judged without any consensus state: the AM34 view bound on the
// message and on every certificate it carries, and, on profile 1 (p1 is the
// genesis set; nil elsewhere), the signer index and signature length of an
// individually signed message and the bitmap width of a certificate the
// sender must itself have verified.
//
// A piggybacked SyncInfo TC (HighTC) is only checked for the view bound.
// This binary verifies a TC before recording it as its highest TC
// (processEmbeddedTC) and so only re-sends TCs it verified, but the pin
// binary still records a higher non-advancing TC without verifying it and
// re-sends it, so while pin peers remain its width says nothing about the
// sender; the receiver verifies it before any use.
func checkConsensusMsgFields(msg *ConsensusMsg, p1 *ValidatorSet) error {
	return checkConsensusMsgFieldsWith(msg, p1, true)
}

// checkConsensusMsgStateless is checkConsensusMsgFields without the
// committee-dependent checks (signer index, certificate bitmap width): the
// AM42 receiver judges those only for a Timeout, against the committee of
// its view, after looking that committee up.
func checkConsensusMsgStateless(msg *ConsensusMsg, p1 *ValidatorSet) error {
	return checkConsensusMsgFieldsWith(msg, p1, false)
}

func checkConsensusMsgFieldsWith(msg *ConsensusMsg, p1 *ValidatorSet, committee bool) error {
	if msg == nil || msg.Payload == nil {
		return fmt.Errorf("%w: empty message", errConsensusField)
	}
	view := messageView(*msg)
	if !certViewValid(view) {
		return fmt.Errorf("%w: view 2^64-1", errConsensusField)
	}
	switch p := msg.Payload.(type) {
	case *Proposal:
		if err := checkSigner(p1, p.Proposer, p.Signature, committee); err != nil {
			return err
		}
		if err := checkCert(p1, p.JustifyQC.View, len(p.JustifyQC.Signers), committee); err != nil {
			return err
		}
		if p.PrepareQC != nil {
			return checkCert(p1, p.PrepareQC.View, len(p.PrepareQC.Signers), committee)
		}
	case *Vote:
		if err := checkSigner(p1, p.Voter, p.Signature, committee); err != nil {
			return err
		}
		return checkSyncInfoTC(p.HighTC)
	case *CommitVote:
		if err := checkSigner(p1, p.Voter, p.Signature, committee); err != nil {
			return err
		}
		return checkSyncInfoTC(p.HighTC)
	case *PrepareQCMsg:
		return checkCert(p1, p.QC.View, len(p.QC.Signers), committee)
	case *TimeoutMessage:
		if err := checkSigner(p1, p.Sender, p.Signature, committee); err != nil {
			return err
		}
		if err := checkCert(p1, p.HighQC.View, len(p.HighQC.Signers), false); err != nil {
			return err
		}
		return checkSyncInfoTC(p.HighTC)
	case *NewViewMsg:
		if err := checkSigner(p1, p.Leader, p.Signature, committee); err != nil {
			return err
		}
		if err := checkCert(p1, p.TimeoutCert.View, len(p.TimeoutCert.Signers), committee); err != nil {
			return err
		}
		return checkCert(p1, p.TimeoutCert.HighQC.View, len(p.TimeoutCert.HighQC.Signers), false)
	case *Decide:
		return checkCert(p1, p.CommitQC.View, len(p.CommitQC.Signers), committee)
	default:
		return fmt.Errorf("%w: unknown payload %T", errConsensusField, msg.Payload)
	}
	return nil
}

// checkSigner checks, on profile 1, that an individually signed message
// names a member of the genesis set (when withIndex) and carries a
// compressed BLS signature.
func checkSigner(p1 *ValidatorSet, index ValidatorIndex, sig []byte, withIndex bool) error {
	if p1 == nil {
		return nil
	}
	if withIndex {
		if err := checkSignerIndex(p1, index); err != nil {
			return err
		}
	}
	if len(sig) != blst.BLSSignatureLength {
		return fmt.Errorf("%w: signature of %d bytes", errConsensusField, len(sig))
	}
	return nil
}

// checkSignerIndex checks that index names a member of set (nil: no check).
func checkSignerIndex(set *ValidatorSet, index ValidatorIndex) error {
	if set == nil {
		return nil
	}
	if uint64(index) >= uint64(set.Len()) {
		return fmt.Errorf("%w: signer %d, set %d", errConsensusField, index, set.Len())
	}
	return nil
}

// checkConsensusMsgSignerIndex is the signer-index part of
// checkConsensusMsgFields for an individually signed message, against set
// (nil: no check). Certificate-only messages have no signer.
func checkConsensusMsgSignerIndex(msg *ConsensusMsg, set *ValidatorSet) error {
	if msg == nil {
		return nil
	}
	switch p := msg.Payload.(type) {
	case *Proposal:
		return checkSignerIndex(set, p.Proposer)
	case *Vote:
		return checkSignerIndex(set, p.Voter)
	case *CommitVote:
		return checkSignerIndex(set, p.Voter)
	case *TimeoutMessage:
		return checkSignerIndex(set, p.Sender)
	case *NewViewMsg:
		return checkSignerIndex(set, p.Leader)
	}
	return nil
}

// checkCert checks a carried certificate's view bound and, on profile 1 when
// width is set, that a non-genesis certificate's bitmap is the genesis set's
// width (the profile-1 engine refuses any other: profile1CertError).
func checkCert(p1 *ValidatorSet, view ViewNumber, signers int, width bool) error {
	if !certViewValid(view) {
		return fmt.Errorf("%w: certificate for view 2^64-1", errConsensusField)
	}
	if p1 == nil || !width || view == 0 {
		return nil
	}
	if signers != int(p1.Len()) {
		return fmt.Errorf("%w: certificate bitmap %d, set %d", errConsensusField, signers, p1.Len())
	}
	return nil
}

// checkSyncInfoTC checks a piggybacked TC: view bound only (see
// checkConsensusMsgFields). processEmbeddedTC drops a 2^64-1 TC before it
// records anything, so an honest node never re-sends one.
func checkSyncInfoTC(tc *TimeoutCertificate) error {
	if tc == nil {
		return nil
	}
	if !certViewValid(tc.View) {
		return fmt.Errorf("%w: piggybacked TC for view 2^64-1", errConsensusField)
	}
	return nil
}

// checkProposalJustifyView is AM36 item 5 for a Proposal: its justify QC
// is for an earlier view than the proposal. Stateless and the same on every
// chain, so any receiver can run it before acting on the proposal (the
// consensus topic validator and the engine do).
func checkProposalJustifyView(p *Proposal) error {
	if p != nil && p.JustifyQC.View >= p.View {
		return fmt.Errorf("%w: justify QC view %d not below proposal view %d", errConsensusField, p.JustifyQC.View, p.View)
	}
	return nil
}

// checkConsensusMsgJustify runs checkProposalJustifyView on a Proposal; nil
// for any other message.
func checkConsensusMsgJustify(msg *ConsensusMsg) error {
	if msg == nil {
		return nil
	}
	if p, ok := msg.Payload.(*Proposal); ok {
		return checkProposalJustifyView(p)
	}
	return nil
}

// gossipAge classifies a well-formed message against this node's view.
type gossipAge uint8

const (
	gossipCurrent gossipAge = iota // current, future, or not judged by view
	gossipLate                     // stale, inside the late-message window
	gossipTooLate                  // stale, beyond the window
)

// classifyGossipAge mirrors processMessage's stale rule: a message for a
// view below the current one is stale, except Decide and NewView, which the
// engine handles at any view. current is the lock-free view hint (zero =
// unknown, judged current). The hint never leads the real view, so a stale
// verdict is final; a message the hint still calls current may turn stale
// before the handler runs, and the engine handles that as before.
func classifyGossipAge(msg *ConsensusMsg, current ViewNumber) gossipAge {
	if msg.Type == MsgDecide || msg.Type == MsgNewView || current == 0 {
		return gossipCurrent
	}
	view := messageView(*msg)
	if view == 0 || view >= current {
		return gossipCurrent
	}
	if current-view <= lateVoteWindow {
		return gossipLate
	}
	return gossipTooLate
}

// decodedGossip is what the consensus topic validator leaves in
// pubsub.Message.ValidatorData for the subscription handler.
type decodedGossip struct {
	msg *ConsensusMsg
	// deliveredByRPC: the AM42 transport already handed this Timeout to
	// the engine. The copy is accepted (so gossip forwards it) but not
	// handed to the engine again.
	deliveredByRPC bool
}

// lateGossip is a stale consensus message handed from the validator to the
// late-message loop.
type lateGossip struct {
	msg  *ConsensusMsg
	from peer.ID
	rxAt time.Time
}

// lateGossipQueue bounds the validator -> late-loop hand-off. A full queue
// drops the message (it was never going to be forwarded either); the loop
// only ever sees views the node has already left.
const lateGossipQueue = 4096

// decodeConsensusWire decodes one consensus gossip payload: snappy (with the
// profile-1 size cap), then the SSZ envelope and its typed payload.
func (s *Service) decodeConsensusWire(enc encoder.NetworkEncoding, data []byte) (*ConsensusMsg, string, error) {
	raw := &rawSSZMarshaler{}
	if err := s.decodeConsensusGossip(enc, data, raw); err != nil {
		return nil, "gossip", err
	}
	msg, err := DecodeConsensusMsg(raw.data)
	if err != nil {
		return nil, "consensus", err
	}
	return msg, "", nil
}

// consensusTopicValidator returns the consensus topic's pubsub validator.
// late receives the stale messages still inside the late-message window,
// and the messages judged after their verdict (deferred, re-wrapped).
//
// Every verdict comes from the message's content; none from who relayed it
// or how busy the node is (gossip_verify.go):
//   - Reject: does not decode (snappy, size cap, SSZ, unknown type), or a
//     field is out of range (checkConsensusMsgFields), or a Proposal's
//     justify QC is not below its view (checkConsensusMsgJustify);
//   - Ignore: no engine or no validator set yet (nothing to judge with); a
//     stale message (classifyGossipAge), after a late one is queued for the
//     engine; a signature or certificate that does not verify
//     (verifyGossipMsg); a verified copy of content already forwarded under
//     another id (forward_once.go), handed to the engine when it carries a
//     higher certificate;
//   - Ignore, judged later: the verify pool keeps the message for a late
//     check (its delivering peer at its cap, or the pool full) and hands it
//     to the engine if it verifies;
//   - Accept: everything that verifies, whoever relayed it, including
//     future views (the engine buffers or view-jumps on them). A message
//     this node published itself is accepted once it decodes, unverified
//     and outside every budget: it is judged against the view it names,
//     not against the view this node has moved to since. An ordinary
//     publish does not set m.Local (pubsub v0.18), so own messages are
//     recognised by ReceivedFrom == this node's peer ID. Without that a
//     Timeout that completed a TC locally -- moving the view before the
//     async publish ran -- was dropped here as stale and never left the
//     node.
//
// Every Reject and every failed verification is counted against the
// delivering peer (noteGossipFailure).
func (s *Service) consensusTopicValidator(enc encoder.NetworkEncoding, late chan<- lateGossip) pubsub.ValidatorEx {
	var self peer.ID
	if p, ok := s.p2p.(interface{ PeerID() peer.ID }); ok {
		self = p.PeerID()
	}
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	s.gossipVerify = newGossipVerifier(ctx, gossipVerifyWorkers)
	s.gossipVerify.isMember = func(pid peer.ID) bool {
		return s.memberGate.enabled() && s.memberGate.isMember(pid)
	}
	s.gossipVerify.cutOff = func(pid peer.ID) bool {
		return s.memberGate.cutNonMember(pid, time.Now(), "verify backlog at its cap")
	}
	s.gossipForward = newForwardOnce()
	deliver := func(g lateGossip) {
		select {
		case late <- g:
		case <-ctx.Done():
		}
	}
	s.consensusDeferThrottled = func(from peer.ID, data []byte) {
		if from == self {
			return // own publish: the engine has it
		}
		s.deferConsensusGossip(enc, from, data, deliver)
	}
	return func(vctx context.Context, from peer.ID, m *pubsub.Message) pubsub.ValidationResult {
		var rxAt time.Time
		if contentionDiagEnabled {
			rxAt = time.Now()
		}
		own := m.Local || (self != "" && m.ReceivedFrom == self)
		s.probeDecode("gossip")
		msg, stage, err := s.decodeConsensusWire(enc, m.Data)
		if err != nil {
			s.noteDecodeFailure(from, stage, "gossip-validate", err)
			s.noteGossipFailure(from, own)
			return pubsub.ValidationReject
		}
		var ce *ConsensusEngine
		if s.engine != nil {
			ce = s.engine.Engine()
		}
		if ce == nil {
			return pubsub.ValidationIgnore
		}
		vs := ce.p1SetHint.Load()
		if err := checkConsensusMsgFields(msg, vs); err != nil {
			s.noteDecodeFailure(from, "fields", "gossip-validate", err)
			s.noteGossipFailure(from, own)
			return pubsub.ValidationReject
		}
		// AM36 item 5: a field failure like the others (Reject).
		if err := checkConsensusMsgJustify(msg); err != nil {
			s.noteDecodeFailure(from, "fields", "gossip-validate", err)
			s.noteGossipFailure(from, own)
			return pubsub.ValidationReject
		}
		// AM42 (amended, n42-52 review C2): rpc delivery never suppresses
		// gossip forwarding. A copy the transport already delivered is
		// validated and accepted like any other, so it is forwarded to
		// peers the transport did not reach, but not handed to the engine
		// a second time.
		delivered := !own && s.gossipSeenViaConsensusMsg(msg)
		attachOK := own // own publishes are not checked
		if !own {
			switch classifyGossipAge(msg, ViewNumber(ce.viewHint.Load())) {
			case gossipLate:
				if delivered {
					return pubsub.ValidationIgnore // late anyway; the engine has it
				}
				select {
				case late <- lateGossip{msg: msg, from: from, rxAt: rxAt}:
				default:
				}
				return pubsub.ValidationIgnore
			case gossipTooLate:
				return pubsub.ValidationIgnore
			}
			// Verify before forward, against the profile-1 genesis set
			// (set by InitEngine before Start), else the current set.
			if vs == nil {
				vs = ce.CurrentValidatorSet()
			}
			if vs == nil {
				return pubsub.ValidationIgnore
			}
			r, err := s.gossipVerify.verify(vctx, from, func() error {
				if err := ce.verifyGossipMsg(msg, vs); err != nil {
					return err
				}
				// The SyncInfo HighTC decides only what forward_once.go
				// does with a copy, never the verdict.
				attachOK = s.gossipForward.attachVerdict(msg, func() error { return ce.verifySyncInfo(msg, vs) })
				return nil
			}, func(err error) {
				// Judged late: this node's id for it is seen, so it is
				// not forwarded from here; the engine still gets it.
				if err != nil {
					s.refusals.note(from, refuseSignature, "gossip-deferred", err)
					s.noteGossipFailure(from, false)
					return
				}
				if !delivered {
					deliver(lateGossip{msg: msg, from: from, rxAt: rxAt})
				}
			})
			switch r {
			case verifyDeferred, verifyStopped:
				return pubsub.ValidationIgnore
			case verifyFailed:
				s.refusals.note(from, refuseSignature, "gossip-validate", err)
				s.noteGossipFailure(from, false)
				return pubsub.ValidationIgnore
			}
		}
		forward, handOver := s.gossipForward.admit(msg, own, attachOK, ViewNumber(ce.viewHint.Load()))
		if !forward {
			if handOver && !delivered {
				deliver(lateGossip{msg: msg, from: from, rxAt: rxAt})
			}
			return pubsub.ValidationIgnore
		}
		m.ValidatorData = &decodedGossip{msg: msg, deliveredByRPC: delivered}
		return pubsub.ValidationAccept
	}
}

// errGossipNoJudge: a deferred message could not be judged (no engine or
// validator set yet); not counted against its sender.
var errGossipNoJudge = errors.New("consensus gossip: nothing to judge with")

// deferConsensusGossip keeps a consensus message pubsub throttled for a late
// check (decode, fields, age, signature) and hands it to the engine through
// deliver when it verifies. This node's id for it is already seen, so it is
// not forwarded from here.
func (s *Service) deferConsensusGossip(enc encoder.NetworkEncoding, from peer.ID, data []byte, deliver func(lateGossip)) {
	var msg *ConsensusMsg
	var delivered bool
	s.gossipVerify.deferJob(from, func() error {
		m, stage, err := s.decodeConsensusWire(enc, data)
		if err != nil {
			s.noteDecodeFailure(from, stage, "gossip-deferred", err)
			return err
		}
		var ce *ConsensusEngine
		if s.engine != nil {
			ce = s.engine.Engine()
		}
		if ce == nil {
			return errGossipNoJudge
		}
		vs := ce.p1SetHint.Load()
		if err := checkConsensusMsgFields(m, vs); err != nil {
			return err
		}
		if err := checkConsensusMsgJustify(m); err != nil {
			return err
		}
		if classifyGossipAge(m, ViewNumber(ce.viewHint.Load())) == gossipTooLate {
			return nil // stale: a verdict, and nothing to hand over
		}
		if vs == nil {
			vs = ce.CurrentValidatorSet()
		}
		if vs == nil {
			return errGossipNoJudge
		}
		if err := ce.verifyGossipMsg(m, vs); err != nil {
			return err
		}
		msg, delivered = m, s.gossipSeenViaConsensusMsg(m)
		return nil
	}, func(err error) {
		switch {
		case errors.Is(err, errGossipNoJudge):
		case err != nil:
			s.refusals.note(from, refuseSignature, "gossip-deferred", err)
			s.noteGossipFailure(from, false)
		case msg != nil && !delivered:
			deliver(lateGossip{msg: msg, from: from})
		}
	})
}

// noteGossipFailure counts a failed gossip message against the delivering
// peer (never this node's own): a non-member past its failure budget is
// cut off. What it already delivered is still judged.
func (s *Service) noteGossipFailure(from peer.ID, own bool) {
	if own {
		return
	}
	s.memberGate.noteGossipFailure(from, time.Now())
}

// lateGossipLoop feeds stale messages the validator withheld from the
// subscription into the engine's ordinary entry point, where processMessage
// sends them down its late paths (checkLateVote, checkLateCommitVote,
// checkStaleProposal) and records any piggybacked TC, as it did when the
// handler saw every message.
func (s *Service) lateGossipLoop(late <-chan lateGossip) {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case g := <-late:
			s.processConsensusMsg(g.msg, g.from, g.rxAt, time.Time{}, "gossip")
		}
	}
}

// registerConsensusTopicValidator installs the consensus topic validator on
// profile-1 chains. It returns the late-message channel and the unregister
// function, both nil when no validator was registered (other chains, or a
// P2P layer without a pubsub router).
func (s *Service) registerConsensusTopicValidator(topic string, enc encoder.NetworkEncoding) (chan lateGossip, func()) {
	if s.engine == nil || !s.engine.chainConfig.IsProfile1() {
		return nil, nil
	}
	late := make(chan lateGossip, lateGossipQueue)
	unregister, err := registerTopicValidator(s.p2p, topic, s.consensusTopicValidator(enc, late),
		pubsub.WithValidatorConcurrency(gossipValidateConcurrency))
	if err != nil {
		log.Error("hotstuff: failed to register consensus topic validator", "topic", topic, "err", err)
		return nil, nil
	}
	if unregister == nil {
		return nil, nil
	}
	// Messages pubsub's validation throttle dropped after marking them
	// seen come back here for a late check (gossip_verify.go).
	th, ok := s.p2p.(gossipThrottleHandler)
	if ok && s.consensusDeferThrottled != nil {
		th.SetThrottledHandler(topic, s.consensusDeferThrottled)
		inner := unregister
		unregister = func() {
			th.SetThrottledHandler(topic, nil)
			inner()
		}
	}
	return late, unregister
}

// gossipThrottleHandler is the P2P layer's hook for messages pubsub
// throttled after marking them seen (p2p.Service.SetThrottledHandler).
type gossipThrottleHandler interface {
	SetThrottledHandler(topic string, fn func(from peer.ID, data []byte))
}

// verifiedDecide is what the Decide topic validator leaves in
// pubsub.Message.ValidatorData: the envelope and its verified Decide.
type verifiedDecide struct {
	env    *H2V4Envelope
	decide *Decide
}

// decideTopicValidator returns the H2-v4 Decide topic's pubsub validator.
//
// Verdicts, all from the content (gossip_verify.go):
//   - Reject: the envelope or its payload does not decode, the payload is not
//     a Decide, the Decide does not match its CommitQC, or a field is out of
//     range;
//   - Ignore: the envelope names another chain (the topic name carries no
//     chain identity, so an honest member of another chain may publish on
//     it); the CommitQC does not verify or lacks a quorum; a verified Decide
//     of a view already forwarded under another id (forward_once.go: a
//     CommitQC with another signer bitmap);
//   - Ignore, judged later: kept by the verify pool for a late check and
//     committed if it verifies;
//   - Accept: a Decide whose CommitQC verifies, whoever relayed it.
//
// Rejects and failed verifications count against the delivering peer, as
// on the consensus topic.
func (f *DecideFollower) decideTopicValidator() pubsub.ValidatorEx {
	f.forward = newForwardOnce()
	return func(ctx context.Context, from peer.ID, m *pubsub.Message) pubsub.ValidationResult {
		env, err := DecodeH2V4Gossip(m.Data, f.identity)
		if err != nil {
			if errors.Is(err, errH2V4IdentityMismatch) {
				return pubsub.ValidationIgnore
			}
			f.noteFailure(from, refuseMalformed, err)
			return pubsub.ValidationReject
		}
		if err := f.checkDecide(env); err != nil {
			f.noteFailure(from, refuseFields, err)
			return pubsub.ValidationReject
		}
		var decide *Decide
		r, err := f.verify.verify(ctx, from, func() error {
			var err error
			decide, err = f.verifyEnvelope(env)
			return err
		}, func(err error) {
			if err != nil {
				f.noteFailure(from, refuseSignature, err)
				return
			}
			f.commitDecide(decide)
		})
		switch r {
		case verifyDeferred, verifyStopped:
			return pubsub.ValidationIgnore
		case verifyFailed:
			f.noteFailure(from, refuseSignature, err)
			return pubsub.ValidationIgnore
		}
		if fwd, _ := f.forward.admit(env.Message, false, true, decide.View); !fwd {
			return pubsub.ValidationIgnore // the block is the one already forwarded
		}
		m.ValidatorData = &verifiedDecide{env: env, decide: decide}
		return pubsub.ValidationAccept
	}
}

// checkDecide is the Decide topic's field check: a Decide bound to its
// CommitQC with fields in range.
func (f *DecideFollower) checkDecide(env *H2V4Envelope) error {
	d, ok := env.Message.Payload.(*Decide)
	if env.Message.Type != MsgDecide || !ok || d == nil || d.View != d.CommitQC.View || d.BlockHash != d.CommitQC.BlockHash {
		return errors.New("not a Decide bound to its CommitQC")
	}
	return checkConsensusMsgFields(env.Message, f.set)
}

// deferThrottled keeps a Decide pubsub throttled for a late check and
// commits it if it verifies.
func (f *DecideFollower) deferThrottled(from peer.ID, data []byte) {
	var decide *Decide
	f.verify.deferJob(from, func() error {
		env, err := DecodeH2V4Gossip(data, f.identity)
		if errors.Is(err, errH2V4IdentityMismatch) {
			return nil // another chain's: a verdict, nothing to commit
		}
		if err != nil {
			return err
		}
		if err := f.checkDecide(env); err != nil {
			return err
		}
		decide, err = f.verifyEnvelope(env)
		return err
	}, func(err error) {
		switch {
		case err != nil:
			f.noteFailure(from, refuseSignature, err)
		case decide != nil:
			f.commitDecide(decide)
		}
	})
}
