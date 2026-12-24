// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"fmt"
)

// Kinds of checks in the store of good ones (goodKey).
const (
	goodSender   byte = 1
	falseBytes   byte = 0xff // the whole bytes of a false message (checkBudget.lies)
	falseRequest byte = 0xfe // the same for the envelope of a request (arrival.name)
)

// signedBy is what a consensus message says about its sender.
type signedBy struct {
	view   ViewNumber
	signer ValidatorIndex
	sig    []byte
	bytes  []byte // the signing bytes, in this chain's domain
}

// senderOf reads the sender out of a message and checks what needs no key:
// the view is within the bound (non-zero, not 2^64-1) and there is a
// signature. It reads no state that changes after the start of the engine,
// so e.mu is not needed.
func (e *ConsensusEngine) senderOf(msg *ConsensusMsg) (signedBy, error) {
	var from signedBy
	var signed func() []byte
	switch p := msg.Payload.(type) {
	case *Vote:
		from = signedBy{view: p.View, signer: p.Voter, sig: p.Signature}
		signed = func() []byte { return e.voteSigningMessage(p.View, p.BlockHash) }
	case *CommitVote:
		from = signedBy{view: p.View, signer: p.Voter, sig: p.Signature}
		signed = func() []byte { return e.commitSigningMessage(p.View, p.BlockHash) }
	case *TimeoutMessage:
		from = signedBy{view: p.View, signer: p.Sender, sig: p.Signature}
		signed = func() []byte { return e.timeoutSigningMessage(p.View) }
	case *Proposal:
		from = signedBy{view: p.View, signer: p.Proposer, sig: p.Signature}
		signed = func() []byte { return e.proposalSigningMessage(p.View, p.BlockHash) }
	case *NewViewMsg:
		from = signedBy{view: p.View, signer: p.Leader, sig: p.Signature}
		signed = func() []byte { return e.newViewSigningMessage(p.View) }
	default:
		return from, errNoSender
	}
	if from.view == 0 || !certViewValid(from.view) {
		return from, fmt.Errorf("message view %d out of bounds", from.view)
	}
	if len(from.sig) == 0 {
		return from, errors.New("message unsigned")
	}
	from.bytes = signed()
	return from, nil
}

// verifySenderIn checks the signature against the sender's key in each of
// sets. A signature that verified before is not checked again: the name of a
// good check holds the key, so an entry made under one set says nothing about
// another.
func (e *ConsensusEngine) verifySenderIn(from signedBy, sets []*ValidatorSet) error {
	member := false
	for _, vs := range sets {
		pk, err := vs.GetPublicKey(from.signer)
		if err != nil {
			continue
		}
		member = true
		key := goodKey(goodSender, pk.Marshal(), from.bytes, from.sig)
		if e.good.has(key) {
			return nil
		}
		if VerifyBLSSignature(from.sig, pk, from.bytes) {
			e.good.add(key)
			return nil
		}
	}
	if !member {
		return fmt.Errorf("sender %d is not a member", from.signer)
	}
	return &InvalidSignatureError{View: from.view, ValidatorIndex: from.signer}
}

// verifySenderEarly is verifySender for a message the engine has not seen
// yet. It takes no engine lock. Profile 1 only: elsewhere the set depends on
// the epoch, which e.mu guards; known is then false and nothing was checked.
func (e *ConsensusEngine) verifySenderEarly(msg *ConsensusMsg) (known bool, err error) {
	set := e.p1SetHint.Load()
	if set == nil {
		return false, nil
	}
	from, err := e.senderOf(msg)
	if err != nil {
		return true, err
	}
	return true, e.verifySenderIn(from, []*ValidatorSet{set})
}

// earlyVerdict is what checkMessageEarly found.
type earlyVerdict struct {
	// refuse is set when the message must not be used or passed on: its
	// sender's signature or a certificate it stands on is false.
	refuse error
	// loose is set when only a certificate that rides along (HighTC, the
	// PrepareQC of the view before in a Proposal) is false. It was taken off
	// the message, which counts without it.
	loose error
}

// failed reports whether the deliverer owes the time of this check.
func (v earlyVerdict) failed() bool { return v.refuse != nil || v.loose != nil }

// checkMessageEarly checks a message completely before the engine sees it and
// without e.mu: the sender's signature first, and a certificate only when the
// signature holds, so that nobody but a member can make this node check one.
// PrepareQC and Decide name no sender; their certificate is all they have.
//
// A certificate that verified is in the engine's cache afterwards. Profile 1
// only, as verifySenderEarly; known is false elsewhere.
func (e *ConsensusEngine) checkMessageEarly(msg *ConsensusMsg) (known bool, v earlyVerdict) {
	set := e.p1SetHint.Load()
	if set == nil {
		return false, v
	}
	if _, err := e.verifySenderEarly(msg); err != nil && !errors.Is(err, errNoSender) {
		v.refuse = err
		return true, v
	}
	switch p := msg.Payload.(type) {
	case *Proposal:
		if v.refuse = e.verifyEmbeddedQC(&p.JustifyQC); v.refuse == nil && p.PrepareQC != nil {
			if v.loose = e.verifyQCWithSet(p.PrepareQC, set); v.loose != nil {
				p.PrepareQC = nil
			}
		}
	case *PrepareQCMsg:
		v.refuse = e.verifyQCWithSet(&p.QC, set)
	case *Decide:
		v.refuse = e.verifyCommitQCWithSet(&p.CommitQC, set)
	case *NewViewMsg:
		v.refuse = e.verifySyncInfoTC(&p.TimeoutCert)
	case *Vote:
		v.loose = e.dropFalseHighTC(&p.HighTC)
	case *CommitVote:
		v.loose = e.dropFalseHighTC(&p.HighTC)
	case *TimeoutMessage:
		if v.refuse = e.verifyEmbeddedQC(&p.HighQC); v.refuse == nil {
			v.loose = e.dropFalseHighTC(&p.HighTC)
		}
	}
	return true, v
}

// dropFalseHighTC takes a HighTC that does not verify off its message.
func (e *ConsensusEngine) dropFalseHighTC(tc **TimeoutCertificate) error {
	if *tc == nil {
		return nil
	}
	err := e.verifySyncInfoTC(*tc)
	if err != nil {
		*tc = nil
	}
	return err
}
