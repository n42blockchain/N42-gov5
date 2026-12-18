// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Verify before forward on the consensus topic, part (b) of
// docs/design/consensus-gossip-verify-before-forward.md section 10. Active
// only when the P2P service reports ConsensusGossipGuardEnabled (the
// --p2p.consensus-gossip-guard switch, internal/p2p/consensus_gossip_guard.go);
// otherwise the validator is exactly that of a guard-less node.
//
// With the guard on, the consensus topic validator is registered inline
// (pubsub.WithValidatorInline) and, for a relayed message that passed the
// existing decode, field and age checks:
//
//  1. a view more than guardForwardAhead views ahead of this node is not
//     forwarded; inside FutureViewWindow it is still handed to the engine;
//  2. the one-copy rule below decides, before any BLS work where it can,
//     whether a copy may be forwarded;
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
// One-copy rule (design note section 3 rule 3 and section 8; coordinator rulings):
//
//   - the key is (type, view, signer); per key at most guardMaxRoots (2)
//     distinct signing roots are forwarded. The second root is proof of
//     equivocation and must reach every member's evidence path; a third or
//     later root (signature verified) is delivered locally only;
//   - per (key, root) at most guardMaxReforwards (2) re-forwards, each only
//     when a carried certificate is strictly higher by view than any
//     forwarded for that (key, root) and no field carried before is lower;
//   - the signer's own copy is no exception to "strictly higher"
//     (amendment 2 point B): a copy received directly from the peer mapped
//     to its signer (member gate "<index>=<peer id>" entries) with a
//     strictly higher certificate is forwarded even after the two
//     re-forwards are used; without a mapping there is no exemption. The
//     copy is the mapped peer's whichever lane admitted it, so in practice
//     the exemption is bounded by the distinct, strictly higher, verified
//     certificates there are (finite), and by that peer's budget;
//   - a proposal copy of a known root with another TxRootHash (not in the
//     signing root, not ordered) is delivered locally only;
//   - a copy of a known root that is not forwarded is still delivered to the
//     local engine (Ignore plus the late path) when (a) it came directly
//     from its signer, once per (key, carried certificate), or (b) its
//     carried certificate is strictly higher than every one delivered
//     locally for the key; any other copy is dropped. Both are behind the
//     per-peer budget.
//
// Every message reaching this validator passed the per-peer budget of the
// RPC inspector (internal/p2p/consensus_gossip_guard.go), so the late-path
// hand-off (guardLocalOnly) is bounded by the sending peer's budget too.

package hotstuff

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

// guardForwardAhead is how many views ahead of this node a relayed message
// may be and still be forwarded.
const guardForwardAhead = 2

// guardCertOnlySigner is the key's signer slot for certificate-only
// messages (PrepareQCMsg, Decide).
const guardCertOnlySigner = ^uint32(0)

// guardMaxRoots is the number of distinct signing roots forwarded per key.
const guardMaxRoots = 2

// guardMaxReforwards bounds the re-forwards of one (key, root).
const guardMaxReforwards = 2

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

// guardCarried is the view of each carried certificate slot of a message:
// 0 its QC (Proposal JustifyQC, Timeout HighQC), 1 Proposal PrepareQC,
// 2 its TC (Vote / CommitVote / Timeout HighTC, NewView TC).
type guardCarried [3]struct {
	present bool
	view    ViewNumber
}

// higherThan reports whether c may be re-forwarded after rec: some slot is
// strictly higher (or newly present) and none that rec carried is lower or
// missing.
func (c guardCarried) higherThan(rec guardCarried) bool {
	improved := false
	for i := range c {
		switch {
		case rec[i].present && (!c[i].present || c[i].view < rec[i].view):
			return false
		case c[i].present && (!rec[i].present || c[i].view > rec[i].view):
			improved = true
		}
	}
	return improved
}

func (c *guardCarried) raise(o guardCarried) {
	for i := range c {
		if o[i].present && (!c[i].present || o[i].view > c[i].view) {
			c[i] = o[i]
		}
	}
}

func carriedOf(msg *ConsensusMsg) guardCarried {
	var c guardCarried
	// A certificate at view 0 is never verified (verifyCarriedCerts skips
	// it), so it counts as absent: it can neither raise a slot nor make a
	// copy "higher" (review S1).
	set := func(i int, v ViewNumber) {
		if v != 0 {
			c[i].present, c[i].view = true, v
		}
	}
	switch p := msg.Payload.(type) {
	case *Proposal:
		set(0, p.JustifyQC.View)
		if p.PrepareQC != nil {
			set(1, p.PrepareQC.View)
		}
	case *Vote:
		if p.HighTC != nil {
			set(2, p.HighTC.View)
		}
	case *CommitVote:
		if p.HighTC != nil {
			set(2, p.HighTC.View)
		}
	case *TimeoutMessage:
		set(0, p.HighQC.View)
		if p.HighTC != nil {
			set(2, p.HighTC.View)
		}
	case *NewViewMsg:
		set(2, p.TimeoutCert.View)
	}
	return c
}

// guardRoot is what was forwarded for one (key, root).
type guardRoot struct {
	txRoot     types.Hash   // a proposal's TxRootHash (not in the signing root)
	sig        []byte       // the verified signature (a repeat skips BLS)
	carried    guardCarried // highest certificate per slot forwarded
	reforwards int
	// localTx: the other TxRootHashes of this root delivered locally (at
	// most guardMaxLocalTxRoots; review S9).
	localTx map[types.Hash]struct{}
}

// guardMaxLocalTxRoots bounds the distinct other TxRootHashes of one
// forwarded proposal root delivered locally beyond rule (a)/(b). TxRootHash
// is not signed, so without a bound any peer could push re-wrapped
// proposals into the engine at its budget rate.
const guardMaxLocalTxRoots = 2

// guardMaxStrippedRoots bounds, per key, the distinct roots delivered
// stripped of a failing optional certificate (amendment 4): the forwarded
// roots plus the local extra roots, as for verified copies.
const guardMaxStrippedRoots = guardMaxRoots + guardMaxExtraRootsLocal

// guardMaxExtraRootsLocal bounds the distinct third and later roots of one
// key delivered locally (design note section 3: a third or later root is
// delivered locally only, not forwarded; the bound of two is the
// coordinator's ruling on the third review). Two verified roots are all the
// engine needs for equivocation evidence, so the bound loses nothing;
// without it a Byzantine signer could push any number of signed roots into
// the engine. Only a verified copy takes a slot; a repeat of a delivered
// extra root goes through rule (a)/(b) only.
const guardMaxExtraRootsLocal = 2

type guardEntry struct {
	roots map[string]*guardRoot
	// localMax is the highest certificate per slot delivered to the local
	// engine for this key (forwarded copies included); signerSeen holds
	// the carried-certificate ids of the signer's own copies delivered.
	localMax   guardCarried
	signerSeen map[string]struct{}
	// extraLocal holds the third and later roots delivered locally (at
	// most guardMaxExtraRootsLocal; review S9).
	extraLocal map[string]struct{}
}

// localEligibleLocked is the local-delivery rule for a copy that is not
// forwarded (coordinator ruling, section 8 (a)/(b)): the signer's own copy,
// once per carried certificate, or a copy whose carried certificate is
// strictly higher than every one delivered locally for the key.
func (e *guardEntry) localEligibleLocked(cid string, c guardCarried, fromSigner bool) bool {
	if fromSigner {
		if _, seen := e.signerSeen[cid]; !seen {
			return true
		}
	}
	return c.higherThan(e.localMax)
}

// noteLocalLocked records a local delivery of a copy carrying c (id cid).
func (e *guardEntry) noteLocalLocked(cid string, c guardCarried, fromSigner bool) {
	e.localMax.raise(c)
	if fromSigner {
		if e.signerSeen == nil {
			e.signerSeen = make(map[string]struct{}, 1)
		}
		e.signerSeen[cid] = struct{}{}
	}
}

// carriedID identifies the certificates msg carries (views and aggregate
// signatures).
func carriedID(msg *ConsensusMsg) string {
	var b []byte
	qc := func(q *QuorumCertificate) {
		if q == nil || q.View == 0 {
			b = append(b, 0) // view 0: absent, as in carriedOf
			return
		}
		b = append(b, 1, byte(q.View), byte(q.View>>8), byte(q.View>>16), byte(q.View>>24), byte(q.View>>32), byte(q.View>>40), byte(q.View>>48), byte(q.View>>56))
		b = append(b, q.AggregateSignature...)
	}
	tc := func(t *TimeoutCertificate) {
		if t == nil || t.View == 0 {
			b = append(b, 0)
			return
		}
		qc(&QuorumCertificate{View: t.View, AggregateSignature: t.AggregateSignature})
		qc(&t.HighQC)
	}
	switch p := msg.Payload.(type) {
	case *Proposal:
		qc(&p.JustifyQC)
		qc(p.PrepareQC)
	case *Vote:
		tc(p.HighTC)
	case *CommitVote:
		tc(p.HighTC)
	case *TimeoutMessage:
		qc(&p.HighQC)
		tc(p.HighTC)
	case *NewViewMsg:
		tc(&p.TimeoutCert)
	}
	return string(b)
}

// recordLocal applies the local-delivery rule to a verified copy that is
// not forwarded; true when it is to be delivered locally.
func (g *gossipGuard) recordLocal(k guardKey, cid string, c guardCarried, fromSigner bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.forwarded[k]
	if e == nil || !e.localEligibleLocked(cid, c, fromSigner) {
		return false
	}
	e.noteLocalLocked(cid, c, fromSigner)
	return true
}

// gossipGuard is the hotstuff side of the consensus gossip guard.
type gossipGuard struct {
	mu        sync.Mutex
	forwarded map[guardKey]*guardEntry
	floor     ViewNumber // keys below it were pruned
	// stripped: the roots per key delivered stripped of a failing optional
	// certificate (amendment 4), on the main path and off it. Keys exist
	// only for verified signatures of real members inside [floor, current
	// + FutureViewWindow], pruned with forwarded.
	stripped map[guardKey]map[string]struct{}

	// signerPeer maps a validator index to its peer id (member gate
	// "<index>=<peer id>" entries); empty: no own-copy preference.
	signerPeer map[ValidatorIndex]peer.ID

	// Counters (test and diagnostics).
	validateNs   atomic.Int64  // wall time in the validator, guard on
	validated    atomic.Uint64 // relayed messages through the guard
	blsVerified  atomic.Uint64 // individual signatures verified
	blsNs        atomic.Int64  // time in individual signature verification
	certNs       atomic.Int64  // time in carried certificate verification
	forward      atomic.Uint64
	secondRoot   atomic.Uint64 // forwards of a second root (equivocation)
	extraRoot    atomic.Uint64 // distinct third or later roots delivered locally (extra-root slots taken)
	reforward    atomic.Uint64 // re-forwards of a known (key, root)
	localDeliver atomic.Uint64 // not forwarded, delivered locally by section 8 (a)/(b)
	ownCopy      atomic.Uint64 // re-forwards of the signer's own, higher copy past the bound (exemption)
	badSig       atomic.Uint64
	badCert      atomic.Uint64
	dupKey       atomic.Uint64 // copies of a known (key, root) not re-forwarded
	farFuture    atomic.Uint64
	stale        atomic.Uint64 // Decide / NewView below the committed floor, dropped (NB2)
	staleNewView atomic.Uint64 // NewView below the current-view floor, local only (F2)
	// strippedCount: copies delivered with a failing optional certificate
	// stripped (amendment 4).
	strippedCount atomic.Uint64
	unknownSet    atomic.Uint64
	localHandoff  atomic.Uint64 // handed to the engine via the late path
	lateFull      atomic.Uint64 // local hand-off queue full, dropped

	// local is the queue of local-only copies to the engine (handOff),
	// drained by lateGossipLoop next to the stale late queue.
	local chan lateGossip
	// signerSigVerified counts signatures signerSig verified off the
	// forwarding path: stale or far-ahead votes, and NewViews below the F2
	// forwarding floor (sixth review N-b; was lateVerified).
	signerSigVerified atomic.Uint64
}

// guardLocalQueue bounds the guard's local hand-offs to the engine. It is a
// queue of its own (review S8): stale traffic on the late queue can never
// crowd out a copy the guard decided to deliver but not forward, which
// pubsub has already marked seen.
const guardLocalQueue = 4096

func newGossipGuard() *gossipGuard {
	return &gossipGuard{forwarded: make(map[guardKey]*guardEntry), local: make(chan lateGossip, guardLocalQueue)}
}

// handOff queues a local-only copy for the engine; a full queue drops it,
// counted and warned (it was marked seen, so no other copy replaces it).
func (g *gossipGuard) handOff(lg lateGossip) {
	select {
	case g.local <- lg:
		g.localHandoff.Add(1)
	default:
		if n := g.lateFull.Add(1); n <= 5 || n%100 == 0 {
			log.Warn("hotstuff: gossip guard local hand-off queue full, copy dropped",
				"type", lg.msg.Type, "view", messageView(*lg.msg), "dropped", n, "queue", guardLocalQueue)
		}
	}
}

// gossipGuardStats is a snapshot of the counters.
type gossipGuardStats struct {
	Validated, BLSVerified, Forward, SecondRoot, ExtraRoot, Reforward, OwnCopy, LocalDeliver uint64
	BadSig, BadCert, DupKey, FarFuture, UnknownSet, LocalHandoff, LateFull                   uint64
	Stale, StaleNewView, Stripped                                                            uint64
	ValidateTime, BLSTime, CertTime                                                          time.Duration
}

func (g *gossipGuard) stats() gossipGuardStats {
	return gossipGuardStats{
		Validated: g.validated.Load(), BLSVerified: g.blsVerified.Load(), Forward: g.forward.Load(),
		SecondRoot: g.secondRoot.Load(), ExtraRoot: g.extraRoot.Load(), Reforward: g.reforward.Load(),
		OwnCopy: g.ownCopy.Load(), LocalDeliver: g.localDeliver.Load(),
		BadSig: g.badSig.Load(), BadCert: g.badCert.Load(), DupKey: g.dupKey.Load(), FarFuture: g.farFuture.Load(),
		UnknownSet: g.unknownSet.Load(), LocalHandoff: g.localHandoff.Load(), LateFull: g.lateFull.Load(),
		Stale: g.stale.Load(), StaleNewView: g.staleNewView.Load(), Stripped: g.strippedCount.Load(),
		ValidateTime: time.Duration(g.validateNs.Load()), BLSTime: time.Duration(g.blsNs.Load()),
		CertTime: time.Duration(g.certNs.Load()),
	}
}

// forwardedRoots returns the number of roots forwarded for k (tests).
func (g *gossipGuard) forwardedRoots(k guardKey) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if e := g.forwarded[k]; e != nil {
		return len(e.roots)
	}
	return 0
}

// reforwardsOf returns the re-forwards used for (k, root) (tests).
func (g *gossipGuard) reforwardsOf(k guardKey, root string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if e := g.forwarded[k]; e != nil {
		if r := e.roots[root]; r != nil {
			return r.reforwards
		}
	}
	return -1
}

// guardPlan is the decision taken before any BLS work.
type guardPlan uint8

const (
	planNewRoot      guardPlan = iota // unknown root, a root slot is free
	planExtraRoot                     // unknown root, both slots taken: local only once verified
	planReforward                     // known root, may be re-forwarded
	planLocal                         // known proposal root, other TxRootHash: local only once verified
	planLocalDeliver                  // known root, not forwarded, delivered locally (section 8 (a)/(b))
	planDrop                          // known root, nothing to forward or deliver
)

// plan looks k / root up. For a known root it also returns the recorded
// signature, so a repeat of it skips the pairing.
func (g *gossipGuard) plan(k guardKey, root, cid string, tx types.Hash, c guardCarried, fromSigner bool) (guardPlan, []byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.forwarded[k]
	if e == nil {
		return planNewRoot, nil
	}
	r, ok := e.roots[root]
	if !ok {
		if len(e.roots) >= guardMaxRoots {
			return planExtraRoot, nil
		}
		return planNewRoot, nil
	}
	if r.txRoot != tx {
		// Section 8: TxRootHash is not ordered; the engine decides.
		return planLocal, r.sig
	}
	// Amendment 2 point B: a re-forward needs a strictly higher carried
	// certificate, the signer's own copy included; only the copy from the
	// peer mapped to the signer may pass the bound of two.
	if c.higherThan(r.carried) && (r.reforwards < guardMaxReforwards || fromSigner) {
		return planReforward, r.sig
	}
	if e.localEligibleLocked(cid, c, fromSigner) {
		return planLocalDeliver, r.sig
	}
	return planDrop, nil
}

// commit records a verified forward; false when a concurrent copy used the
// slot first (the caller then re-plans as local only or drop).
func (g *gossipGuard) commit(k guardKey, root, cid string, tx types.Hash, sig []byte, c guardCarried, fromSigner bool, current ViewNumber) (guardVerdict, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.forwarded[k]
	if e == nil {
		e = &guardEntry{roots: make(map[string]*guardRoot, 1)}
		g.forwarded[k] = e
		g.pruneLocked(current)
	}
	r, ok := e.roots[root]
	if !ok {
		if len(e.roots) >= guardMaxRoots {
			return guardLocalOnly, true
		}
		e.roots[root] = &guardRoot{txRoot: tx, sig: append([]byte(nil), sig...), carried: c}
		if len(e.roots) == 2 {
			g.secondRoot.Add(1)
		}
		e.noteLocalLocked(cid, c, fromSigner)
		return guardForward, true
	}
	if r.txRoot != tx {
		return guardLocalOnly, true
	}
	switch {
	case !c.higherThan(r.carried):
		return guardDrop, true
	case r.reforwards < guardMaxReforwards:
		r.reforwards++
	case fromSigner:
		// Amendment 2 point B: the copy received from the peer mapped to
		// its signer, strictly higher, past the bound of two. Bounded by
		// the distinct strictly higher verified certificates and that
		// peer's budget (whichever lane admitted it).
		g.ownCopy.Add(1)
	default:
		return guardDrop, true
	}
	r.carried.raise(c)
	e.noteLocalLocked(cid, c, fromSigner)
	g.reforward.Add(1)
	return guardForward, true
}

// pruneLocked drops keys more than lateVoteWindow views below current.
func (g *gossipGuard) pruneLocked(current ViewNumber) {
	if current <= lateVoteWindow+1 {
		return
	}
	floor := current - lateVoteWindow - 1
	if floor <= g.floor {
		return
	}
	g.floor = floor
	for old := range g.forwarded {
		if old.view < floor {
			delete(g.forwarded, old)
		}
	}
	for old := range g.stripped {
		if old.view < floor {
			delete(g.stripped, old)
		}
	}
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

var errNonEmptyViewZeroCert = errors.New("hotstuff: view-0 certificate is not the empty genesis certificate")

// verifyCarriedCerts verifies every certificate msg carries against vs.
// A view-0 certificate is not verified (nothing signs view 0) and counts as
// absent, so it must be the empty one (seventh review S1): a view-0 QC is
// the genesis QC (no hash, signers or signature; isEmptyHeaderQC), and a
// view-0 TC has no signers or signature and an empty HighQC. Honest nodes
// start at view 1 and never certify view 0, so only a re-wrapped copy fails
// this; it then takes the bad-certificate path (never forwarded; locally
// at most as ruling section 4 allows) instead of being forwarded with a
// HighQC nobody verified.
func verifyCarriedCerts(ce *ConsensusEngine, msg *ConsensusMsg, vs *ValidatorSet) error {
	required, optional := verifyCarriedCertsSplit(ce, msg, vs)
	if required != nil {
		return required
	}
	return optional
}

// optionalCertSlot is the optional carried certificate of msg that lies
// outside its signing root and may be stripped (amendment 4): the HighTC of
// a Vote, CommitVote or TimeoutMessage. Nil for every other type, whose
// carried certificates define validity (Proposal JustifyQC and PrepareQC,
// NewView TC, Timeout HighQC).
func optionalCertSlot(msg *ConsensusMsg) **TimeoutCertificate {
	switch p := msg.Payload.(type) {
	case *Vote:
		return &p.HighTC
	case *CommitVote:
		return &p.HighTC
	case *TimeoutMessage:
		return &p.HighTC
	}
	return nil
}

// verifyCarriedCertsSplit verifies msg's carried certificates (rules of
// verifyCarriedCerts) and reports the validity-defining ones (required) and
// the optional one (optionalCertSlot; checked only when required is nil)
// separately.
func verifyCarriedCertsSplit(ce *ConsensusEngine, msg *ConsensusMsg, vs *ValidatorSet) (required, optional error) {
	qc := func(q *QuorumCertificate) error {
		if q == nil {
			return nil
		}
		if q.View == 0 {
			if !isEmptyHeaderQC(q) {
				return errNonEmptyViewZeroCert
			}
			return nil
		}
		return ce.verifyQCAnyDomainWithSet(q, vs)
	}
	tc := func(t *TimeoutCertificate) error {
		if t == nil {
			return nil
		}
		if t.View == 0 {
			if len(t.AggregateSignature) != 0 || len(t.Signers) != 0 || !isEmptyHeaderQC(&t.HighQC) {
				return errNonEmptyViewZeroCert
			}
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
			return err, nil
		}
		return qc(p.PrepareQC), nil
	case *Vote:
		return nil, tc(p.HighTC)
	case *CommitVote:
		return nil, tc(p.HighTC)
	case *TimeoutMessage:
		if err := qc(&p.HighQC); err != nil {
			return err, nil
		}
		return nil, tc(p.HighTC)
	case *NewViewMsg:
		return tc(&p.TimeoutCert), nil
	case *PrepareQCMsg:
		// Bound to the message by certOnlyBinding; vote domain, as the
		// engine checks it (verifyJumpQC).
		return ce.verifyQCWithSet(&p.QC, vs), nil
	case *Decide:
		// Commit domain, as the engine checks it (verifyJumpQC).
		return ce.verifyCommitQCWithSet(&p.CommitQC, vs), nil
	}
	return nil, nil
}

// errCertOnlyBinding: a certificate-only message whose certificate is not
// bound to it.
// staleFloor is the lowest view a Decide or NewView may carry to be
// forwarded: the node's committed view minus the late window already used
// for votes (lateVoteWindow); 0 (no floor) while the committed view is at
// most the window.
func staleFloor(committed ViewNumber) ViewNumber {
	if committed <= lateVoteWindow {
		return 0
	}
	return committed - lateVoteWindow
}

// newViewBelowForwardFloor reports a NewView below current -
// lateVoteWindow - 1, the guard's prune floor (coordinator ruling F2). With
// belowCommittedFloor this makes a NewView's forwarding floor
// max(committed - lateVoteWindow, current - lateVoteWindow - 1).
func newViewBelowForwardFloor(msg *ConsensusMsg, current ViewNumber) bool {
	if msg.Type != MsgNewView || current <= lateVoteWindow+1 {
		return false
	}
	return messageView(*msg) < current-lateVoteWindow-1
}

// belowCommittedFloor reports a Decide or NewView whose view is below
// staleFloor(committed) (third review NB2). Other types have their own age
// rule (classifyGossipAge) before the guard.
func belowCommittedFloor(msg *ConsensusMsg, committed ViewNumber) bool {
	if msg.Type != MsgDecide && msg.Type != MsgNewView {
		return false
	}
	return messageView(*msg) < staleFloor(committed)
}

var errCertOnlyBinding = errors.New("hotstuff: certificate-only message not bound to its certificate")

// certOnlyBinding checks that a certificate-only message (PrepareQCMsg,
// Decide) is bound to the certificate it carries (amendment 2 point A): the
// same view, the same block hash, and a certificate view other than 0 (a
// view-0 certificate is never verified). The signing domain is checked by
// verifyCarriedCerts. Other types: nil.
func certOnlyBinding(msg *ConsensusMsg) error {
	var view, qcView ViewNumber
	var hash, qcHash types.Hash
	switch p := msg.Payload.(type) {
	case *PrepareQCMsg:
		view, hash, qcView, qcHash = p.View, p.BlockHash, p.QC.View, p.QC.BlockHash
	case *Decide:
		view, hash, qcView, qcHash = p.View, p.BlockHash, p.CommitQC.View, p.CommitQC.BlockHash
	default:
		return nil
	}
	if qcView == 0 || view != qcView || hash != qcHash {
		return errCertOnlyBinding
	}
	return nil
}

// guardRootOf is the signing root of msg: its signing message, or for a
// certificate-only message the certified block.
func guardRootOf(msg *ConsensusMsg, signing []byte) string {
	if signing != nil {
		return string(signing)
	}
	switch p := msg.Payload.(type) {
	case *PrepareQCMsg:
		return string(p.QC.BlockHash[:])
	case *Decide:
		return string(p.CommitQC.BlockHash[:])
	}
	return ""
}

// verdict runs the guard on a relayed, field-checked, non-stale message
// received from peer from.
func (g *gossipGuard) verdict(ce *ConsensusEngine, msg *ConsensusMsg, from peer.ID) guardVerdict {
	v, _ := g.check(ce, msg, from)
	return v
}

// check is verdict that also reports whether the signer's own signature
// (Proposal, Vote, CommitVote, Timeout, NewView) was verified against the
// engine's profile-1 set: a BLS check here, or bytes identical to a
// signature verified earlier for the same (type, view, signer) and signing
// root. The engine takes such a copy as verified (ConsensusEvent.Verified)
// and does not verify it again (amendment 1 to the flood-phase2 ruling,
// point 2). False for every copy whose signature this call did not check:
// a far-future view, no known set, certificate-only messages, and a drop.
func (g *gossipGuard) check(ce *ConsensusEngine, msg *ConsensusMsg, from peer.ID) (guardVerdict, bool) {
	g.validated.Add(1)
	current := ViewNumber(ce.viewHint.Load())
	view := messageView(*msg)
	if err := certOnlyBinding(msg); err != nil {
		// Amendment 2 point A: never forwarded, takes no root slot.
		g.badCert.Add(1)
		return guardDrop, false
	}
	if belowCommittedFloor(msg, ViewNumber(ce.committedHint.Load())) {
		// Third review NB2: an old Decide or NewView (a replay) is not
		// forwarded and creates no key. Not handed to the engine either:
		// it has committed past it, so it is of no use there.
		g.stale.Add(1)
		return guardDrop, false
	}
	if newViewBelowForwardFloor(msg, current) {
		// Coordinator ruling F2: during a commit stall the committed floor
		// stops while views advance by TC, so a NewView is also not
		// forwarded below current - lateVoteWindow - 1 (where its key would
		// be pruned at once). A forwarding floor only: no key, no forward.
		// Fifth and sixth review S1: the copy is checked here, off the
		// engine lock, so forged copies in a stall never reach the engine
		// (where they would be verified under e.mu); a copy that passes
		// is handed off as verified.
		g.staleNewView.Add(1)
		return g.stallNewView(ce, msg)
	}
	if view > current+guardForwardAhead {
		// No key state is ever kept above the forward window (Decide
		// included), so far-ahead keys cannot grow the map.
		g.farFuture.Add(1)
		return g.farAhead(ce, msg, current, view)
	}
	k, signer, sig, signing := gossipGuardKey(ce, msg)
	root := guardRootOf(msg, signing)
	carried := carriedOf(msg)
	fromSigner := signing != nil && from != "" && g.signerPeer[signer] == from
	var tx types.Hash
	if p, ok := msg.Payload.(*Proposal); ok {
		tx = p.TxRootHash
	}
	cid := carriedID(msg)
	plan, knownSig := g.plan(k, root, cid, tx, carried, fromSigner)
	if plan == planDrop {
		g.dupKey.Add(1)
		return guardDrop, false
	}
	vs := ce.p1SetHint.Load()
	if vs == nil {
		g.unknownSet.Add(1)
		return guardLocalOnly, false
	}
	sigOK := false
	if signing != nil && (knownSig == nil || string(knownSig) != string(sig)) {
		t0 := time.Now()
		pk, err := vs.GetPublicKey(signer)
		ok := err == nil && pk != nil && VerifyBLSSignature(sig, pk, signing)
		g.blsNs.Add(int64(time.Since(t0)))
		g.blsVerified.Add(1)
		if !ok {
			g.badSig.Add(1)
			return guardDrop, false
		}
		sigOK = true
	} else if signing != nil {
		sigOK = true // identical to the signature verified for this root
	}
	t1 := time.Now()
	reqErr, optErr := verifyCarriedCertsSplit(ce, msg, vs)
	g.certNs.Add(int64(time.Since(t1)))
	if reqErr != nil || optErr != nil {
		g.badCert.Add(1)
		if signing == nil || reqErr != nil {
			// A certificate-only message is its certificate (amendment 2
			// point A), and a certificate that defines a signed message's
			// validity is part of it (amendment 4 point 2): dropped, not
			// handed to the engine, no slot taken.
			return guardDrop, false
		}
		// Amendment 4 point 1: the signature verified and only the
		// optional HighTC (outside the signing root) failed. Delivered
		// locally with it stripped, once per (key, root); not forwarded.
		return g.stripOptionalOrDrop(msg, k, root, current), sigOK
	}
	// Only a copy whose BLS check passed here (the signer's signature, or
	// for a certificate-only message its certificate, just verified) may
	// take an extra-root slot (coordinator ruling on the third review).
	verified := sigOK || signing == nil
	switch plan {
	case planExtraRoot:
		return g.extraRootOrDrop(k, root, cid, carried, fromSigner, verified), sigOK
	case planLocal:
		return g.localTxOrDrop(k, root, tx, cid, carried, fromSigner), sigOK
	case planLocalDeliver:
		return g.localOrDrop(k, cid, carried, fromSigner), sigOK
	}
	v, _ := g.commit(k, root, cid, tx, sig, carried, fromSigner, current)
	switch v {
	case guardForward:
		g.forward.Add(1)
	case guardLocalOnly:
		// A concurrent copy took the last root slot or another TxRootHash
		// was forwarded first: the same local rules as above.
		switch p, _ := g.plan(k, root, cid, tx, carried, fromSigner); p {
		case planLocal:
			return g.localTxOrDrop(k, root, tx, cid, carried, fromSigner), sigOK
		case planExtraRoot:
			return g.extraRootOrDrop(k, root, cid, carried, fromSigner, verified), sigOK
		}
		return g.localOrDrop(k, cid, carried, fromSigner), sigOK
	case guardDrop:
		// A concurrent copy used the forward slot first.
		return g.localOrDrop(k, cid, carried, fromSigner), sigOK
	}
	return v, sigOK
}

// extraRootOrDrop delivers locally a third or later root of a key: each
// distinct one once, up to guardMaxExtraRootsLocal, otherwise under rule
// (a)/(b) (review S9). Only a verified copy takes a slot; an unverified one
// never does (coordinator ruling on the third review), it goes by rule
// (a)/(b) only.
func (g *gossipGuard) extraRootOrDrop(k guardKey, root, cid string, c guardCarried, fromSigner, verified bool) guardVerdict {
	if !verified {
		return g.localOrDrop(k, cid, c, fromSigner)
	}
	g.mu.Lock()
	e := g.forwarded[k]
	if e != nil {
		if _, seen := e.extraLocal[root]; !seen && len(e.extraLocal) < guardMaxExtraRootsLocal {
			if e.extraLocal == nil {
				e.extraLocal = make(map[string]struct{}, guardMaxExtraRootsLocal)
			}
			e.extraLocal[root] = struct{}{}
			// Recorded as delivered under rule (a) whoever sent it, so a
			// later copy from the signer's peer with the same carried
			// certificate (rule (a)'s key) is not delivered once more
			// (nit N-d). c verified, so raising localMax with it is sound.
			e.noteLocalLocked(cid, c, true)
			g.extraRoot.Add(1)
			g.localDeliver.Add(1)
			g.mu.Unlock()
			return guardLocalOnly
		}
	}
	g.mu.Unlock()
	return g.localOrDrop(k, cid, c, fromSigner)
}

// localTxOrDrop delivers locally a verified proposal copy of a forwarded
// root with another TxRootHash: under rule (a)/(b), or as one of at most
// guardMaxLocalTxRoots distinct other TxRootHashes of that root (review S9).
func (g *gossipGuard) localTxOrDrop(k guardKey, root string, tx types.Hash, cid string, c guardCarried, fromSigner bool) guardVerdict {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.forwarded[k]
	if e == nil {
		g.dupKey.Add(1)
		return guardDrop
	}
	if e.localEligibleLocked(cid, c, fromSigner) {
		e.noteLocalLocked(cid, c, fromSigner)
		g.localDeliver.Add(1)
		return guardLocalOnly
	}
	if r := e.roots[root]; r != nil {
		if _, seen := r.localTx[tx]; !seen && len(r.localTx) < guardMaxLocalTxRoots {
			if r.localTx == nil {
				r.localTx = make(map[types.Hash]struct{}, guardMaxLocalTxRoots)
			}
			r.localTx[tx] = struct{}{}
			g.localDeliver.Add(1)
			return guardLocalOnly
		}
	}
	g.dupKey.Add(1)
	return guardDrop
}

// stripOptionalOrDrop delivers a copy whose signature verified but whose
// optional certificate (optionalCertSlot) failed with that certificate
// stripped, at most once per (type, view, signer, root) on any path (main
// or off-path), never for a root already forwarded for the key, and for at
// most guardMaxStrippedRoots roots per key (amendment 4 point 1). The
// engine then gets the genuine signed message and never verifies the
// forged certificate, so the bound no longer depends on how many distinct
// certificates a sender can forge. msg is stripped in place.
func (g *gossipGuard) stripOptionalOrDrop(msg *ConsensusMsg, k guardKey, root string, current ViewNumber) guardVerdict {
	slot := optionalCertSlot(msg)
	if slot == nil {
		g.dupKey.Add(1)
		return guardDrop
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneLocked(current)
	if k.view < g.floor {
		g.dupKey.Add(1)
		return guardDrop
	}
	if e := g.forwarded[k]; e != nil {
		if _, known := e.roots[root]; known {
			g.dupKey.Add(1) // the engine has this signed message already
			return guardDrop
		}
	}
	roots := g.stripped[k]
	if _, seen := roots[root]; seen || len(roots) >= guardMaxStrippedRoots {
		g.dupKey.Add(1)
		return guardDrop
	}
	if roots == nil {
		if g.stripped == nil {
			g.stripped = make(map[guardKey]map[string]struct{})
		}
		roots = make(map[string]struct{}, 1)
		g.stripped[k] = roots
	}
	roots[root] = struct{}{}
	*slot = nil
	g.strippedCount.Add(1)
	return guardLocalOnly
}

// farAhead decides a message more than guardForwardAhead views ahead of
// this node. It keeps no key state. A Decide whose bound CommitQC verifies
// is forwarded (it is the commit proof a lagging node catches up on); a
// PrepareQCMsg whose bound QC verifies is delivered locally inside the
// future window; a certificate-only message that fails is dropped. Other
// types are delivered locally inside the future window, unverified.
func (g *gossipGuard) farAhead(ce *ConsensusEngine, msg *ConsensusMsg, current, view ViewNumber) (guardVerdict, bool) {
	inWindow := view <= current+FutureViewWindow
	switch msg.Type {
	case MsgDecide, MsgPrepareQC:
		vs := ce.p1SetHint.Load()
		if vs == nil {
			g.unknownSet.Add(1)
			return guardDrop, false
		}
		t0 := time.Now()
		err := verifyCarriedCerts(ce, msg, vs)
		g.certNs.Add(int64(time.Since(t0)))
		switch {
		case err != nil:
			g.badCert.Add(1)
			return guardDrop, false
		case msg.Type == MsgDecide:
			// No key state above the window, so there is no per-key
			// bound here (nit N-a): every verified variant of a far-ahead
			// Decide is forwarded, e.g. another 2f+1 subset of the same
			// commit votes. Only a node lagging that far forwards it, and
			// the sender's per-peer budget bounds it; section 3's root and
			// re-forward bounds do not hold on this path.
			g.forward.Add(1)
			return guardForward, false
		case inWindow:
			return guardLocalOnly, false
		}
		return guardDrop, false
	}
	if !inWindow {
		return guardDrop, false
	}
	if msg.Type == MsgVote || msg.Type == MsgCommitVote {
		// Review S6: a far-ahead vote is not forwarded but its signature
		// is checked, so a forged copy never reaches the engine's side
		// record and a genuine one carries the verified flag.
		ok, verified := g.voteSig(ce, msg)
		if !ok {
			return guardDrop, false
		}
		return guardLocalOnly, verified
	}
	// Eighth-round ruling: a far-ahead Proposal, Timeout or NewView inside
	// the future window is still delivered locally without a signature
	// check, but only once its carried certificates verify off the engine
	// lock (view-0 ones must be empty); otherwise it is dropped, except
	// that a Timeout whose only failing certificate is its optional
	// HighTC is delivered with it stripped once its signature verifies
	// (amendment 4). Forged certificates are unique per copy, so the
	// engine's failure cache would not bound their pairings under e.mu.
	ok, verified := g.offPathCerts(ce, msg, false)
	if !ok {
		return guardDrop, false
	}
	return guardLocalOnly, verified
}

// offPathCerts verifies the certificates a copy handed to the engine off
// the forwarding path carries (verifyCarriedCertsSplit, certificate cache,
// view-0 emptiness rule), off the engine lock. A failing validity-defining
// certificate drops the copy (ok false). A failing optional one
// (optionalCertSlot, amendment 4) is stripped once the signer's signature
// verified (checked here if sigVerified is false), at most once per (key,
// root) (stripOptionalOrDrop); otherwise the copy is dropped. verified
// reports the signature checked. With no known validator set nothing can
// be verified and the copy goes on as without the guard (as on the main
// path, counted as unknownSet).
func (g *gossipGuard) offPathCerts(ce *ConsensusEngine, msg *ConsensusMsg, sigVerified bool) (ok, verified bool) {
	vs := ce.p1SetHint.Load()
	if vs == nil {
		g.unknownSet.Add(1)
		return true, sigVerified
	}
	t0 := time.Now()
	reqErr, optErr := verifyCarriedCertsSplit(ce, msg, vs)
	g.certNs.Add(int64(time.Since(t0)))
	if reqErr == nil && optErr == nil {
		return true, sigVerified
	}
	g.badCert.Add(1)
	if reqErr != nil || optionalCertSlot(msg) == nil {
		return false, false
	}
	if !sigVerified {
		if sigOK, v := g.signerSig(ce, msg); !sigOK || !v {
			return false, false
		}
	}
	k, _, _, signing := gossipGuardKey(ce, msg)
	if g.stripOptionalOrDrop(msg, k, guardRootOf(msg, signing), ViewNumber(ce.viewHint.Load())) != guardLocalOnly {
		return false, false
	}
	return true, true
}

// voteSig checks a Vote or CommitVote that is not forwarded (stale inside
// the late window, or far ahead): the voter's BLS signature (review S6)
// and, by the eighth-round ruling, its carried HighTC (offPathCerts: a
// failing HighTC is stripped, amendment 4). ok is false for a forged copy (drop
// it); verified reports that the signature was checked (false with no known
// set, when the copy goes on unflagged as without the guard). Other types:
// ok, not verified.
func (g *gossipGuard) voteSig(ce *ConsensusEngine, msg *ConsensusMsg) (ok, verified bool) {
	if msg.Type != MsgVote && msg.Type != MsgCommitVote {
		return true, false
	}
	ok, verified = g.signerSig(ce, msg)
	if !ok || !verified {
		return ok, verified
	}
	return g.offPathCerts(ce, msg, true)
}

// stallNewView checks a NewView below the F2 forwarding floor before it is
// handed to the engine (fifth and sixth review S1): its Leader must be the
// leader of its view, the leader's signature must verify, and so must its
// carried certificates (TimeoutCert and its HighQC; the leader's signature
// covers only the view, so a genuine NewView re-wrapped around a forged
// certificate passes the signature check). verifyCarriedCerts uses the
// engine's certificate cache. Any failure drops the copy. With no known
// set the copy is handed off unverified, as on the main path.
func (g *gossipGuard) stallNewView(ce *ConsensusEngine, msg *ConsensusMsg) (guardVerdict, bool) {
	nv, _ := msg.Payload.(*NewViewMsg)
	vs := ce.p1SetHint.Load()
	if nv == nil || vs == nil {
		if vs == nil {
			g.unknownSet.Add(1)
		}
		return guardLocalOnly, false
	}
	if nv.Leader != ce.LeaderForView(nv.View, vs) {
		g.badSig.Add(1)
		return guardDrop, false
	}
	// Seventh review S1: the TC must be a real one for the view this
	// NewView succeeds, as processNewView requires on the forward path.
	// verifyCarriedCerts treats a view-0 TC as absent and would then skip
	// its HighQC, which the engine's late path (adoptLateNewViewQC)
	// verifies under e.mu. viewAfterTC is safe off the lock: it reads
	// rotateOnTimeout / rotateOnTimeoutFrom / leaderTenure (set before the
	// engine starts) and epochManager.EpochLength() (the engine's
	// epochManager is set once at construction and its epochLength only
	// by the EpochManager constructors; eighth review N2).
	tcv := nv.TimeoutCert.View
	if tcv == 0 || !certViewValid(tcv) || ce.viewAfterTC(tcv) != nv.View {
		g.badCert.Add(1)
		return guardDrop, false
	}
	if ok, verified := g.signerSig(ce, msg); !ok || !verified {
		if !ok {
			return guardDrop, false
		}
		return guardLocalOnly, false
	}
	t1 := time.Now()
	err := verifyCarriedCerts(ce, msg, vs)
	if err == nil {
		// The HighQC explicitly (it is what the engine's late path
		// adopts): a view-0 HighQC must be the genesis QC, any other is
		// verified. A deliberate second check (eighth review N3): with
		// the TC view non-zero, verifyCarriedCerts already verified the
		// HighQC, so this is a certificate-cache hit; it keeps the rule
		// local, should verifyCarriedCerts change.
		err = strictHighQCError(&nv.TimeoutCert.HighQC, func(q *QuorumCertificate) error {
			if !certViewValid(q.View) {
				return errors.New(errCertViewOverflow)
			}
			return ce.verifyQCAnyDomainWithSet(q, vs)
		})
	}
	g.certNs.Add(int64(time.Since(t1)))
	if err != nil {
		g.badCert.Add(1)
		return guardDrop, false
	}
	return guardLocalOnly, true
}

// signerSig verifies the signer's BLS signature of a signed message (vote,
// or a NewView below the F2 forwarding floor): ok false means a bad
// signature (drop); verified false with ok true means the validator set is
// not known yet (handed off unverified, as on the main path).
func (g *gossipGuard) signerSig(ce *ConsensusEngine, msg *ConsensusMsg) (ok, verified bool) {
	vs := ce.p1SetHint.Load()
	if vs == nil {
		g.unknownSet.Add(1)
		return true, false
	}
	_, signer, sig, signing := gossipGuardKey(ce, msg)
	t0 := time.Now()
	pk, err := vs.GetPublicKey(signer)
	good := err == nil && pk != nil && VerifyBLSSignature(sig, pk, signing)
	g.blsNs.Add(int64(time.Since(t0)))
	g.blsVerified.Add(1)
	if !good {
		g.badSig.Add(1)
		return false, false
	}
	g.signerSigVerified.Add(1)
	return true, true
}

// localOrDrop delivers a verified, non-forwarded copy locally when the
// section 8 (a)/(b) rule allows it.
func (g *gossipGuard) localOrDrop(k guardKey, cid string, c guardCarried, fromSigner bool) guardVerdict {
	if g.recordLocal(k, cid, c, fromSigner) {
		g.localDeliver.Add(1)
		return guardLocalOnly
	}
	g.dupKey.Add(1)
	return guardDrop
}

// consensusMsgSigner is the signer index a message names, without any
// check; false for certificate-only messages (PrepareQC, Decide), which go
// on the relay lane.
func consensusMsgSigner(msg *ConsensusMsg) (ValidatorIndex, bool) {
	switch p := msg.Payload.(type) {
	case *Proposal:
		return p.Proposer, true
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

// consensusSignerDecoder is the p2p guard's own-signed lane decoder for
// topic. It peeks the type and signer index from a decoded prefix of at
// most signerPeekMaxPrefix bytes (peekConsensusSigner), not a full decode,
// so it costs the same at any message size and the guard can run it on
// every copy before any budget is charged (coordinator ruling F1). No BLS,
// no engine state: safe on pubsub's event loop.
// The peek assumes the gossip encoding is one snappy block of the SSZ
// envelope (encoder.SszNetworkEncoder); setupGossipGuard checks that once
// before installing it.
func (s *Service) consensusSignerDecoder(topic string) func(string, []byte) (int, bool) {
	return func(t string, data []byte) (int, bool) {
		if t != topic {
			return 0, false
		}
		bp := signerPeekBufs.Get().(*[]byte)
		_, idx, ok := peekConsensusSigner(data, *bp)
		signerPeekBufs.Put(bp)
		return int(idx), ok
	}
}

// signerPeekBufs holds the peek's prefix buffers.
var signerPeekBufs = sync.Pool{New: func() any {
	b := make([]byte, 0, signerPeekMaxPrefix)
	return &b
}}

// gossipGuardOn reports whether the P2P layer runs the consensus gossip guard.
func gossipGuardOn(p any) bool {
	g, ok := p.(interface{ ConsensusGossipGuardEnabled() bool })
	return ok && g.ConsensusGossipGuardEnabled()
}
