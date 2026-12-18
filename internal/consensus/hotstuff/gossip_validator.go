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
	// verified: the consensus gossip guard verified the signer's signature
	// (gossipGuard.check); the engine does not verify it again for its
	// non-leader equivocation record. Always false with the guard off.
	verified bool
}

// lateGossip is a stale consensus message handed from the validator to the
// late-message loop.
type lateGossip struct {
	msg  *ConsensusMsg
	from peer.ID
	rxAt time.Time
	// verified: as decodedGossip.verified.
	verified bool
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
//     justify QC is not below its view (checkConsensusMsgJustify);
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
	guard := s.guard
	return func(_ context.Context, from peer.ID, m *pubsub.Message) pubsub.ValidationResult {
		var rxAt time.Time
		if contentionDiagEnabled {
			rxAt = time.Now()
		}
		if guard != nil {
			t0 := time.Now()
			defer func() { guard.validateNs.Add(int64(time.Since(t0))) }()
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
		// AM42 (amended, n42-52 review C2): rpc delivery never suppresses
		// gossip forwarding. A copy the transport already delivered is
		// validated and accepted like any other, so it is forwarded to
		// peers the transport did not reach, but not handed to the engine
		// a second time.
		delivered := !own && s.gossipSeenViaConsensusMsg(msg)
		if !own {
			switch classifyGossipAge(msg, ViewNumber(ce.viewHint.Load())) {
			case gossipLate:
				if delivered {
					return pubsub.ValidationIgnore // late anyway; the engine has it
				}
				lateVerified := false
				if guard != nil {
					// Review S6: a stale vote or commit vote gets the
					// guard's signature check (no forwarding state): a
					// forged copy is dropped, a genuine one is flagged.
					ok, v := guard.voteSig(ce, msg)
					if !ok {
						return pubsub.ValidationIgnore
					}
					lateVerified = v
				}
				select {
				case late <- lateGossip{msg: msg, from: from, rxAt: rxAt, verified: lateVerified}:
				default:
				}
				return pubsub.ValidationIgnore
			case gossipTooLate:
				return pubsub.ValidationIgnore
			}
		}
		// Consensus gossip guard (gossip_guard.go): verify before forward.
		verified := false
		if guard != nil && !own {
			var verdict guardVerdict
			verdict, verified = guard.check(ce, msg, m.ReceivedFrom)
			switch verdict {
			case guardDrop:
				return pubsub.ValidationIgnore
			case guardLocalOnly:
				if !delivered {
					guard.handOff(lateGossip{msg: msg, from: from, rxAt: rxAt, verified: verified})
				}
				return pubsub.ValidationIgnore
			}
		}
		m.ValidatorData = &decodedGossip{msg: msg, deliveredByRPC: delivered, verified: verified}
		return pubsub.ValidationAccept
	}
}

// lateGossipLoop feeds stale messages the validator withheld from the
// subscription into the engine's ordinary entry point, where processMessage
// sends them down its late paths (checkLateVote, checkLateCommitVote,
// checkStaleProposal) and records any piggybacked TC, as it did when the
// handler saw every message.
//
// With the consensus gossip guard on it also drains the guard's own queue of
// local-only copies (gossipGuard.local, review S8).
func (s *Service) lateGossipLoop(late <-chan lateGossip) {
	defer s.wg.Done()
	var local <-chan lateGossip
	if s.guard != nil {
		local = s.guard.local
	}
	for {
		select {
		case <-s.ctx.Done():
			return
		case g := <-late:
			s.processConsensusMsg(g.msg, g.from, g.rxAt, time.Time{}, "gossip", g.verified)
		case g := <-local:
			s.processConsensusMsg(g.msg, g.from, g.rxAt, time.Time{}, "gossip", g.verified)
		}
	}
}

// registerConsensusTopicValidator installs the consensus topic validator on
// profile-1 chains. It returns the late-message channel and the unregister
// function, both nil when no validator was registered (other chains, or a
// P2P layer without a pubsub router).
func (s *Service) registerConsensusTopicValidator(topic string, enc encoder.NetworkEncoding) (chan lateGossip, func()) {
	if s.engine == nil || !s.engine.chainConfig.IsProfile1() {
		if gossipGuardOn(s.p2p) {
			for _, w := range gossipGuardSetupWarnings(false, 0) {
				log.Warn("hotstuff: consensus gossip guard: " + w)
			}
		}
		return nil, nil
	}
	late := make(chan lateGossip, lateGossipQueue)
	opts := s.setupGossipGuard(topic, enc)
	unregister, err := registerTopicValidator(s.p2p, topic, s.consensusTopicValidator(enc, late), opts...)
	if err != nil {
		log.Error("hotstuff: failed to register consensus topic validator", "topic", topic, "err", err)
		return nil, nil
	}
	if unregister == nil {
		return nil, nil
	}
	return late, unregister
}

// isSnappySSZEncoding reports whether enc is the ssz_snappy gossip encoding
// (value or pointer form), whose wire bytes the signer peek reads.
func isSnappySSZEncoding(enc encoder.NetworkEncoding) bool {
	switch enc.(type) {
	case encoder.SszNetworkEncoder, *encoder.SszNetworkEncoder:
		return true
	}
	return false
}

// setupGossipGuard creates the consensus gossip guard when the P2P layer
// runs it and returns the validator options it needs: inline, BLS verified
// before forwarding. With the guard off it returns nil and leaves s.guard
// nil, so the validator is registered exactly as on a guard-less node.
func (s *Service) setupGossipGuard(topic string, enc encoder.NetworkEncoding) []pubsub.ValidatorOpt {
	if !gossipGuardOn(s.p2p) {
		return nil
	}
	s.guard = newGossipGuard()
	entries := 0
	if s.memberGate != nil {
		entries = len(s.memberGate.indexes)
	}
	for _, w := range gossipGuardSetupWarnings(true, entries) {
		log.Warn("hotstuff: consensus gossip guard: "+w, "topic", topic)
	}
	if entries > 0 {
		s.guard.signerPeer = make(map[ValidatorIndex]peer.ID, len(s.memberGate.indexes))
		for pid, idx := range s.memberGate.indexes {
			s.guard.signerPeer[ValidatorIndex(idx)] = pid
		}
		// Own-signed lane of the per-peer budget (design note section
		// 12 (1)): the RPC inspector reads each message's signer with
		// this decoder and compares it with the sending peer's index.
		// The decoder peeks a snappy block (consensusSignerDecoder):
		// with any other encoding the lane stays off (every message on
		// the relay lane) rather than misreading signers.
		sl, ok := s.p2p.(interface {
			SetConsensusSignerLane(func(string, []byte) (int, bool), map[peer.ID]int) bool
		})
		if !isSnappySSZEncoding(enc) && ok {
			log.Warn("hotstuff: consensus gossip guard: own-signed lane off, gossip encoding is not ssz_snappy",
				"topic", topic, "encoding", fmt.Sprintf("%T", enc))
		} else if ok {
			sl.SetConsensusSignerLane(s.consensusSignerDecoder(topic), s.memberGate.indexes)
		}
	}
	log.Info("hotstuff: consensus gossip guard on: inline validator, BLS verified before forwarding", "topic", topic)
	return []pubsub.ValidatorOpt{pubsub.WithValidatorInline(true)}
}

// gossipGuardSetupWarnings lists what an operator must know about a guard
// that is on but cannot do all its work (review N2, N3).
func gossipGuardSetupWarnings(profile1 bool, memberIndexEntries int) []string {
	var w []string
	if !profile1 {
		w = append(w, "on, but the chain is not profile 1: the P2P budget and IDONTWANT setting apply, "+
			"no signature or certificate is verified before forwarding")
	}
	if profile1 && memberIndexEntries == 0 {
		w = append(w, "no <index>=<peer id> entries in the member list: the own-signed lane and "+
			"local-delivery rule (a) are off; entries are read once, at startup")
	}
	return w
}

// decideTopicValidator returns the H2-v4 Decide topic's pubsub validator.
//
// Verdicts:
//   - Reject: the envelope or its payload does not decode, the payload is not
//     a Decide, the Decide does not match its CommitQC, or a field is out of
//     range;
//   - Ignore: the envelope names another chain (the topic name carries no
//     chain identity, so an honest member of another chain may publish on it);
//   - Ignore, with the consensus gossip guard on: the CommitQC does not
//     verify against the set and chain identity, or is at view 0;
//   - Accept: everything else. Without the guard the CommitQC is verified
//     by the handler only.
func (f *DecideFollower) decideTopicValidator() pubsub.ValidatorEx {
	guard := f.guard
	return func(_ context.Context, _ peer.ID, m *pubsub.Message) pubsub.ValidationResult {
		env, err := DecodeH2V4Gossip(m.Data, f.identity)
		if err != nil {
			if errors.Is(err, errH2V4IdentityMismatch) {
				return pubsub.ValidationIgnore
			}
			return pubsub.ValidationReject
		}
		d, ok := env.Message.Payload.(*Decide)
		if env.Message.Type != MsgDecide || !ok || d == nil {
			return pubsub.ValidationReject
		}
		if d.View != d.CommitQC.View || d.BlockHash != d.CommitQC.BlockHash {
			return pubsub.ValidationReject
		}
		if err := checkConsensusMsgFields(env.Message, f.set); err != nil {
			return pubsub.ValidationReject
		}
		// Consensus gossip guard (amendment 2 point A, review N1): forward
		// only a Decide whose CommitQC verifies, in the commit domain and
		// against the chain identity, and is bound to it (view, block hash,
		// a view other than 0). Added by the guard, so it answers Ignore.
		if guard {
			if d.CommitQC.View == 0 {
				return pubsub.ValidationIgnore
			}
			// Third review NB2: a Decide below the committed floor (a
			// replay of history) is not forwarded; verified or not.
			if d.View < staleFloor(ViewNumber(f.committedView.Load())) {
				return pubsub.ValidationIgnore
			}
			if _, err := VerifyH2V4Decide(env, f.set); err != nil {
				return pubsub.ValidationIgnore
			}
			// No per-key root or re-forward bound on this topic (nit
			// N-a): every verified variant above the floor (another
			// 2f+1 subset of the same commit votes) is forwarded. The
			// per-peer budget bounds it.
		}
		m.ValidatorData = env
		return pubsub.ValidationAccept
	}
}
