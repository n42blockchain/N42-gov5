// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM42 transport (/rpc/consensus_msg/1/ssz_snappy, MIXED_PRODUCTION_STANDARD
// "AM42 transport", vector V13). A Timeout re-broadcast is byte-identical,
// so the gossip duplicate caches hold it back; the transport carries it
// point to point to every connected peer.
//
// Receiver order (fixed, n42-52 ruling 2026-12-09): rate limit by
// transport peer id; decode and AM36 structural checks; receiver not ready
// (engine missing or service stopped) and, for a Timeout, the committee of
// its view unknown; a free verify slot; BLS verify; engine;
// the record of passed messages (msg_passed.go). Answers: 0 taken or ignored, 1 invalid, 2 busy / not accepted
// now (rate limit, no verify slot, receiver not ready, unknown committee).
// A not-ready or unknown-committee request still counts once against its
// peer's rate budget, adds no penalty, runs no BLS check and never reaches
// the engine. Only a Timeout reaches the engine; any other kind that
// passes AM36 is answered 0 and dropped. The rpc path never consults that
// record; it fills it, so a gossip copy of a Timeout rpc already delivered is
// passed on but not given to the engine again.

package hotstuff

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// The one-byte answers.
const (
	consensusMsgTaken   byte = 0
	consensusMsgInvalid byte = 1
	// consensusMsgRateLimited is result 2, "busy / not accepted now": the
	// rate limit, no free verify slot, or a receiver that is not ready.
	consensusMsgRateLimited byte = 2
)

const (
	// h2V4HeaderSize is the H2-v4 envelope header: magic, chain id, genesis
	// hash, changes hash, wire length.
	h2V4HeaderSize = 7 + 8 + 32 + 32 + 4
	// ConsensusMsgMaxEnvelope is the request bound: the v4 decoder's (G5).
	ConsensusMsgMaxEnvelope = h2V4HeaderSize + h2V4MaxWireSize
	// consensusMsgKeyBytes: the kind byte after the header, the SSZ payload
	// offset, then the view that starts every payload.
	consensusMsgKeyBytes = h2V4HeaderSize + 1 + 4 + 8
	// consensusMsgRateCapDefault bounds the rate-limit table when the
	// transport states no peer limit; above the cap every request is
	// answered 2.
	consensusMsgRateCapDefault = 4096
	// consensusMsgSendTimeout bounds one outbound request.
	consensusMsgSendTimeout = 2 * time.Second
)

// ConsensusMsgNetwork is the transport side of /rpc/consensus_msg/1.
type ConsensusMsgNetwork interface {
	// ServeConsensusMsgs installs the server; handler returns the answer
	// byte for one request.
	ServeConsensusMsgs(handler func(envelope []byte, from peer.ID) byte)
	// ConsensusMsgPeers lists the peers a re-broadcast goes to.
	ConsensusMsgPeers() []peer.ID
	// SendConsensusMsg sends one envelope to pid and returns its answer, or
	// an error (no such protocol, a timeout, a reset).
	SendConsensusMsg(ctx context.Context, pid peer.ID, envelope []byte, timeout time.Duration) (byte, error)
}

// consensusMsgKey is the rate-limit key within one peer: kind, view and, for
// a Timeout, the signer it names, read from the undecoded bytes (so chosen by
// the sender). With the signer in it, the Timeouts of others that a peer
// passes on do not take the place of its own.
type consensusMsgKey struct {
	kind   byte
	view   uint64
	signer ValidatorIndex // 0 for every other kind
}

// consensusMsgMaxQC bounds the encoded high QC in front of the signer: the
// ssz-max of HotStuffTimeoutMsg.HighQC.
const consensusMsgMaxQC = 2048

// timeoutSignerAt reads the signer of an undecoded Timeout envelope: the
// payload is the view, the length of the high QC, the QC and the signer. ok
// is false when that length is out of bounds or the bytes do not hold it.
func timeoutSignerAt(envelope []byte) (signer ValidatorIndex, ok bool) {
	rest := envelope[consensusMsgKeyBytes:]
	if len(rest) < 4 {
		return 0, false
	}
	qc := binary.LittleEndian.Uint32(rest)
	if qc > consensusMsgMaxQC || uint64(len(rest)) < 4+uint64(qc)+4 {
		return 0, false
	}
	return ValidatorIndex(binary.LittleEndian.Uint32(rest[4+qc:])), true
}

// consensusMsgLimiter allows one request per (transport peer, consensusMsgKey)
// within window(). The view is the sender's choice, so each peer has its
// own budget of live keys (perPeer): a peer that sends at many
// views is answered 2 itself and cannot crowd out another peer's slots. A
// global cap backs that up. There is no future-view bound: a restarted
// joiner must take Timeouts far above its own view.
type consensusMsgLimiter struct {
	mu    sync.Mutex
	peers map[peer.ID]map[consensusMsgKey]time.Time
	total int
	cap   int
	// perPeer is one peer's budget of live keys.
	perPeer int
	window  func() time.Duration
	// connected reports whether a peer is connected now; nil when the
	// transport cannot tell. With it, a full backstop evicts departed
	// peers' entries instead of refusing a connected peer.
	connected func(peer.ID) bool
}

const (
	// consensusMsgVerifyInFlight bounds concurrent signature checks on the
	// transport.
	consensusMsgVerifyInFlight = 32
	// consensusMsgPeerKeys is the least budget of live keys per peer and
	// window; consensusMsgPeerKeysFor widens it for a larger committee.
	consensusMsgPeerKeys = 16
)

func newConsensusMsgLimiter(window func() time.Duration) *consensusMsgLimiter {
	return &consensusMsgLimiter{peers: make(map[peer.ID]map[consensusMsgKey]time.Time), cap: consensusMsgRateCapDefault, perPeer: consensusMsgPeerKeys, window: window}
}

// consensusMsgRateCapFor sizes the global backstop from the transport's
// peer limit, so connected peers can never fill it: each holds at most
// perPeer live keys, and the factor 2 covers peers that
// disconnected inside the window and were replaced by new ones. Peers that
// cycle fresh ids faster than that are handled by eviction: a full
// backstop drops departed peers' entries, oldest first, and never a
// connected peer's (n42-rs re-review, 2026-12-08).
func consensusMsgRateCapFor(peerLimit, perPeer int) int {
	if peerLimit <= 0 {
		return max(consensusMsgRateCapDefault, perPeer)
	}
	return perPeer * 2 * peerLimit
}

// consensusMsgPeerKeysFor leaves a peer room for the Timeouts of every member
// in four views.
func consensusMsgPeerKeysFor(members int) int {
	return max(consensusMsgPeerKeys, 4*members)
}

// ConsensusMsgPeerLimiter is implemented by a transport that states its
// connection limit (inbound and outbound together).
type ConsensusMsgPeerLimiter interface {
	ConsensusMsgPeerLimit() int
	ConsensusMsgConnected(peer.ID) bool
}

// allow records the request at now and reports whether it is within the
// budget. A refused request changes nothing.
func (l *consensusMsgLimiter) allow(from peer.ID, k consensusMsgKey, now time.Time) bool {
	w := l.window()
	l.mu.Lock()
	defer l.mu.Unlock()
	keys := l.peers[from]
	if at, ok := keys[k]; ok && now.Sub(at) < w {
		return false
	}
	// Expire this peer's old keys; the budget counts live ones only.
	for key, at := range keys {
		if now.Sub(at) >= w {
			delete(keys, key)
			l.total--
		}
	}
	if _, ok := keys[k]; !ok && len(keys) >= l.perPeer {
		return false
	}
	if _, ok := keys[k]; !ok && l.total >= l.cap {
		l.expireAllLocked(now, w)
		if l.total >= l.cap {
			l.evictDepartedLocked(from)
		}
		if l.total >= l.cap {
			return false
		}
	}
	if keys == nil {
		keys = make(map[consensusMsgKey]time.Time)
		l.peers[from] = keys
	}
	if _, ok := keys[k]; !ok {
		l.total++
	}
	keys[k] = now
	return true
}

// expireAllLocked drops every expired key. Caller must hold l.mu.
// evictDepartedLocked drops entries of peers that are no longer connected,
// oldest first, until the backstop has one peer budget of room. A
// departed peer keeps its entries until then (and until they expire), so
// a reconnect under the same id inherits its spent budget. Connected
// peers' entries, and the requester's, are never evicted.
func (l *consensusMsgLimiter) evictDepartedLocked(from peer.ID) {
	if l.connected == nil {
		return
	}
	type entry struct {
		p  peer.ID
		k  consensusMsgKey
		at time.Time
	}
	var departed []entry
	for p, keys := range l.peers {
		if p == from || l.connected(p) {
			continue
		}
		for k, at := range keys {
			departed = append(departed, entry{p, k, at})
		}
	}
	sort.Slice(departed, func(i, j int) bool { return departed[i].at.Before(departed[j].at) })
	target := l.cap - l.perPeer
	for _, e := range departed {
		if l.total <= target {
			break
		}
		keys := l.peers[e.p]
		delete(keys, e.k)
		l.total--
		if len(keys) == 0 {
			delete(l.peers, e.p)
		}
	}
}

func (l *consensusMsgLimiter) expireAllLocked(now time.Time, w time.Duration) {
	for p, keys := range l.peers {
		for key, at := range keys {
			if now.Sub(at) >= w {
				delete(keys, key)
				l.total--
			}
		}
		if len(keys) == 0 {
			delete(l.peers, p)
		}
	}
}

// consensusMsgWindow is the rate-limit window, base_eff/2, read from the
// live pacemaker on every request.
func consensusMsgWindow(ce *ConsensusEngine) func() time.Duration {
	return func() time.Duration { return ce.Pacemaker().TimeoutDuration(0) / 2 }
}

// startConsensusMsgs serves /rpc/consensus_msg/1 on a profile-1 node with
// an H2-v4 identity. A transport without the protocol keeps gossip only.
func (s *Service) startConsensusMsgs() {
	net, ok := s.p2p.(ConsensusMsgNetwork)
	ce := s.consensusEngine()
	if !ok || ce == nil || s.h2V4Identity == nil {
		return
	}
	ce.mu.Lock()
	p1 := ce.profile1()
	ce.mu.Unlock()
	if !p1 {
		return
	}
	s.consensusMsgNet = net
	s.consensusMsgLimit = newConsensusMsgLimiter(consensusMsgWindow(ce))
	s.consensusMsgVerifySlots = make(chan struct{}, consensusMsgVerifyInFlight)
	if set := ce.p1SetHint.Load(); set != nil {
		s.consensusMsgLimit.perPeer = consensusMsgPeerKeysFor(int(set.Len()))
	}
	if pl, ok := net.(ConsensusMsgPeerLimiter); ok {
		s.consensusMsgLimit.cap = consensusMsgRateCapFor(pl.ConsensusMsgPeerLimit(), s.consensusMsgLimit.perPeer)
		s.consensusMsgLimit.connected = pl.ConsensusMsgConnected
	}
	net.ServeConsensusMsgs(s.handleConsensusMsg)
	log.Info("hotstuff: serving consensus_msg (AM42 transport)")
}

// handleConsensusMsg answers one request (V13 receiver order).
func (s *Service) handleConsensusMsg(envelope []byte, from peer.ID) byte {
	return s.handleConsensusMsgAt(envelope, from, time.Now())
}

func (s *Service) handleConsensusMsgAt(envelope []byte, from peer.ID, now time.Time) byte {
	// Not serving (no limiter or identity, so nothing to count the request
	// against or decode it with): busy. Unreachable once
	// startConsensusMsgs installed the handler.
	if s.h2V4Identity == nil || s.consensusMsgLimit == nil {
		return consensusMsgRateLimited
	}
	// Member gate, before anything else is read: a non-member's request is
	// ignored (answer 0, "taken or ignored": no retry, no penalty) and
	// uses no rate-limit entry.
	if !s.memberGate.admitMember(from) {
		s.noteGateRefusal(from, gateNonMember, "consensus-msg")
		s.checkRefusedValidator(from, "consensus-msg", func() (*ConsensusMsg, error) {
			env, err := DecodeH2V4Envelope(envelope, *s.h2V4Identity)
			if err != nil {
				return nil, err
			}
			return env.Message, nil
		})
		return consensusMsgTaken
	}
	// Rate limit by transport peer, before anything is validated. Bytes
	// too short to name a kind and a view leave no entry. Every other
	// request counts once here, including one answered 2 below.
	if len(envelope) < consensusMsgKeyBytes {
		return consensusMsgInvalid
	}
	kind := envelope[h2V4HeaderSize]
	view := binary.LittleEndian.Uint64(envelope[h2V4HeaderSize+5:])
	key := consensusMsgKey{kind: kind, view: view}
	if ConsensusMsgType(kind) == MsgTimeout {
		signer, ok := timeoutSignerAt(envelope)
		if !ok {
			return consensusMsgInvalid
		}
		// Made-up signers must not fill the peer's budget: one outside the
		// committee leaves no entry. While the view's committee is unknown
		// there is no telling, and all of those share one.
		key.signer = signer
		if ce := s.consensusEngine(); ce != nil {
			if set := ce.p1SetHint.Load(); set == nil || uint64(signer) >= uint64(set.Len()) {
				if set != nil && consensusMsgCommitteeKnown(ce, ViewNumber(view)) {
					s.noteDecodeFailure("fields", "consensus-msg", fmt.Errorf("%w: signer %d", errConsensusField, signer))
					return consensusMsgInvalid
				}
				key.signer = NonMemberIndex
			}
		}
	}
	on := s.arrived.add(arrival{from: from, via: viaRequest, data: envelope})
	if !s.consensusMsgLimit.allow(from, key, now) {
		on.stays()
		return consensusMsgRateLimited
	}
	answer := s.judgeRequest(envelope, from, now)
	if answer == consensusMsgRateLimited {
		on.stays()
	} else {
		on.done()
	}
	return answer
}

// judgeRequest decodes and checks a request within its peer's budget. An answer of
// consensusMsgRateLimited says that the message was not judged.
func (s *Service) judgeRequest(envelope []byte, from peer.ID, now time.Time) byte {
	// Decode and AM36, as gossip, except the signer index: structural
	// failures are 1 whatever the view. The signer index is judged only
	// against the committee of the message's view, once it is known.
	s.probeDecode("consensus_msg")
	env, err := DecodeH2V4Envelope(envelope, *s.h2V4Identity)
	if err != nil {
		if errors.Is(err, errH2V4IdentityMismatch) {
			return consensusMsgTaken // another chain: gossip ignores it too
		}
		s.noteDecodeFailure("consensus", "consensus-msg", err)
		return consensusMsgInvalid
	}
	if env.ChangesHash != (types.Hash{}) {
		return consensusMsgInvalid
	}
	msg := env.Message
	ce := s.consensusEngine()
	var p1 *ValidatorSet
	if ce != nil {
		p1 = ce.p1SetHint.Load()
	}
	if err := checkConsensusMsgStateless(msg, p1); err != nil {
		s.noteDecodeFailure("fields", "consensus-msg", err)
		return consensusMsgInvalid
	}
	if err := checkConsensusMsgCertViews(msg); err != nil {
		s.noteDecodeFailure("fields", "consensus-msg", err)
		return consensusMsgInvalid
	}
	timeout, ok := msg.Payload.(*TimeoutMessage)
	isTimeout := msg.Type == MsgTimeout && ok && timeout != nil
	// Receiver not ready: no engine, or the service is stopped. Either 1 or
	// 2 is conformant for a Timeout with a bad signer index here; on
	// profile 1 (p1 set, the genesis set governs every view: AM5) it stays
	// 1, as before the index check moved. Other kinds' signer index is
	// never judged.
	if !s.consensusMsgReady(ce) {
		if isTimeout && s.consensusMsgSignerInvalid(msg, p1) {
			return consensusMsgInvalid
		}
		return consensusMsgRateLimited
	}
	// The transport carries Timeouts only: any other well-formed kind is
	// dropped with 0, its signer index not judged (n42-52 ruling).
	if !isTimeout {
		return consensusMsgTaken
	}
	// No committee for the Timeout's view: 2, never 1, and never checked
	// against another set as a substitute -- including the signer index,
	// which only a known committee can judge.
	if !consensusMsgCommitteeKnown(ce, timeout.View) {
		return consensusMsgRateLimited
	}
	// Committee-dependent checks against the committee of the view: the
	// signer index and the HighQC bitmap width. On profile 1 that is the
	// genesis set; elsewhere the BLS step below refuses a sender outside
	// the current set (VerifyTimeoutSignature) and the engine bounds the
	// HighQC width when it verifies it (checkQCAggregate).
	if s.consensusMsgSignerInvalid(msg, p1) {
		return consensusMsgInvalid
	}
	if err := checkCert(p1, timeout.HighQC.View, len(timeout.HighQC.Signers), true); err != nil {
		s.noteDecodeFailure("fields", "consensus-msg", err)
		return consensusMsgInvalid
	}
	// BLS verify before any state change, off the engine lock and bounded:
	// with no free slot the request is answered 2 (its budget entry stays
	// recorded), so forged Timeouts from fresh ids cannot pile up pairings.
	// A peer whose failed checks are above its budget waits as on gossip; the
	// one that asked gives up after consensusMsgSendTimeout.
	if s.checkCost.full(from) {
		return consensusMsgRateLimited
	}
	ctx, cancel := context.WithTimeout(s.ctx, consensusMsgSendTimeout/2)
	leave, entered := s.checkCost.enter(ctx, from)
	cancel()
	if !entered {
		return consensusMsgRateLimited
	}
	defer leave()
	start := time.Now()
	if set := ce.p1SetHint.Load(); set != nil && isFar(msg, ViewNumber(ce.viewHint.Load())) &&
		!s.far.take(msg, from, viaRequest, int(set.Len()), start, time.Time{}) {
		return consensusMsgRateLimited // it waits its turn (msg_far.go)
	}
	if !s.verifyConsensusMsgTimeout(ce, timeout, &ok) {
		return consensusMsgRateLimited
	}
	if !ok {
		end := time.Now()
		s.checkCost.failed(from, end.Sub(start), end)
		s.refusals.note(from, refuseSignature, "consensus-msg", nil)
		return consensusMsgInvalid
	}
	_ = s.noteOwnSigned(ce, msg, "") // as on gossip, before a certificate is looked at
	// The record of passed messages (which makes a later gossip copy
	// forward-only) is filled only when the engine keeps the Timeout: a view the engine discards
	// (beyond its future window, e.g. while this node catches up) must stay
	// deliverable by a later copy (n42-rs fifth review).
	keepable := timeout.View <= ViewNumber(ce.viewHint.Load())+FutureViewWindow
	// The certificates too are checked before the engine sees the message, as
	// on gossip; the signature is not checked twice.
	start = time.Now()
	known, v := ce.checkMessageEarly(msg)
	if v.failed() {
		end := time.Now()
		s.checkCost.failed(from, end.Sub(start), end)
	}
	if v.refuse != nil {
		s.refusals.note(from, refuseSignature, "consensus-msg", nil)
		return consensusMsgInvalid
	}
	s.noteShown(ce, msg)
	if err := s.processConsensusMsg(msg, from, time.Time{}, now, viaRequest); err == nil && keepable {
		if known && s.passed.note(nameOf(msg), ViewNumber(ce.lockHint.Load()), false, now).repeat {
			s.passOnByRequest(ce, msg, from)
		}
	}
	return consensusMsgTaken
}

// checkConsensusMsgCertViews is AM36 item 5 for the AM42 receiver, judged
// for every kind before a non-Timeout is dropped (n42-52 ruling (3), as
// n42-26's h2_fields_in_range): a Proposal's justify QC is for an earlier
// view, a Decide's commit QC for its own view. The gossip validators do not
// run it.
func checkConsensusMsgCertViews(msg *ConsensusMsg) error {
	switch p := msg.Payload.(type) {
	case *Proposal:
		if p.JustifyQC.View >= p.View {
			return fmt.Errorf("%w: justify QC view %d not below proposal view %d", errConsensusField, p.JustifyQC.View, p.View)
		}
	case *Decide:
		if p.CommitQC.View != p.View {
			return fmt.Errorf("%w: commit QC view %d, Decide view %d", errConsensusField, p.CommitQC.View, p.View)
		}
	}
	return nil
}

// consensusMsgSignerInvalid runs the signer-index check against set (the
// profile-1 genesis set; nil: no check) and records a failure.
func (s *Service) consensusMsgSignerInvalid(msg *ConsensusMsg, set *ValidatorSet) bool {
	if err := checkConsensusMsgSignerIndex(msg, set); err != nil {
		s.noteDecodeFailure("fields", "consensus-msg", err)
		return true
	}
	return false
}

// consensusMsgReady reports whether the receiver can process a Timeout now:
// it has an engine and the service is not stopped. gov5 has no separate
// "loop started" state: the handler is installed inside Start, and the
// engine processes events synchronously.
func (s *Service) consensusMsgReady(ce *ConsensusEngine) bool {
	return ce != nil && (s.ctx == nil || s.ctx.Err() == nil)
}

// consensusMsgCommitteeKnown reports whether the receiver holds the
// committee that governs view, the set the transport's BLS check uses
// (the current one). A variable so tests can count or override the lookup.
var consensusMsgCommitteeKnown = func(ce *ConsensusEngine, view ViewNumber) bool {
	return ce.consensusMsgCommitteeKnown(view)
}

// consensusMsgCommitteeKnown: on profile 1 the genesis set governs every
// view (AM5). Otherwise the current set governs exactly the epochs
// [setSinceEpoch, currentEpoch]; a later epoch's set is not known yet (even
// when staged, the transport would verify against the current set), and an
// earlier one is not the set VerifyTimeoutSignature uses.
func (e *ConsensusEngine) consensusMsgCommitteeKnown(view ViewNumber) bool {
	if e.p1SetHint.Load() != nil {
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	em := e.epochManager
	if em == nil || em.currentSet == nil {
		return false
	}
	if !em.EpochsEnabled() {
		return true
	}
	epoch := em.EpochForView(uint64(view))
	return epoch >= em.setSinceEpoch && epoch <= em.currentEpoch
}

// sendConsensusMsgDirect sends this node's Timeout to every connected peer
// over the AM42 transport, alongside its gossip publish. Failures (a peer
// without the protocol, a timeout) are ignored: gossip stays the primary
// path. Peers that lack the protocol, or failed three sends in a row, are
// skipped (consensus_msg_backoff.go).
func (s *Service) sendConsensusMsgDirect(msg *ConsensusMsg) {
	if msg == nil || msg.Type != MsgTimeout {
		return
	}
	s.noteOwnTimeout(msg, true)
	s.sendConsensusMsgs([]*ConsensusMsg{msg}, "")
}

// sendConsensusMsgs sends msgs in this order to each peer but except.
func (s *Service) sendConsensusMsgs(msgs []*ConsensusMsg, except peer.ID) {
	net := s.consensusMsgNet
	if net == nil || s.h2V4Identity == nil {
		return
	}
	envelopes := make([][]byte, 0, len(msgs))
	for _, msg := range msgs {
		envelope, err := EncodeH2V4Envelope(H2V4Envelope{Identity: *s.h2V4Identity, Message: msg})
		if err != nil {
			log.Debug("hotstuff: consensus_msg encode failed", "err", err)
			return
		}
		envelopes = append(envelopes, envelope)
	}
	var supported func(peer.ID) bool
	if sc, ok := net.(ConsensusMsgSupportChecker); ok {
		supported = sc.ConsensusMsgSupported
	}
	targets, skips := s.consensusMsgSend.admit(net.ConsensusMsgPeers(), supported, except)
	metricConsensusMsgSkipped("unsupported").Add(skips.unsupported)
	metricConsensusMsgSkipped("backoff").Add(skips.backoff)
	metricConsensusMsgSkipped("probing").Add(skips.probing)
	for _, t := range targets {
		go s.sendConsensusMsgsTo(net, t, envelopes)
	}
}

func (s *Service) sendConsensusMsgsTo(net ConsensusMsgNetwork, t consensusMsgTarget, envelopes [][]byte) {
	if done := s.consensusMsgSend.done; done != nil {
		defer done()
	}
	for _, envelope := range envelopes {
		res, err := net.SendConsensusMsg(s.ctx, t.pid, envelope, consensusMsgSendTimeout)
		if err != nil {
			log.Debug("hotstuff: consensus_msg send failed", "peer", t.pid, "err", err)
			if s.ctx.Err() == nil { // shutdown is not the peer's fault
				if errors.Is(err, ErrConsensusMsgUnsupported) {
					metricConsensusMsgSendFailed("unsupported").Inc()
				} else {
					metricConsensusMsgSendFailed("other").Inc()
				}
				s.consensusMsgSend.record(t, err)
			}
			return
		}
		metricConsensusMsgSent(res).Inc()
	}
	s.consensusMsgSend.record(t, nil)
}

// verifyConsensusMsgTimeout runs the signature check in one of the bounded
// verify slots, released by defer so a recovered panic cannot leak it. It
// reports false when no slot is free; *ok carries the check's result.
func (s *Service) verifyConsensusMsgTimeout(ce *ConsensusEngine, timeout *TimeoutMessage, ok *bool) bool {
	select {
	case s.consensusMsgVerifySlots <- struct{}{}:
	default:
		return false
	}
	defer func() { <-s.consensusMsgVerifySlots }()
	*ok = consensusMsgVerifySignature(ce, timeout)
	return true
}

// consensusMsgVerifySignature is the transport's BLS check; a variable so
// tests can count it.
var consensusMsgVerifySignature = (*ConsensusEngine).VerifyTimeoutSignature
