// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Forward once per signed content (consensus gossip-flood fix, phase 1).
//
// A consensus message's signature covers less than the message. The signing
// messages (interop_v4.go H2V4*SigningMessage, types.go for pre-H2-v4):
//
//   - Proposal: (view, blockHash, zero changesHash); JustifyQC, PrepareQC
//     and TxRootHash are not covered;
//   - Vote: (view, blockHash); HighTC is not covered;
//   - CommitVote: (view, blockHash, zero changesHash); HighTC is not covered;
//   - Timeout: (view); HighQC and HighTC are not covered;
//   - NewView: (view); TimeoutCert is not covered;
//   - PrepareQC and Decide carry a certificate and no signature of their
//     own; a certificate of the same (view, block) with another signer
//     bitmap verifies too.
//
// Anyone holding a genuine message can therefore wrap it with other
// certificates: new bytes, a new pubsub id, and the signature still
// verifies. Gossip checks every certificate the engine needs whole (a
// Proposal's JustifyQC and PrepareQC, a Timeout's HighQC, a NewView's TC:
// verifyGossipMsg), so such a copy carries genuine ones; a HighTC is
// SyncInfo and an honest copy may carry a bad one (pin peers), so it is
// checked apart (verifySyncInfo). Without a limit each re-wrapped copy is
// forwarded network-wide and costs every hop a check.
//
// forwardOnce lets one verified message per (kind, view, signer) be
// forwarded; a later copy with another id is Ignored (not forwarded) and is
// handed to the engine only when it carries a higher certificate (whose
// HighTC verifies) than every copy delivered before: the engine may need it
// to sync. A copy's HighTC is checked only when that can matter (the key is
// new, the forwarded copy's HighTC did not verify, or the copy claims a
// higher one), at most forwardAttachChecks times per key after the first.
// Exceptions, each at most once per key:
//
//   - a copy whose HighTC verifies after one whose HighTC did not was
//     forwarded: forwarded too, so a racing copy with a bad attachment
//     cannot hold back the honest one;
//   - a Proposal copy whose TxRootHash differs from the forwarded one: the
//     engine cancels the optional data-availability expectation of a block
//     whose copies disagree (proposal.go), which only works when both copies
//     travel;
//   - this node's own publishes are always forwarded (an honest re-sent
//     Timeout carries a newer HighTC under the same key).
//
// Local only: nothing on the wire changes. An honest re-send under a key
// already forwarded (a Timeout with a newer HighQC or HighTC) is not
// re-forwarded by the hops; it reaches the mesh neighbours of its sender,
// and Timeout re-sends also go point to point (AM42 item 2).

package hotstuff

import (
	"sync"

	"github.com/n42blockchain/N42/common/types"
)

const (
	// forwardOnceMax bounds the table; forwardOnceKeep is how many views
	// either side of the current view survive a prune.
	forwardOnceMax  = 16384
	forwardOnceKeep = 64
	// forwardAttachChecks bounds the HighTC checks per key after the first.
	forwardAttachChecks = 4
)

type forwardKey struct {
	kind   ConsensusMsgType
	view   ViewNumber
	signer ValidatorIndex // none for PrepareQC and Decide
}

type forwardEntry struct {
	qc, tc   ViewNumber // highest carried certificates delivered
	txRoot   types.Hash // Proposal: TxRootHash of the forwarded copy
	txForked bool       // Proposal: a disagreeing copy was forwarded
	attachOK bool       // the forwarded copy's HighTC verified (or none)
	upgraded bool       // a copy with a verified HighTC was forwarded after one without
	checks   int        // HighTC checks after the first copy
}

// forwardOnce is the per-topic table. The zero value is unusable: build it
// with newForwardOnce.
type forwardOnce struct {
	mu sync.Mutex
	m  map[forwardKey]*forwardEntry
}

func newForwardOnce() *forwardOnce {
	return &forwardOnce{m: make(map[forwardKey]*forwardEntry)}
}

// forwardKeyOf names msg's signed content and the views of the
// certificates it carries unsigned.
func forwardKeyOf(msg *ConsensusMsg) (k forwardKey, qc, tc ViewNumber, txRoot types.Hash, ok bool) {
	k.kind = msg.Type
	switch p := msg.Payload.(type) {
	case *Proposal:
		k.view, k.signer, qc, txRoot = p.View, p.Proposer, p.JustifyQC.View, p.TxRootHash
		if p.PrepareQC != nil {
			tc = p.PrepareQC.View
		}
	case *Vote:
		k.view, k.signer = p.View, p.Voter
		if p.HighTC != nil {
			tc = p.HighTC.View
		}
	case *CommitVote:
		k.view, k.signer = p.View, p.Voter
		if p.HighTC != nil {
			tc = p.HighTC.View
		}
	case *TimeoutMessage:
		k.view, k.signer, qc = p.View, p.Sender, p.HighQC.View
		if p.HighTC != nil {
			tc = p.HighTC.View
		}
	case *NewViewMsg:
		k.view, k.signer, tc = p.View, p.Leader, p.TimeoutCert.View
	case *PrepareQCMsg:
		k.view = p.View
	case *Decide:
		k.view = p.View
	default:
		return k, 0, 0, txRoot, false
	}
	return k, qc, tc, txRoot, true
}

// attachVerdict reports whether the SyncInfo HighTC of a verified copy of
// msg counts as verified, running check only when that can matter: the key
// is new, the forwarded copy's did not verify, or this copy claims a
// higher one (at most forwardAttachChecks times per key). A copy that
// claims nothing higher than a verified forwarded one counts as verified:
// its HighTC adds nothing.
func (f *forwardOnce) attachVerdict(msg *ConsensusMsg, check func() error) bool {
	k, _, tc, _, ok := forwardKeyOf(msg)
	if f == nil || !ok {
		return check() == nil
	}
	f.mu.Lock()
	switch e := f.m[k]; {
	case e == nil:
	case e.attachOK && tc <= e.tc:
		f.mu.Unlock()
		return true
	case e.checks >= forwardAttachChecks:
		f.mu.Unlock()
		return false
	default:
		e.checks++
	}
	f.mu.Unlock()
	return check() == nil
}

// admit records a verified msg and reports whether to forward it and
// whether to hand it to the engine. own: this node published it. attachOK:
// its HighTC verified (or it has none). cur is the current view, for
// pruning.
func (f *forwardOnce) admit(msg *ConsensusMsg, own, attachOK bool, cur ViewNumber) (forward, deliver bool) {
	k, qc, tc, txRoot, ok := forwardKeyOf(msg)
	if f == nil || !ok {
		return true, true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.m[k]
	if e == nil {
		if len(f.m) >= forwardOnceMax {
			f.pruneLocked(cur)
		}
		f.m[k] = &forwardEntry{qc: qc, tc: tc, txRoot: txRoot, attachOK: attachOK}
		return true, true
	}
	if attachOK && (qc > e.qc || tc > e.tc) {
		deliver = true
		e.qc, e.tc = max(e.qc, qc), max(e.tc, tc)
	}
	if attachOK && !e.attachOK && !e.upgraded {
		e.attachOK, e.upgraded = true, true
		return true, true
	}
	if k.kind == MsgProposal && !e.txForked && txRoot != e.txRoot {
		e.txForked = true
		return true, true
	}
	if own {
		return true, deliver
	}
	mxGossipForwardOnce.Inc()
	return false, deliver
}

// pruneLocked drops entries more than forwardOnceKeep views from cur; when
// that is not enough (a flood of far views), it starts over: a copy whose
// key was dropped is forwarded once more. Caller holds f.mu.
func (f *forwardOnce) pruneLocked(cur ViewNumber) {
	for k := range f.m {
		if k.view+forwardOnceKeep < cur || k.view > cur+forwardOnceKeep {
			delete(f.m, k)
		}
	}
	if len(f.m) >= forwardOnceMax*3/4 {
		clear(f.m)
	}
}

// size is the number of keys held.
func (f *forwardOnce) size() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.m)
}
