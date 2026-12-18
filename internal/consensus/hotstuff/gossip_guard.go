// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// PROTOTYPE (branch perf/gossip-verify-proto, not for merge): verify before
// forward on the consensus topic, part (b) of
// docs/design/consensus-gossip-verify-before-forward.md section 10. Active
// only when the P2P service reports ConsensusGossipGuardEnabled (the
// --p2p.consensus-gossip-guard switch, internal/p2p/consensus_gossip_guard.go);
// otherwise the validator is exactly main's.
//
// With the guard on, the consensus topic validator is registered inline
// (pubsub.WithValidatorInline) and, for a relayed message that passed the
// existing decode, field and age checks:
//
//  1. a view more than guardForwardAhead views ahead of this node is not
//     forwarded; inside FutureViewWindow it is still handed to the engine;
//  2. the first copy of each (type, view, signer) that verifies is the only
//     one forwarded; a later copy with the same key is Ignored before any BLS
//     work and not delivered (the engine already has this signer's message
//     for that view);
//  3. the signer's BLS signature over its signing root, against the
//     profile-1 set, must verify; otherwise Ignore (release 1: never Reject);
//  4. every carried certificate (JustifyQC, PrepareQC, HighQC, HighTC, the
//     NewView TC and its HighQC, PrepareQCMsg's QC, Decide's CommitQC) must
//     verify through the engine's certificate cache. A valid signature with
//     an invalid certificate is delivered locally and not forwarded (section
//     6 item 2), and does not take the key, so the honest copy still is.
//
// pubsub v0.19 has no "deliver locally, do not forward" verdict: Ignore
// withholds both. The nearest thing, used here, is the existing late path:
// Ignore, and hand the decoded message to the engine through the
// lateGossip channel (processConsensusMsg, the handler's entry point).
//
// Not done (section 8, carried-certificate precedence): a later copy with a
// higher carried certificate is not forwarded.

package hotstuff

import (
	"sync"
	"sync/atomic"
	"time"
)

// guardForwardAhead is how many views ahead of this node a relayed message
// may be and still be forwarded.
const guardForwardAhead = 2

// guardCertOnlySigner is the key's signer slot for certificate-only
// messages (PrepareQCMsg, Decide).
const guardCertOnlySigner = ^uint32(0)

type guardKey struct {
	typ    ConsensusMsgType
	view   ViewNumber
	signer uint32
}

type guardVerdict uint8

const (
	guardForward   guardVerdict = iota // Accept: forward and deliver
	guardDrop                          // Ignore: neither forward nor deliver
	guardLocalOnly                     // Ignore, delivered to the engine via the late path
)

// gossipGuard is the hotstuff side of the prototype guard.
type gossipGuard struct {
	mu        sync.Mutex
	forwarded map[guardKey]struct{}
	floor     ViewNumber // keys below it were pruned

	// Counters (test and diagnostics).
	validateNs   atomic.Int64  // wall time in the validator, guard on
	validated    atomic.Uint64 // relayed messages through the guard
	blsVerified  atomic.Uint64 // individual signatures verified
	blsNs        atomic.Int64  // time in individual signature verification
	certNs       atomic.Int64  // time in carried certificate verification
	forward      atomic.Uint64
	badSig       atomic.Uint64
	badCert      atomic.Uint64
	dupKey       atomic.Uint64
	farFuture    atomic.Uint64
	unknownSet   atomic.Uint64
	localHandoff atomic.Uint64 // handed to the engine via the late path
	lateFull     atomic.Uint64 // late path full, dropped
}

func newGossipGuard() *gossipGuard {
	return &gossipGuard{forwarded: make(map[guardKey]struct{})}
}

// gossipGuardStats is a snapshot of the counters.
type gossipGuardStats struct {
	Validated, BLSVerified, Forward, BadSig, BadCert, DupKey, FarFuture, UnknownSet, LocalHandoff, LateFull uint64
	ValidateTime, BLSTime, CertTime                                                                         time.Duration
}

func (g *gossipGuard) stats() gossipGuardStats {
	return gossipGuardStats{
		Validated: g.validated.Load(), BLSVerified: g.blsVerified.Load(), Forward: g.forward.Load(),
		BadSig: g.badSig.Load(), BadCert: g.badCert.Load(), DupKey: g.dupKey.Load(), FarFuture: g.farFuture.Load(),
		UnknownSet: g.unknownSet.Load(), LocalHandoff: g.localHandoff.Load(), LateFull: g.lateFull.Load(),
		ValidateTime: time.Duration(g.validateNs.Load()), BLSTime: time.Duration(g.blsNs.Load()),
		CertTime: time.Duration(g.certNs.Load()),
	}
}

func (g *gossipGuard) seen(k guardKey) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.forwarded[k]
	return ok
}

// take records k as forwarded; false when another copy took it first.
// Keys more than lateVoteWindow views below current are pruned.
func (g *gossipGuard) take(k guardKey, current ViewNumber) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.forwarded[k]; ok {
		return false
	}
	g.forwarded[k] = struct{}{}
	if current > lateVoteWindow+1 {
		if floor := current - lateVoteWindow - 1; floor > g.floor {
			g.floor = floor
			for old := range g.forwarded {
				if old.view < floor {
					delete(g.forwarded, old)
				}
			}
		}
	}
	return true
}

// gossipGuardKey is the one-copy key of msg and its signer's signature and
// signing message (nil for certificate-only messages).
func gossipGuardKey(ce *ConsensusEngine, msg *ConsensusMsg) (guardKey, ValidatorIndex, []byte, []byte) {
	k := guardKey{typ: msg.Type, view: messageView(*msg), signer: guardCertOnlySigner}
	switch p := msg.Payload.(type) {
	case *Proposal:
		k.signer = uint32(p.Proposer)
		return k, p.Proposer, p.Signature, ce.proposalSigningMessage(p.View, p.BlockHash)
	case *Vote:
		k.signer = uint32(p.Voter)
		return k, p.Voter, p.Signature, ce.voteSigningMessage(p.View, p.BlockHash)
	case *CommitVote:
		k.signer = uint32(p.Voter)
		return k, p.Voter, p.Signature, ce.commitSigningMessage(p.View, p.BlockHash)
	case *TimeoutMessage:
		k.signer = uint32(p.Sender)
		return k, p.Sender, p.Signature, ce.timeoutSigningMessage(p.View)
	case *NewViewMsg:
		k.signer = uint32(p.Leader)
		return k, p.Leader, p.Signature, ce.newViewSigningMessage(p.View)
	}
	return k, 0, nil, nil
}

// verifyCarriedCerts verifies every certificate msg carries against vs.
func verifyCarriedCerts(ce *ConsensusEngine, msg *ConsensusMsg, vs *ValidatorSet) error {
	qc := func(q *QuorumCertificate) error {
		if q == nil || q.View == 0 {
			return nil
		}
		return ce.verifyQCAnyDomainWithSet(q, vs)
	}
	tc := func(t *TimeoutCertificate) error {
		if t == nil || t.View == 0 {
			return nil
		}
		if err := ce.verifyTCWithSet(t, vs); err != nil {
			return err
		}
		return qc(&t.HighQC)
	}
	switch p := msg.Payload.(type) {
	case *Proposal:
		if err := qc(&p.JustifyQC); err != nil {
			return err
		}
		return qc(p.PrepareQC)
	case *Vote:
		return tc(p.HighTC)
	case *CommitVote:
		return tc(p.HighTC)
	case *TimeoutMessage:
		if err := qc(&p.HighQC); err != nil {
			return err
		}
		return tc(p.HighTC)
	case *NewViewMsg:
		return tc(&p.TimeoutCert)
	case *PrepareQCMsg:
		return qc(&p.QC)
	case *Decide:
		return qc(&p.CommitQC)
	}
	return nil
}

// verdict runs rules 1-4 on a relayed, field-checked, non-stale message.
func (g *gossipGuard) verdict(ce *ConsensusEngine, msg *ConsensusMsg) guardVerdict {
	g.validated.Add(1)
	current := ViewNumber(ce.viewHint.Load())
	view := messageView(*msg)
	if current != 0 && view > current+guardForwardAhead && msg.Type != MsgDecide {
		g.farFuture.Add(1)
		if view <= current+FutureViewWindow {
			return guardLocalOnly
		}
		return guardDrop
	}
	k, signer, sig, signing := gossipGuardKey(ce, msg)
	if g.seen(k) {
		g.dupKey.Add(1)
		return guardDrop
	}
	vs := ce.p1SetHint.Load()
	if vs == nil {
		g.unknownSet.Add(1)
		return guardLocalOnly
	}
	if signing != nil {
		t0 := time.Now()
		pk, err := vs.GetPublicKey(signer)
		ok := err == nil && pk != nil && VerifyBLSSignature(sig, pk, signing)
		g.blsNs.Add(int64(time.Since(t0)))
		g.blsVerified.Add(1)
		if !ok {
			g.badSig.Add(1)
			return guardDrop
		}
	}
	t1 := time.Now()
	err := verifyCarriedCerts(ce, msg, vs)
	g.certNs.Add(int64(time.Since(t1)))
	if err != nil {
		g.badCert.Add(1)
		return guardLocalOnly
	}
	if !g.take(k, current) {
		g.dupKey.Add(1)
		return guardDrop
	}
	g.forward.Add(1)
	return guardForward
}

// gossipGuardOn reports whether the P2P layer runs the prototype guard.
func gossipGuardOn(p any) bool {
	g, ok := p.(interface{ ConsensusGossipGuardEnabled() bool })
	return ok && g.ConsensusGossipGuardEnabled()
}
