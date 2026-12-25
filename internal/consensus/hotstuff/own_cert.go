// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A certificate with this member's key among its signers.
//
// A verified certificate of either round, or a TC, shows a vote, a commit vote or a Timeout
// of each of its signers. If this member's key is one of them, and the view is above all
// that this directory knows it signed, the certificate counts like the message itself
// (own_heard.go). At or below that it shows nothing new. The record is written before a
// signature leaves, so a certificate that this member had a part in shows nothing either.

package hotstuff

import (
	"errors"
	"sync"

	"github.com/n42blockchain/N42/common/types"
)

const (
	ownVoteInCertKind       = "vote in a certificate"
	ownCommitVoteInCertKind = "commit vote in a certificate"
	ownTimeoutInCertKind    = "Timeout in a certificate"
)

// ownCerts keeps the highest certificate with the own bit until the engine looks at it.
// Certificates are verified with and without the engine's lock.
type ownCerts struct {
	mu  sync.Mutex
	top *ownSigned
	// index is the place of the own key in vs.
	vs    *ValidatorSet
	index int
	// restored is the highest view of the lock and the commit of the record at the start.
	// Guarded by e.mu.
	restored ViewNumber
}

// noteOwnCert keeps a certificate that was verified against vs if this member signed it.
// The own key is looked up in that set. message makes the bytes for the note.
func (e *ConsensusEngine) noteOwnCert(kind string, view ViewNumber, block types.Hash, signers []bool, vs *ValidatorSet, message func() *ConsensusMsg) {
	if e.p1SetHint.Load() == nil || e.secretKey == nil {
		return
	}
	c := &e.ownCerts
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.vs != vs {
		c.vs, c.index = vs, vs.IndexOfPublicKey(e.secretKey.PublicKey())
	}
	if c.index < 0 || c.index >= len(signers) || !signers[c.index] || c.top != nil && c.top.view >= view {
		return
	}
	msg := message() // a copy: the caller goes on with the certificate
	c.top = &ownSigned{kind: kind, view: view, block: block, message: func() []byte {
		raw, err := EncodeConsensusMsg(msg)
		if err != nil {
			return nil
		}
		return raw
	}}
}

func (e *ConsensusEngine) noteOwnQC(kind string, qc *QuorumCertificate, vs *ValidatorSet) {
	e.noteOwnCert(kind, qc.View, qc.BlockHash, qc.Signers, vs, func() *ConsensusMsg {
		if kind == ownCommitVoteInCertKind {
			return &ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: qc.View, BlockHash: qc.BlockHash, CommitQC: qc.Clone()}}
		}
		return &ConsensusMsg{Type: MsgPrepareQC, Payload: &PrepareQCMsg{View: qc.View, BlockHash: qc.BlockHash, QC: qc.Clone()}}
	})
}

func (e *ConsensusEngine) noteOwnTC(tc *TimeoutCertificate, vs *ValidatorSet) {
	e.noteOwnCert(ownTimeoutInCertKind, tc.View, types.Hash{}, tc.Signers, vs, func() *ConsensusMsg {
		// Only the TC in it counts.
		return &ConsensusMsg{Type: MsgNewView, Payload: &NewViewMsg{View: tc.View + 1, TimeoutCert: tc.Clone(), Signature: make([]byte, 96)}}
	})
}

// takeOwnCertLocked looks at the certificate kept. It runs at every event, before a view is
// written as signed, and before each signature. Without a floor, one that is not above the
// certificates of the record is kept until there is one: it is on disk already, and the
// output of a replay stays as it is. Caller must hold e.mu.
func (e *ConsensusEngine) takeOwnCertLocked() {
	c := &e.ownCerts
	c.mu.Lock()
	m := c.top
	if m != nil && m.view <= c.restored && e.silentLocked() && !e.hasFloorLocked() {
		m = nil
	} else {
		c.top = nil
	}
	c.mu.Unlock()
	if m == nil {
		return
	}
	if verdict, _ := e.judgeOwnLocked(*m); verdict == ownElsewhere {
		e.takeOwnLocked(*m)
	}
}

// silencedByOwnCertLocked is takeOwnCertLocked for a step that would write a signature
// into the record. It reports whether the member stopped signing by it. Caller must hold
// e.mu.
func (e *ConsensusEngine) silencedByOwnCertLocked() bool {
	silent := e.silentLocked()
	e.takeOwnCertLocked()
	return !silent && e.silentLocked()
}

// verifyOwnCertNote checks the certificate of a note from the halt file. Caller must hold
// e.mu.
func (e *ConsensusEngine) verifyOwnCertNote(o *ownHeard, msg *ConsensusMsg) error {
	var view ViewNumber
	var block types.Hash
	var signers []bool
	var err error
	switch p := msg.Payload.(type) {
	case *Decide:
		view, block, signers = p.CommitQC.View, p.CommitQC.BlockHash, p.CommitQC.Signers
		err = e.verifyCommitQCWithSet(&p.CommitQC, e.p1Set)
	case *PrepareQCMsg:
		view, block, signers = p.QC.View, p.QC.BlockHash, p.QC.Signers
		err = e.verifyQCWithSet(&p.QC, e.p1Set)
	case *NewViewMsg:
		view, signers = p.TimeoutCert.View, p.TimeoutCert.Signers
		err = e.verifyTCWithSet(&p.TimeoutCert, e.p1Set)
	default:
		err = errors.New("it is no certificate")
	}
	if err != nil {
		return err
	}
	if i := e.p1Set.IndexOfPublicKey(e.secretKey.PublicKey()); i < 0 || !signers[i] || view != o.View || block != o.Block {
		return errors.New("it is not of the certificate beside it, or that is not this member's")
	}
	return nil
}

// inCert reports whether the note is of a certificate, not of a message.
func (o *ownHeard) inCert() bool {
	return o.Kind == ownVoteInCertKind || o.Kind == ownCommitVoteInCertKind || o.Kind == ownTimeoutInCertKind
}
