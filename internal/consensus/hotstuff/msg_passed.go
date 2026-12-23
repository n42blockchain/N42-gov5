// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"slices"
	"sync"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// passedMessages remembers which messages were given to the engine and which
// were passed on to other peers, by what they say (type, sender, view, block
// hash) and not by their bytes: the certificates a message carries are outside
// the sender's signature, so its bytes do not name it.
//
// Only a message that was checked completely may be noted. Each sender has
// its own bounded record, oldest out first, so that a member that signs many
// messages can push out nothing but its own, and no view that a message
// claims decides what is forgotten.
type passedMessages struct {
	mu      sync.Mutex
	senders map[ValidatorIndex]*passedBySender
}

const (
	// passedPerSender covers three messages in each of some 80 views.
	passedPerSender = 256
	// passedHashes: the second block hash of one sender, view and type is
	// evidence against the sender; a third adds nothing.
	passedHashes = 2
	// passedCopies is how often one signed NewView or Timeout is passed on, and
	// given to the engine, each time with a higher good certificate of its own
	// (the TC of a NewView, the high QC of a Timeout) than before. The
	// certificate is outside the signature, so a copy with an older true one
	// may come first; it must not keep the genuine one out. An unchanged
	// Timeout is passed on again every passedAgain without counting here
	// (msg_repeat.go).
	passedCopies = 3
	// passedJustifies is the same for a Proposal. There "higher" says nothing:
	// only the justify the block was built on fits, and a copy with another
	// true one, lower or higher, may come first. So each justify counts. Once
	// these are used up, this node's engine still takes one higher than all
	// before it: its lock may be behind, and it raises the lock with each.
	passedJustifies = 4
	// passedAgain: a copy this long after the last one reaches the engine
	// once more. A member repeats its Timeout while a view stands, and the
	// engine may have had to discard the first one (a view too far ahead).
	// It is the time gossipsub itself remembers a message.
	passedAgain = 30 * time.Second
	// passedNoSender is the record of PrepareQC and Decide. It lies outside
	// every validator set.
	passedNoSender = ^ValidatorIndex(0)
)

type passedKey struct {
	typ  ConsensusMsgType
	view ViewNumber
}

type passedBySender struct {
	have  map[passedKey][]passedMessage
	order []passedKey
}

// passedMessage holds the views of the highest certificates that came with
// the message and were good. A view stands for its certificate: two true ones
// of one view and different blocks need more than f false signers.
type passedMessage struct {
	hash    types.Hash
	own     ViewNumber // the certificate the message stands on
	ownSent ViewNumber // the same, of the copies passed on
	risen   int        // times the engine got a copy because own rose
	qc, tc  ViewNumber // those that only ride along

	justifies []passedJustify // of a Proposal, instead of own, ownSent and risen
	sent      int             // times passed on to other peers with something new
	sentAt    time.Time       // last passed on, by any road; at first, when it came
	at        time.Time       // last given to the engine
}

// passedJustify is one justify QC a Proposal came with, not below the lock.
type passedJustify struct {
	view ViewNumber
	hash types.Hash
	sent bool // a copy with it was passed on
}

func (m *passedMessage) justify(n messageName) int {
	return slices.IndexFunc(m.justifies, func(j passedJustify) bool { return j.view == n.own && j.hash == n.ownHash })
}

// messageName is what a message says, with the views its certificates claim,
// as in passedMessage.
type messageName struct {
	passedKey
	sender      ValidatorIndex
	hash        types.Hash
	own, qc, tc ViewNumber
	ownHash     types.Hash // the block of own, set where own is a QC
}

func nameOf(msg *ConsensusMsg) messageName {
	n := messageName{passedKey: passedKey{typ: msg.Type, view: messageView(*msg)}, sender: passedNoSender}
	if i, ok := messageSenderIndex(msg); ok {
		n.sender = i
	}
	if qc := extractQCFromMessage(msg); qc != nil {
		n.own, n.ownHash = qc.View, qc.BlockHash
	}
	if tc := extractHighTCFromMessage(msg); tc != nil {
		n.tc = tc.View
		n.qc = tc.HighQC.View
	}
	switch p := msg.Payload.(type) {
	case *Proposal:
		n.hash = p.BlockHash
		if p.PrepareQC != nil {
			n.qc = p.PrepareQC.View
		}
	case *Vote:
		n.hash = p.BlockHash
	case *CommitVote:
		n.hash = p.BlockHash
	case *PrepareQCMsg:
		n.hash = p.BlockHash
	case *Decide:
		n.hash = p.BlockHash
	case *NewViewMsg:
		n.own, n.qc = p.TimeoutCert.View, p.TimeoutCert.HighQC.View
	}
	return n
}

// A nil record knows nothing, so every message is new to it (see
// newCheckBudget).
func newPassedMessages() *passedMessages {
	return &passedMessages{senders: make(map[ValidatorIndex]*passedBySender)}
}

func (p *passedMessages) entriesLocked(n messageName) []passedMessage {
	if s := p.senders[n.sender]; s != nil {
		return s.have[n.passedKey]
	}
	return nil
}

// empty reports whether nothing has been recorded.
func (p *passedMessages) empty() bool {
	if p == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.senders) == 0
}

// rises reports whether a copy named n is worth something to the engine, or to
// other peers, for the certificate it stands on, which must not be below this
// node's lock: a Proposal with a justify not seen with it, another message
// with a higher certificate than all copies before it.
func (m *passedMessage) rises(n messageName, lock ViewNumber) (engine, others bool) {
	own := n.own
	if n.typ == MsgProposal {
		if i := m.justify(n); i >= 0 {
			return false, !m.justifies[i].sent
		}
		place := own >= lock && len(m.justifies) < passedJustifies
		return place || own >= lock && own > m.own, place || m.sent == 0
	}
	return own > m.own && own >= lock && m.risen < passedCopies-1,
		m.sent == 0 || own > m.ownSent && own >= lock && m.sent < passedCopies
}

// noteJustify records the justify of a Proposal, sent when this copy is passed
// on. One below the lock takes no place.
func (m *passedMessage) noteJustify(n messageName, lock ViewNumber, sent bool) {
	if n.typ != MsgProposal {
		return
	}
	if i := m.justify(n); i >= 0 {
		m.justifies[i].sent = m.justifies[i].sent || sent
	} else if place := len(m.justifies) < passedJustifies; n.own >= lock && (place || n.own > m.own) {
		m.justifies = append(m.justifies, passedJustify{n.own, n.ownHash, sent || !place})
	}
}

// known reports whether n needs no look at its signature or certificates: the
// same message was passed on and claims nothing higher that counts, or the
// sender is already known to have signed two block hashes. lock is the view of
// this node's lock.
func (p *passedMessages) known(n messageName, lock ViewNumber, now time.Time) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	entries := p.entriesLocked(n)
	for _, m := range entries {
		if m.hash == n.hash {
			engine, others := m.rises(n, lock)
			return !engine && !others && n.qc <= m.qc && n.tc <= m.tc && now.Sub(m.at) < passedAgain &&
				(n.typ != MsgTimeout || now.Sub(m.sentAt) < passedAgain)
		}
	}
	return len(entries) >= passedHashes
}

// passedResult is what is to be done with a message that was checked.
type passedResult struct {
	engine  bool // it brings the engine something new
	forward bool // gossip passes it on
	repeat  bool // an unchanged Timeout whose turn has come: passed on by request
}

// note records a message whose signature and certificates are good; n names it
// as it is after the check, without the certificates taken off. gossip is
// false for a message from a direct stream, which leaves the gossip copy free
// to be passed on.
func (p *passedMessages) note(n messageName, lock ViewNumber, gossip bool, now time.Time) (r passedResult) {
	if p == nil {
		return passedResult{engine: true, forward: gossip}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.senders[n.sender]
	if s == nil {
		s = &passedBySender{have: make(map[passedKey][]passedMessage)}
		p.senders[n.sender] = s
	}
	entries := s.have[n.passedKey]
	for i := range entries {
		m := &entries[i]
		if m.hash != n.hash {
			continue
		}
		rises, fresh := m.rises(n, lock)
		r.engine = rises || n.qc > m.qc || n.tc > m.tc || now.Sub(m.at) >= passedAgain
		r.forward = gossip && fresh
		r.repeat = !r.forward && n.typ == MsgTimeout && now.Sub(m.sentAt) >= passedAgain
		if rises {
			m.risen++
		}
		m.noteJustify(n, lock, r.forward)
		m.own, m.qc, m.tc = max(m.own, n.own), max(m.qc, n.qc), max(m.tc, n.tc)
		if r.forward {
			m.sent++
			m.ownSent = max(m.ownSent, n.own)
		}
		if r.forward || r.repeat {
			m.sentAt = now
		}
		if r.engine {
			m.at = now
		}
		return r
	}
	if len(entries) >= passedHashes {
		return passedResult{}
	}
	if len(entries) == 0 {
		if len(s.order) >= passedPerSender {
			delete(s.have, s.order[0])
			s.order = append(s.order[:0], s.order[1:]...)
		}
		s.order = append(s.order, n.passedKey)
	}
	m := passedMessage{hash: n.hash, own: n.own, qc: n.qc, tc: n.tc, at: now, sentAt: now}
	if gossip {
		m.sent, m.ownSent = 1, n.own
	}
	m.noteJustify(n, lock, gossip)
	s.have[n.passedKey] = append(entries, m)
	return passedResult{engine: true, forward: gossip}
}

// missed takes back that the engine was given n, so that another copy reaches
// it without waiting passedAgain.
func (p *passedMessages) missed(n messageName) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	entries := p.entriesLocked(n)
	for i := range entries {
		if entries[i].hash == n.hash {
			entries[i].at = time.Time{}
		}
	}
}
