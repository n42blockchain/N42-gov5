// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Stale member list detection (review M3).
//
// The direct streams (/hotstuff_direct, AM42) refuse non-members before
// decode, so a validator whose peer id is missing from
// --consensus.member-peers (a re-keyed node, a typo) is silenced there
// without a trace beyond the refusal counters. Two checks make it loud:
//
//   - at start, a member list naming fewer peers than there are other
//     validators logs an ERROR; when the entries carry validator indices
//     (--consensus.member-peers "<index>=<peer id>"), it names the
//     validator indices that have no entry;
//   - at run time, a refused non-member is sampled (at most one decode and
//     one signature check per peer per staleMemberSampleEvery). When what
//     it sends is a validator's own signed Vote, CommitVote, Timeout or
//     NewView that verifies, and that keeps up for more than
//     staleMemberViews views, an ERROR names the peer and the validator.
//     Proposals are not counted: a Rotor relay forwards other validators'
//     proposals, so they do not tie a peer to their signer.

package hotstuff

import (
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

const (
	staleMemberSampleEvery = 10 * time.Second
	staleMemberViews       = 10
	staleMemberLogEvery    = time.Minute
	staleMemberPeersMax    = 256
)

// staleMemberListMsg is the run-time error line.
const staleMemberListMsg = "consensus member list is stale: a validator's peer is refused as a non-member on direct streams"

// staleMemberStartMsg is the start-up error line.
const staleMemberStartMsg = "consensus member list names fewer peers than there are other validators"

// staleMemberErrorLog is the logger for both lines (tests swap it).
var staleMemberErrorLog = func(msg string, ctx ...interface{}) { memberGateErrorLog(msg, ctx...) }

type staleMemberPeer struct {
	lastSample time.Time
	known      bool
	validator  ValidatorIndex
	firstView  ViewNumber
	lastView   ViewNumber
	lastLog    time.Time
}

// staleMemberDetector tracks refused non-members that send a validator's
// own signed messages. The zero value is ready.
type staleMemberDetector struct {
	mu    sync.Mutex
	peers map[peer.ID]*staleMemberPeer
	now   func() time.Time // nil: time.Now (tests drive it)
}

func (d *staleMemberDetector) clock() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

// due reports whether pid may be sampled now, and marks it sampled.
func (d *staleMemberDetector) due(pid peer.ID, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.peers == nil {
		d.peers = make(map[peer.ID]*staleMemberPeer)
	}
	p := d.peers[pid]
	if p == nil {
		if len(d.peers) >= staleMemberPeersMax {
			for id, q := range d.peers {
				if now.Sub(q.lastSample) >= 2*staleMemberSampleEvery {
					delete(d.peers, id)
				}
			}
			if len(d.peers) >= staleMemberPeersMax {
				return false
			}
		}
		p = &staleMemberPeer{}
		d.peers[pid] = p
	} else if now.Sub(p.lastSample) < staleMemberSampleEvery {
		return false
	}
	p.lastSample = now
	return true
}

// record notes that pid sent validator idx's own verified message for view
// and reports whether it logged the error line.
func (d *staleMemberDetector) record(pid peer.ID, idx ValidatorIndex, view ViewNumber, now time.Time, via string) bool {
	d.mu.Lock()
	p := d.peers[pid]
	if p == nil {
		d.mu.Unlock()
		return false
	}
	if !p.known || p.validator != idx || view < p.firstView {
		p.known, p.validator, p.firstView, p.lastView = true, idx, view, view
	} else if view > p.lastView {
		p.lastView = view
	}
	fire := p.lastView-p.firstView > staleMemberViews &&
		(p.lastLog.IsZero() || now.Sub(p.lastLog) >= staleMemberLogEvery)
	first, last := p.firstView, p.lastView
	if fire {
		p.lastLog = now
	}
	d.mu.Unlock()
	if fire {
		mxGateStaleMemberList.Inc()
		staleMemberErrorLog(staleMemberListMsg, "peer", pid, "validator", idx,
			"fromView", first, "toView", last, "via", via, "flag", "--consensus.member-peers")
	}
	return fire
}

// staleMemberSender is the signer of a message that its signer sends
// itself (not one a relay forwards).
func staleMemberSender(msg *ConsensusMsg) (ValidatorIndex, bool) {
	switch p := msg.Payload.(type) {
	case *Vote:
		return p.Voter, true
	case *CommitVote:
		return p.Voter, true
	case *TimeoutMessage:
		return p.Sender, true
	case *NewViewMsg:
		return p.Leader, true
	}
	return 0, false
}

// checkRefusedValidator samples a direct-stream input refused because from
// is not a member: when it is a validator's own message that verifies, the
// detector counts it (see the file comment). decode is called at most once
// per peer per staleMemberSampleEvery.
func (s *Service) checkRefusedValidator(from peer.ID, via string, decode func() (*ConsensusMsg, error)) {
	if !s.memberGate.enabled() || s.engine == nil {
		return
	}
	now := s.staleMembers.clock()
	if !s.staleMembers.due(from, now) {
		return
	}
	ce := s.engine.Engine()
	if ce == nil {
		return
	}
	vs := ce.p1SetHint.Load()
	if vs == nil {
		vs = ce.CurrentValidatorSet()
	}
	msg, err := decode()
	if err != nil || msg == nil || vs == nil {
		return
	}
	idx, ok := staleMemberSender(msg)
	if !ok || !staleMemberSignatureOK(ce, msg, vs) {
		return
	}
	s.staleMembers.record(from, idx, messageView(*msg), now, via)
}

// staleMemberSignatureOK checks the signer's own signature of a message
// staleMemberSender accepts (the carried certificates are not needed to tie
// the peer to the signer).
func staleMemberSignatureOK(ce *ConsensusEngine, msg *ConsensusMsg, vs *ValidatorSet) bool {
	var signer ValidatorIndex
	var signature, signed []byte
	switch p := msg.Payload.(type) {
	case *Vote:
		signer, signature, signed = p.Voter, p.Signature, ce.voteSigningMessage(p.View, p.BlockHash)
	case *CommitVote:
		signer, signature, signed = p.Voter, p.Signature, ce.commitSigningMessage(p.View, p.BlockHash)
	case *TimeoutMessage:
		signer, signature, signed = p.Sender, p.Signature, ce.timeoutSigningMessage(p.View)
	case *NewViewMsg:
		signer, signature, signed = p.Leader, p.Signature, ce.newViewSigningMessage(p.View)
	default:
		return false
	}
	pk, err := vs.GetPublicKey(signer)
	return err == nil && VerifyBLSSignature(signature, pk, signed)
}

// reportMemberListSize logs staleMemberStartMsg when the gate is on and
// names fewer peers (this node excluded) than there are other validators.
// When the entries carry validator indices (g.indexes), the line names the
// indices other than self that have no entry.
func reportMemberListSize(g *memberGate, validators int, self ValidatorIndex) bool {
	if !g.enabled() || validators <= 1 {
		return false
	}
	others := 0
	for id := range g.members {
		if id != g.self {
			others++
		}
	}
	var missing []int
	if len(g.indexes) > 0 {
		have := make(map[int]bool, len(g.indexes))
		for _, i := range g.indexes {
			have[i] = true
		}
		for i := 0; i < validators; i++ {
			if i != int(self) && !have[i] {
				missing = append(missing, i)
			}
		}
	}
	if others >= validators-1 && len(missing) == 0 {
		return false
	}
	mxGateStaleMemberList.Inc()
	ctx := []interface{}{"members", others, "otherValidators", validators - 1}
	if len(missing) > 0 {
		ctx = append(ctx, "noEntryForValidators", missing)
	}
	staleMemberErrorLog(staleMemberStartMsg, append(ctx, "flag", "--consensus.member-peers")...)
	return true
}
