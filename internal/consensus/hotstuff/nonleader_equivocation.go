// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Non-leader vote equivocation. The leader of a view records R1 and commit
// vote equivocation from its verified trackers (voting.go) and, after the
// view closed, from closedLedViews (late_votes.go). Every other member used
// to drop the votes it saw without looking at them, so a double-signing
// voter went unproven unless the leader itself saw both roots.
//
// A non-leader keeps a side record per (round, view, voter): the first copy
// it sees, unverified, and at most one conflicting root. No signature is
// checked on the normal path (an identical copy costs a map lookup). A copy
// with a DIFFERENT block hash for the same key makes both signatures be
// verified individually against the view's validator set, and evidence (the
// same shape and store key as the leader path) is emitted only when both
// verify. A copy of the SAME root with different signature bytes (one of the
// two is forged, BLS being deterministic) makes the recorded copy be
// verified once. A recorded first copy that fails verification is replaced
// by the incoming one.
//
// Bound (guard off, amendment 1 to the flood-phase2 ruling,
// /data/n42-build/audit-notes/RULING-flood-phase2-amendment-1-evidence-bound-2026-12-18.md):
// relays do not verify votes before forwarding and gossip carries no author,
// so the sending peer of a forged copy is usually an honest forwarder and no
// per-peer bound may decide anything. A per-key bound is ruled out too (an
// ally of the equivocator could burn the equivocator's own key). Instead each
// side-record view allows at most sideVerifyCap(|V|) verifications, and an
// engine-wide token bucket (sideVerifyBucket) caps them across all records
// in wall time, since every view advance opens a record with a fresh cap. A
// verified recorded root is never deleted and an incoming copy is never
// dropped because of the bound; past it a copy may still fill an empty first
// slot but triggers no verification.
//
// Guard on (amendment 1, point 2): a copy the consensus gossip guard
// verified before forwarding carries ConsensusEvent.Verified (msgTiming
// .verified). The side record takes it as verified without a second pairing
// and without spending the per-view cap or the engine-wide bucket, provided
// the voter's key in the record's set is the key of the profile-1 set the
// guard verified against (gossipVerifiedKey). Such a copy fills an empty
// slot verified, marks a recorded copy of its root verified (replacing one
// with other signature bytes, which was forged), and against a verified
// first root of another hash is evidence at once. Against an unverified
// first of another root the first is still verified under the bound; when
// the bound is spent the verified copy takes the unverified first's slot. So
// with the guard on, a pair of roots that both arrive by gossip becomes
// evidence whatever a forger did to the bound: "a forger cannot stop a
// genuine pair from being recorded" holds. Copies from other paths (the
// direct stream, the AM42 transport, a stale copy on the late path) carry no
// flag and stay under the bound. With the guard off no copy carries the
// flag and nothing below changes.
//
// Verification runs under e.mu (about 0.66 ms per BLS verify on the perf
// box); it must move off the lock before |V| exceeds about 20 or views drop
// below about 500 ms.
//
// Stated limit: this evidence is BEST EFFORT. A forger who drains the
// engine-wide bucket (about 4n+8 forged copies per second) stops NON-LEADER
// evidence in every reachable view for that refill interval; a forger who
// spends one view's cap stops it for that view. The leader path is
// unchanged, so the result is never worse than before (leader-only evidence).
//
// Scope: the current view and the late window (lateVoteWindow views back).
// Nothing here counts votes or changes the leader path; the record only
// produces extra evidence.

package hotstuff

import (
	"bytes"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls/blst"
	"github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/log"
)

// sideVerifyCap is the most side-record signature verifications one view
// may spend: 4 per validator (two rounds, a first copy and a conflicting one
// each) plus a small slack. Spending it stops non-leader evidence for that
// view (draining the engine-wide bucket stops it in every reachable view for
// the refill interval); the leader path is unchanged, so never worse than
// leader-only evidence.
func sideVerifyCap(n uint32) int { return 4*int(n) + 8 }

// sideVerifyRefill is the shortest time between two refills of the
// engine-wide bucket. A refill also needs a view advance since the last one,
// so the bucket refills at most once per max(view advance, 1 s).
const sideVerifyRefill = time.Second

// sideVerifyBucket is the engine-wide token bucket over all side records.
// It holds at most sideVerifyCap(|V|) tokens, refilled to full at most once
// per max(view advance, sideVerifyRefill). Below the per-view caps an honest
// view never comes near it; it only stops a forger from multiplying the
// per-view cap by the view-advance rate (catch-up, short views).
type sideVerifyBucket struct {
	init     bool
	tokens   int
	refillAt time.Time
	view     ViewNumber
	now      func() time.Time // test hook; nil means time.Now
}

// take spends one token for a verification in a view whose set has n
// members, refilling first when allowed. Reports whether one was available.
func (k *sideVerifyBucket) take(n uint32, view ViewNumber) bool {
	now := time.Now
	if k.now != nil {
		now = k.now
	}
	t := now()
	if !k.init || (view > k.view && t.Sub(k.refillAt) >= sideVerifyRefill) {
		k.init, k.tokens, k.refillAt, k.view = true, sideVerifyCap(n), t, view
	}
	if k.tokens <= 0 {
		return false
	}
	k.tokens--
	return true
}

// sideRoot is one recorded copy of a vote: its block hash, signature and the
// peer that delivered it ("" for a message without a network sender). from
// is DIAGNOSTIC ONLY (logged with evidence): it is the gossip forwarder, not
// the author, and must not decide anything while relays do not verify.
type sideRoot struct {
	hash     types.Hash
	sig      []byte
	from     string
	verified bool
}

// sideVoteEntry is the record of one (round, view, voter): roots[0] is the
// first copy, roots[1] the proven conflicting one. Never more than two.
type sideVoteEntry struct {
	roots    []sideRoot
	reported bool
}

// sideVoteView is the side record of one view this node did not lead.
type sideVoteView struct {
	view    ViewNumber
	vs      *ValidatorSet
	prepare map[ValidatorIndex]*sideVoteEntry
	commit  map[ValidatorIndex]*sideVoteEntry
	// verifies counts this view's side verifications against sideVerifyCap.
	verifies int
}

// sideVoteViewFor returns the side record of view, created with vs when
// create is set and none exists. Caller must hold e.mu.
func (e *ConsensusEngine) sideVoteViewFor(view ViewNumber, vs *ValidatorSet, create bool) *sideVoteView {
	for _, b := range e.sideVoteViews {
		if b.view == view {
			return b
		}
	}
	if !create || vs == nil {
		return nil
	}
	b := &sideVoteView{view: view, vs: vs}
	e.sideVoteViews = append(e.sideVoteViews, b)
	return b
}

// closeSideVoteView is called by advanceToView with closeLedView, before
// the view advances to newView. It drops records a late vote in newView can
// no longer reach and keeps the closing view's record (creating an empty one
// with the closing view's validator set, so late copies of a view this node
// did not lead are still checked).
func (e *ConsensusEngine) closeSideVoteView(newView ViewNumber) {
	view := e.roundState.CurrentView()
	kept := e.sideVoteViews[:0]
	for _, b := range e.sideVoteViews {
		if b.view+lateVoteWindow >= newView {
			kept = append(kept, b)
		}
	}
	for i := len(kept); i < len(e.sideVoteViews); i++ {
		e.sideVoteViews[i] = nil
	}
	e.sideVoteViews = kept
	if view+lateVoteWindow < newView {
		return
	}
	vs := e.validatorSet()
	if vs == nil || e.isLeader(e.myIndex, view, vs) {
		return
	}
	e.sideVoteViewFor(view, vs, true)
}

// noteSideVote records a current-view vote seen by a non-leader. Caller
// must hold e.mu.
func (e *ConsensusEngine) noteSideVote(commit bool, view ViewNumber, voter ValidatorIndex, hash types.Hash, sig []byte, from string, verified bool) {
	if b := e.sideVoteViewFor(view, e.validatorSet(), true); b != nil {
		e.checkSideVote(b, commit, voter, hash, sig, from, verified)
	}
}

// checkLateSideVote checks a late vote for a view this node did not lead
// against that view's side record, if one is kept. Caller must hold e.mu.
func (e *ConsensusEngine) checkLateSideVote(commit bool, view ViewNumber, voter ValidatorIndex, hash types.Hash, sig []byte, from string, verified bool) {
	if b := e.sideVoteViewFor(view, nil, false); b != nil {
		e.checkSideVote(b, commit, voter, hash, sig, from, verified)
	}
}

// sideVerify verifies one recorded copy unless b's bound is spent; done
// reports whether a verification ran. It is the side record's only
// signature check and counts every call (e.sideVoteVerifies) for tests.
func (e *ConsensusEngine) sideVerify(b *sideVoteView, commit bool, voter ValidatorIndex, hash types.Hash, sig []byte) (ok, done bool) {
	if b.verifies >= sideVerifyCap(b.vs.Len()) || !e.sideBucket.take(e.sideBucketSize(b), e.roundState.CurrentView()) {
		return false, false
	}
	b.verifies++
	e.sideVoteVerifies++
	pk, err := b.vs.GetPublicKey(voter)
	if err != nil {
		return false, true
	}
	signing := e.voteSigningMessage
	if commit {
		signing = e.commitSigningMessage
	}
	return VerifyBLSSignature(sig, pk, signing(b.view, hash)), true
}

// gossipVerifiedKey reports whether a copy the consensus gossip guard
// verified is verified for b: the guard checks against the profile-1 set
// (p1SetHint), so the voter's key in b's set must be that set's key.
func (e *ConsensusEngine) gossipVerifiedKey(b *sideVoteView, voter ValidatorIndex, pk common.PublicKey) bool {
	if e.p1Set == nil {
		return false
	}
	if b.vs == e.p1Set {
		return true
	}
	p1pk, err := e.p1Set.GetPublicKey(voter)
	return err == nil && p1pk != nil && p1pk.Equals(pk)
}

// checkSideVote applies one copy of a vote to b. verified: the consensus
// gossip guard verified this copy (see the file comment). Caller must hold
// e.mu.
func (e *ConsensusEngine) checkSideVote(b *sideVoteView, commit bool, voter ValidatorIndex, hash types.Hash, sig []byte, from string, verified bool) {
	if len(sig) != blst.BLSSignatureLength {
		return // never a valid signature; not stored, so no copy can grow the record
	}
	pk, err := b.vs.GetPublicKey(voter)
	if err != nil {
		return
	}
	trusted := verified && e.gossipVerifiedKey(b, voter, pk)
	book := b.prepare
	if commit {
		book = b.commit
	}
	if book == nil {
		book = make(map[ValidatorIndex]*sideVoteEntry)
		if commit {
			b.commit = book
		} else {
			b.prepare = book
		}
	}
	copyRoot := func(verified bool) sideRoot {
		return sideRoot{hash: hash, sig: append([]byte(nil), sig...), from: from, verified: verified}
	}
	ent := book[voter]
	if ent == nil {
		book[voter] = &sideVoteEntry{roots: []sideRoot{copyRoot(trusted)}}
		return
	}
	if ent.reported {
		return
	}
	first := &ent.roots[0]
	if hash == first.hash {
		if first.verified {
			return
		}
		if trusted {
			// The guard verified this copy: it is the root's signature (a
			// recorded copy with other bytes was forged). No pairing here.
			*first = copyRoot(true)
			return
		}
		if bytes.Equal(sig, first.sig) {
			return
		}
		// Same root, different signature bytes: BLS signatures are
		// deterministic, so one of the two copies is forged. Keep the one
		// that verifies; this copy is checked when a conflict arrives.
		ok, done := e.sideVerify(b, commit, voter, first.hash, first.sig)
		if !done || ok {
			first.verified = ok
			return
		}
		*first = copyRoot(false)
		return
	}

	// A different root for the same key: verify both individually (a copy
	// the guard verified needs no pairing).
	if !first.verified {
		ok, done := e.sideVerify(b, commit, voter, first.hash, first.sig)
		if !done {
			if trusted {
				// Bound spent: the verified copy takes the unverified
				// first's slot; a genuine first root arriving by gossip
				// later is then evidence without a pairing.
				*first = copyRoot(true)
			}
			return // otherwise the recorded first copy stays
		}
		if !ok {
			// A forged first: this copy takes the slot, verified when it can be.
			*first = copyRoot(trusted)
			if trusted {
				return
			}
			if ok2, done2 := e.sideVerify(b, commit, voter, hash, sig); done2 && !ok2 {
				delete(book, voter) // neither verifies: the next copy becomes the first
			} else if done2 {
				first.verified = true
			}
			return
		}
		first.verified = true
	}
	if !trusted {
		ok2, done := e.sideVerify(b, commit, voter, hash, sig)
		if !done || !ok2 {
			return
		}
	}
	second := copyRoot(true)
	ent.roots = append(ent.roots[:1], second)
	ent.reported = true
	e.emitSideEvidence(b, commit, voter, pk.Marshal(), ent.roots[0], second)
}

// emitSideEvidence emits a verified pair in the leader path's evidence shape.
func (e *ConsensusEngine) emitSideEvidence(b *sideVoteView, commit bool, voter ValidatorIndex, pk []byte, first, second sideRoot) {
	signing, kind := e.voteSigningMessage, EvidenceKindVote
	if commit {
		signing, kind = e.commitSigningMessage, EvidenceKindCommitVote
	}
	log.Warn("non-leader vote equivocation detected", "commit", commit,
		"view", b.view, "validator", voter, "hash1", first.hash, "hash2", second.hash,
		"from1", peerTag(first.from), "from2", peerTag(second.from))
	_ = e.emit(EngineOutput{
		Type:      OutputEquivocationDetected,
		View:      b.view,
		Validator: voter,
		Hash1:     first.hash,
		Hash2:     second.hash,

		EvidenceKind: kind,
		PublicKey:    pk,
		Msg1:         signing(b.view, first.hash),
		Msg2:         signing(b.view, second.hash),
		Sig1:         first.sig,
		Sig2:         second.sig,
	})
}

// peerTag renders a delivering peer for logs (diagnostic only): the raw
// peer.ID in its usual text form, "local" when there is none.
func peerTag(from string) string {
	if from == "" {
		return "local"
	}
	return peer.ID(from).String()
}

// sideBucketSize is the engine-wide bucket's refill size: the current set's
// |V| (not the asking record's, which may be a late record of an older
// epoch), falling back to the record's set only when no current set exists.
func (e *ConsensusEngine) sideBucketSize(b *sideVoteView) uint32 {
	if vs := e.validatorSet(); vs != nil {
		return vs.Len()
	}
	return b.vs.Len()
}
