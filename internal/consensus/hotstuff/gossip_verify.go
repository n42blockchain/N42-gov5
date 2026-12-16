// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Gossip verify-before-forward (consensus gossip-flood fix, phase 1).
//
// The consensus topic and the H2-v4 Decide topic forward only what
// verifies: a message is Accepted (handed to the engine and forwarded by
// pubsub) when its signer is in the validator set and its BLS signature (or
// its certificate) checks, and Ignored otherwise, whoever relayed it.
//
// The check runs inline in the pubsub validator goroutine: there is no
// queue of our own, so nothing is dropped, deferred or reordered before a
// verdict. On a Profile-1 validator only configured peers can connect at
// all (the connection allowlist, internal/p2p/allowlist.go), so the
// validation path carries what members and the operator's own relays send;
// a flood from anyone else stops at the connection. Relays and followers
// verify the Decide topic the same way, off the validator path.
//
// Ignoring a message marks its pubsub id seen (pubsub validation.go:329
// marks before the user validator runs). The id is
// Keccak256(genesisHash || topic || data)[:20] (internal/p2p/message_id.go,
// installed at internal/p2p/pubsub.go:265), and data carries the signature,
// so a forged copy never shares an honest message's id: the Ignore of a
// forgery cannot poison the honest message.
//
// Failures (undecodable, a field out of range, a signature or certificate
// that does not verify) are counted per delivering peer and logged
// rate-limited. With a member list configured, a non-member past
// gossipFailBurst failures (refilled at gossipFailRate per second) is
// disconnected and denied for the gate's deny period; a member is only
// counted, never cut for what it relayed.

package hotstuff

import (
	"errors"
	"fmt"
)

const (
	// gossipFailBurst / gossipFailRate: the failure budget of a delivering
	// peer (a token bucket). A non-member that exhausts it is cut off.
	gossipFailBurst = 16.0
	gossipFailRate  = 1.0
)

// errGossipBadSignature: a gossiped message whose signature does not verify.
var errGossipBadSignature = errors.New("consensus gossip: signature does not verify")

// verifyGossipMsg checks a decoded consensus message against the profile-1
// genesis set vs before it is forwarded: the signer's BLS signature for an
// individually signed message (Proposal, Vote, CommitVote, Timeout,
// NewView), a Proposal's JustifyQC and PrepareQC, the certificate of a
// PrepareQC message and of a Decide (bound to the message's view and block
// first), a Timeout's HighQC and a NewView's TC (the engine refuses the
// message without them). The SyncInfo HighTC attachment is not part of the
// verdict (verifySyncInfo): pin peers still re-send a TC they never
// verified, so an honest message may carry a bad one. It reads only the immutable signing domain, the
// profile-1 set fixed at InitEngine and the certificate cache, so it runs
// without e.mu.
func (e *ConsensusEngine) verifyGossipMsg(msg *ConsensusMsg, vs *ValidatorSet) error {
	if msg == nil || vs == nil {
		return errors.New("consensus gossip: nothing to verify against")
	}
	sig := func(signer ValidatorIndex, signature, signed []byte) error {
		pk, err := vs.GetPublicKey(signer)
		if err != nil {
			return err
		}
		if !VerifyBLSSignature(signature, pk, signed) {
			return errGossipBadSignature
		}
		return nil
	}
	switch p := msg.Payload.(type) {
	case *Proposal:
		// The certificates are not covered by the proposer's signature: a
		// copy carrying a bad JustifyQC or PrepareQC would otherwise pass
		// and be forwarded everywhere (as checkFutureMsg).
		if err := sig(p.Proposer, p.Signature, e.proposalSigningMessage(p.View, p.BlockHash)); err != nil {
			return err
		}
		if p.JustifyQC.View != 0 {
			if err := e.verifyQCAnyDomainWithSet(&p.JustifyQC, vs); err != nil {
				return err
			}
		}
		if p.PrepareQC != nil {
			return e.verifyQCWithSet(p.PrepareQC, vs)
		}
		return nil
	// A Timeout's HighQC and a NewView's TC are not covered by the signer's
	// signature either (forward_once.go lists the signing roots), and the
	// engine refuses the whole message when they do not verify
	// (timeout.go): checked here, so the one copy forward_once.go lets
	// through is a copy the engine accepts.
	case *Vote:
		return sig(p.Voter, p.Signature, e.voteSigningMessage(p.View, p.BlockHash))
	case *CommitVote:
		return sig(p.Voter, p.Signature, e.commitSigningMessage(p.View, p.BlockHash))
	case *TimeoutMessage:
		if err := sig(p.Sender, p.Signature, e.timeoutSigningMessage(p.View)); err != nil {
			return err
		}
		if p.HighQC.View != 0 {
			return e.verifyQCAnyDomainWithSet(&p.HighQC, vs)
		}
		return nil
	case *NewViewMsg:
		if err := sig(p.Leader, p.Signature, e.newViewSigningMessage(p.View)); err != nil {
			return err
		}
		return e.verifyCarriedTC(&p.TimeoutCert, vs)
	case *PrepareQCMsg:
		if p.QC.View != p.View || p.QC.BlockHash != p.BlockHash {
			return errors.New("consensus gossip: PrepareQC does not match its message")
		}
		return e.certCache.verifyQCCached(&p.QC, vs, e.voteSigningMessage(p.QC.View, p.QC.BlockHash), "QC")
	case *Decide:
		if p.CommitQC.View != p.View || p.CommitQC.BlockHash != p.BlockHash {
			return errors.New("consensus gossip: Decide does not match its CommitQC")
		}
		return e.certCache.verifyQCCached(&p.CommitQC, vs, e.commitSigningMessage(p.View, p.BlockHash), "CommitQC")
	}
	return fmt.Errorf("consensus gossip: no check for %T", msg.Payload)
}

// verifySyncInfo checks the SyncInfo HighTC a Vote, CommitVote or Timeout
// carries (nil when it has none). Not part of the gossip verdict
// (verifyGossipMsg); forward_once.go uses it to tell a copy whose
// attachment verifies from one whose attachment does not.
func (e *ConsensusEngine) verifySyncInfo(msg *ConsensusMsg, vs *ValidatorSet) error {
	switch p := msg.Payload.(type) {
	case *Vote:
		return e.verifyCarriedTC(p.HighTC, vs)
	case *CommitVote:
		return e.verifyCarriedTC(p.HighTC, vs)
	case *TimeoutMessage:
		return e.verifyCarriedTC(p.HighTC, vs)
	}
	return nil
}

// verifyCarriedTC checks a carried TC (nil: none) and the high QC it
// carries in turn, neither covered by the carrier's signature.
func (e *ConsensusEngine) verifyCarriedTC(tc *TimeoutCertificate, vs *ValidatorSet) error {
	if tc == nil {
		return nil
	}
	if err := e.verifyTCWithSet(tc, vs); err != nil {
		return err
	}
	if tc.HighQC.View != 0 {
		return e.verifyQCAnyDomainWithSet(&tc.HighQC, vs)
	}
	return nil
}
