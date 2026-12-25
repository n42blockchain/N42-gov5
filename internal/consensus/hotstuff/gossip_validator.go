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
// On profile 1 the sender's signature and the certificates are checked here,
// before the forward and before the engine (judgeMessage), without the engine
// lock.

package hotstuff

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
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
func registerTopicValidator(p any, topic string, val pubsub.ValidatorEx) (func(), error) {
	r, ok := p.(pubsubValidatorRegistrar)
	if !ok {
		return nil, nil
	}
	ps := r.PubSub()
	if ps == nil {
		return nil, nil
	}
	if err := ps.RegisterTopicValidator(topic, val, pubsub.WithValidatorConcurrency(consensusValidatorConcurrency)); err != nil {
		return nil, err
	}
	return func() { _ = ps.UnregisterTopicValidator(topic) }, nil
}

// The roads of a message, as processConsensusMsg takes them.
const (
	viaGossip  = "gossip"
	viaDirect  = "rotor"
	viaRequest = "consensus_msg"
)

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

// checkEnvelope compares the view and block hash a PrepareQC message or a
// Decide states beside its certificate with the certificate's own. Nobody
// signs the outer pair, and messages are remembered under it, so it must be
// the certificate's.
func checkEnvelope(view ViewNumber, hash types.Hash, qc *QuorumCertificate) error {
	if view != qc.View || hash != qc.BlockHash {
		return fmt.Errorf("%w: message for view %d, block %x, certificate for view %d, block %x",
			errConsensusField, view, hash[:4], qc.View, qc.BlockHash[:4])
	}
	return nil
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
		if err := checkEnvelope(p.View, p.BlockHash, &p.QC); err != nil {
			return err
		}
		return checkCert(p1, p.QC.View, len(p.QC.Signers), committee)
	case *Decide:
		if err := checkEnvelope(p.View, p.BlockHash, &p.CommitQC); err != nil {
			return err
		}
		return checkCert(p1, p.CommitQC.View, len(p.CommitQC.Signers), committee)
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
	done           func() // called once the engine has it (listing.done), may be nil
}

// lateGossip is a stale consensus message handed from the validator to the
// late-message loop.
type lateGossip struct {
	msg  *ConsensusMsg
	from peer.ID
	via  string // its road, as processConsensusMsg takes it; empty: gossip
	rxAt time.Time
	done func() // as in decodedGossip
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
// late receives the stale messages still inside the late-message window.
//
// Verdicts:
//   - Reject: does not decode (snappy, size cap, SSZ, unknown type), or a
//     field is out of range (checkConsensusMsgFields), or a Proposal's
//     justify QC is not below its view (checkConsensusMsgJustify), or the
//     sender's signature or a certificate it stands on is false;
//   - Ignore: no engine yet (nothing to judge with); a stale message
//     (classifyGossipAge), after a late one is queued for the engine;
//   - Accept: everything else, including future views (the engine buffers
//     or view-jumps on them) and every Decide / NewView. A message this node
//     published itself is accepted once it decodes: it is judged against the
//     view it names, not against the view this node has moved to since. An
//     ordinary publish does not set m.Local (pubsub v0.18), so own messages
//     are recognised by ReceivedFrom == this node's peer ID. Without that a
//     Timeout that completed a TC locally -- moving the view before the async
//     publish ran -- was dropped here as stale and never left the node.
func (s *Service) consensusTopicValidator(enc encoder.NetworkEncoding, late chan<- lateGossip) pubsub.ValidatorEx {
	var self peer.ID
	if p, ok := s.p2p.(interface{ PeerID() peer.ID }); ok {
		self = p.PeerID()
	}
	return func(ctx context.Context, from peer.ID, m *pubsub.Message) pubsub.ValidationResult {
		var rxAt time.Time
		if contentionDiagEnabled {
			rxAt = time.Now()
		}
		if d, ok := m.ValidatorData.(*decodedGossip); ok && d != nil {
			// Only this node can set it: a held message that was checked and
			// is passed on now (judgeHeld).
			return pubsub.ValidationAccept
		}
		msg, stage, err := s.decodeConsensusWire(enc, m.Data)
		if err != nil {
			s.noteDecodeFailure(stage, "gossip-validate", err)
			return pubsub.ValidationReject
		}
		var ce *ConsensusEngine
		if s.engine != nil {
			ce = s.engine.Engine()
		}
		if ce == nil {
			return pubsub.ValidationIgnore
		}
		if err := checkConsensusMsgFields(msg, ce.p1SetHint.Load()); err != nil {
			s.noteDecodeFailure("fields", "gossip-validate", err)
			return pubsub.ValidationReject
		}
		// AM36 item 5: a field failure like the others (Reject).
		if err := checkConsensusMsgJustify(msg); err != nil {
			s.noteDecodeFailure("fields", "gossip-validate", err)
			return pubsub.ValidationReject
		}
		own := m.Local || (self != "" && m.ReceivedFrom == self)
		if own {
			m.ValidatorData = &decodedGossip{msg: msg}
			return pubsub.ValidationAccept
		}
		// The checks that cost a pairing, before the engine and before any
		// other peer: see msg_check.go and msg_passed.go. Nothing waits here,
		// the router has noted the message as seen: a peer in debt waits
		// before that (msg_wait.go).
		on := s.arrived.add(arrival{from: from, data: m.Data, noted: true})
		leave := s.checkCost.began(from)
		give, forward, err := s.judgeAged(ce, msg, from)
		leave()
		if errors.Is(err, errNotJudged) {
			on.stays()
			return pubsub.ValidationIgnore
		}
		if err != nil {
			on.done()
			s.noteDecodeFailure("signature", "gossip-validate", err)
			return pubsub.ValidationReject
		}
		if !forward {
			if give {
				select {
				case late <- lateGossip{msg: msg, from: from, rxAt: rxAt, done: on.done}:
					return pubsub.ValidationIgnore
				default:
					// It stays listed for a member that abstains.
					s.passed.missed(nameOf(msg))
					return pubsub.ValidationIgnore
				}
			}
			on.done()
			return pubsub.ValidationIgnore
		}
		if !give {
			on.done()
		}
		m.ValidatorData = &decodedGossip{msg: msg, deliveredByRPC: !give, done: on.done}
		return pubsub.ValidationAccept
	}
}

// errNotJudged: the message waits, or was dropped, and nothing is known about it.
var errNotJudged = errors.New("hotstuff: message not judged")

// refuseVoid reports whether msg is of a void view. It is dropped at no charge to the
// peer and not passed on.
func (s *Service) refuseVoid(ce *ConsensusEngine, msg *ConsensusMsg, from peer.ID) bool {
	g := ce.voids.Load()
	err := g.message(msg)
	g.note(err, from.String())
	return err != nil
}

// judgeAged is judgeMessage for a message from gossip, whose age counts: one
// that is too late is not looked at, a late one is not passed on.
func (s *Service) judgeAged(ce *ConsensusEngine, msg *ConsensusMsg, from peer.ID) (give, forward bool, err error) {
	if s.refuseVoid(ce, msg, from) {
		return false, false, nil
	}
	if err := s.noteOwnSigned(ce, msg, from); err != nil {
		return false, false, err
	}
	age := classifyGossipAge(msg, ViewNumber(ce.viewHint.Load()))
	if age == gossipTooLate && !s.showsMore(ce, msg) {
		return false, false, nil
	}
	give, forward, err = s.judgeMessage(ce, msg, from, true)
	return give, forward && age != gossipLate && age != gossipTooLate, err
}

// judgeMessage checks a message from the network completely (profile 1) and
// tells whether the engine needs it and whether other peers get it. An error
// means the message is false; the peer that delivered it pays for the check. With
// errNotJudged it was not checked, and stays in the list of a member that abstains.
// gossip is false for a message from a direct stream.
func (s *Service) judgeMessage(ce *ConsensusEngine, msg *ConsensusMsg, from peer.ID, gossip bool) (give, forward bool, err error) {
	if s.refuseVoid(ce, msg, from) {
		return false, false, nil
	}
	name := nameOf(msg)
	via := viaGossip
	if !gossip {
		via = viaDirect
	}
	start := time.Now()
	if s.passed.known(name, ViewNumber(ce.lockHint.Load()), start) {
		if s.showsMore(ce, msg) {
			return false, false, errNotJudged // a certificate that only rides along
		}
		return false, false, nil
	}
	if set := ce.p1SetHint.Load(); set != nil && isFar(msg, ViewNumber(ce.viewHint.Load())) {
		if !s.far.take(msg, from, via, int(set.Len()), start, time.Time{}) {
			return false, false, errNotJudged // it waits, or gave way to a higher one
		}
		// Not passed on: whoever is near enough to use it passes it on.
		gossip = false
	}
	return s.checkAndNote(ce, msg, from, gossip)
}

// checkAndNote is the costly part of judgeMessage.
func (s *Service) checkAndNote(ce *ConsensusEngine, msg *ConsensusMsg, from peer.ID, gossip bool) (give, forward bool, err error) {
	start := time.Now()
	known, v := ce.checkMessageEarly(msg)
	if !known {
		return true, gossip, nil // not profile 1: the engine checks, as before
	}
	if v.failed() {
		now := time.Now()
		s.checkCost.failed(from, now.Sub(start), now)
	}
	if v.refuse != nil {
		return false, false, v.refuse
	}
	s.noteShown(ce, msg)
	r := s.passed.note(nameOf(msg), ViewNumber(ce.lockHint.Load()), gossip, start)
	if r.repeat {
		s.passOnByRequest(ce, msg, from)
	}
	return r.engine, r.forward, nil
}

// lateGossipLoop feeds stale messages the validator withheld from the
// subscription into the engine's ordinary entry point, where processMessage
// sends them down its late paths (checkLateVote, checkLateCommitVote,
// checkStaleProposal) and records any piggybacked TC, as it did when the
// handler saw every message.
func (s *Service) lateGossipLoop(late <-chan lateGossip) {
	defer s.wg.Done()
	far := time.NewTicker(farEvery / 4)
	defer far.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-far.C:
			ce := s.consensusEngine()
			if ce == nil {
				continue
			}
			for _, g := range s.far.due(now) {
				if give, _, err := s.checkAndNote(ce, g.msg, g.from, false); err != nil {
					s.noteDecodeFailure("signature", "gossip-far", err)
				} else if give {
					s.processConsensusMsg(g.msg, g.from, g.rxAt, time.Time{}, cmp.Or(g.via, viaGossip))
				}
			}
		case g := <-late:
			s.processConsensusMsg(g.msg, g.from, g.rxAt, time.Time{}, cmp.Or(g.via, viaGossip))
			g.done()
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
	unregister, err := registerTopicValidator(s.p2p, topic, s.consensusTopicValidator(enc, late))
	if err != nil {
		log.Error("hotstuff: failed to register consensus topic validator", "topic", topic, "err", err)
		return nil, nil
	}
	if unregister == nil {
		log.Error("ALARM hotstuff: the p2p layer has no router to check consensus messages in; they reach the engine unchecked",
			"topic", topic)
		return nil, nil
	}
	if p, ok := s.p2p.(interface {
		SetConsensusShed(topic string, take func(from peer.ID, data []byte) bool)
	}); ok {
		p.SetConsensusShed(topic, s.takeConsensusMessage)
	}
	return late, unregister
}

// decideTopicValidator returns the H2-v4 Decide topic's pubsub validator.
//
// Verdicts:
//   - Reject: the envelope or its payload does not decode, the Decide does
//     not match its CommitQC, or a field is out of range;
//   - Ignore: the envelope names another chain (the topic name carries no
//     chain identity, so an honest member of another chain may publish on
//     it), or it holds another kind of consensus message: other clients
//     publish all of theirs here, and a peer that passes one on is honest;
//   - Accept: the CommitQC verified, so nothing false is passed on.
func (f *DecideFollower) decideTopicValidator() pubsub.ValidatorEx {
	// A flood of false ones may not take every CPU of the follower.
	turns := make(chan struct{}, 2)
	return func(ctx context.Context, from peer.ID, m *pubsub.Message) pubsub.ValidationResult {
		env, err := DecodeH2V4Gossip(m.Data, f.identity)
		if err != nil {
			if errors.Is(err, errH2V4IdentityMismatch) {
				return pubsub.ValidationIgnore
			}
			return pubsub.ValidationReject
		}
		if err := checkConsensusMsgFields(env.Message, f.set); err != nil {
			return pubsub.ValidationReject
		}
		if env.Message.Type != MsgDecide {
			return pubsub.ValidationIgnore
		}
		if g := f.hs.voids.Load(); g.message(env.Message) != nil {
			g.note(g.message(env.Message), from.String())
			return pubsub.ValidationIgnore
		}
		d, ok := env.Message.Payload.(*Decide)
		if !ok || d == nil {
			return pubsub.ValidationReject
		}
		select {
		case turns <- struct{}{}:
			defer func() { <-turns }()
		case <-ctx.Done():
			return pubsub.ValidationIgnore
		}
		if _, err := f.verifyDecide(env); err != nil {
			return pubsub.ValidationReject
		}
		m.ValidatorData = env
		return pubsub.ValidationAccept
	}
}
