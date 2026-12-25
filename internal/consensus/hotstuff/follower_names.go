// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"errors"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
)

// DecideFollower implements sync.BlockNamer. It sees no proposals: a block is
// named by a commit certificate that verified here, from a Decide, a tip poll,
// a sealed header or this node's own record, and by nothing else. The sync
// layer passes the name on to the ancestors.

// note records the block and the view of a commit certificate. The caller has
// verified it. f.mu may be held or not.
func (f *DecideFollower) note(qc *QuorumCertificate) {
	f.named.add(qc.BlockHash, qc.View, true)
	for {
		high := f.high.Load()
		if qc.View <= high {
			return
		}
		if f.high.CompareAndSwap(high, qc.View) {
			f.named.poke()
			return
		}
	}
}

// noteRecorded takes up the certificate this node committed by last.
func (f *DecideFollower) noteRecorded() {
	d, ok := f.chain.(followerChainDB)
	if !ok || d.DB() == nil {
		return
	}
	var qc *QuorumCertificate
	err := d.DB().View(context.Background(), func(tx kv.Tx) (err error) {
		qc, err = LoadFollowerCommitQC(tx)
		return err
	})
	if err == nil && qc != nil {
		err = f.verifyTipQC(qc)
	}
	switch {
	case err != nil:
		log.Warn("hotstuff: follower does not use its recorded CommitQC", "err", err)
	case qc != nil:
		f.note(qc)
	}
}

// NamedBlock reports whether a verified certificate named the block.
func (f *DecideFollower) NamedBlock(hash types.Hash) bool { return f.CertifiedBlock(hash) }

// ProposedIn is false: this node gets no proposals.
func (f *DecideFollower) ProposedIn(types.Hash) (view uint64, ok bool) { return 0, false }

// CertifiedBlock reports whether a verified certificate named the block.
func (f *DecideFollower) CertifiedBlock(hash types.Hash) bool {
	_, certified := f.named.has(hash)
	return certified
}

// NearViews returns the view after the highest verified certificate and a last
// view below it: this node votes on no block, so it executes none before its
// certificate. first is 0 before the first certificate.
func (f *DecideFollower) NearViews() (first, last uint64) {
	high := f.high.Load()
	if high == 0 {
		return 0, 0
	}
	return high + 1, high
}

// CheckBlockProposer is Service.CheckBlockProposer.
func (f *DecideFollower) CheckBlockProposer(h block.IHeader) error { return f.hs.checkBlockProposer(h) }

// CheckBlockSeal checks that the header is sealed by the leader of its view.
// The certificate in a sealed header names its block when it verifies; the
// result does not depend on that.
func (f *DecideFollower) CheckBlockSeal(h block.IHeader) error {
	hdr, ok := h.(*block.Header)
	if !ok || hdr == nil {
		return errors.New("hotstuff: not a block header")
	}
	view, qc, seal, err := decodeProfile1Extra(hdr.Extra)
	if err != nil {
		return err
	}
	if err := f.hs.verifyProfile1Seal(hdr, view, seal); err != nil {
		return err
	}
	if qc != nil && qc.View < view && !f.CertifiedBlock(qc.BlockHash) && f.checkQC(qc).Verdict == syncanchor.Verified {
		f.note(qc)
	}
	return nil
}

var _ syncanchor.Verifier = (*DecideFollower)(nil)

// DecodeHeaderQC implements syncanchor.Verifier.
func (f *DecideFollower) DecodeHeaderQC(extra []byte) syncanchor.Result {
	r, qc := decodeSyncHeaderQC(extra)
	return f.hs.voids.Load().anchor(r, qc)
}

// VerifyHeaderQC implements syncanchor.Verifier: it verifies the certificate
// in extra against the fixed set of this chain. It names no block.
func (f *DecideFollower) VerifyHeaderQC(extra []byte) syncanchor.Result {
	r, qc := decodeSyncHeaderQC(extra)
	if qc == nil {
		return r
	}
	if v := f.hs.voids.Load().anchor(r, qc); v.Verdict != r.Verdict {
		return v
	}
	return f.checkQC(qc)
}

// checkQC tells a commit certificate (Verified) from one of the vote domain
// (PrepareDomain) and one that verifies in neither (BadQC). The set is fixed,
// so each verdict is final; the last maxSyncQCCache are kept.
func (f *DecideFollower) checkQC(qc *QuorumCertificate) syncanchor.Result {
	r := syncanchor.Result{BlockHash: qc.BlockHash, View: qc.View}
	wire, err := encodeQC(qc)
	if err != nil {
		r.Verdict, r.Err = syncanchor.BadExtra, err
		return r
	}
	key := qcCacheKey(wire)
	if cached, ok := f.checked.get(key); ok {
		cached.Cached = true
		return cached
	}
	r.Verdict = syncanchor.Verified
	if r.Err = f.verifyTipQC(qc); r.Err != nil {
		r.Verdict = syncanchor.BadQC
		vote := H2V4VoteSigningMessage(f.identity, qc.View, qc.BlockHash)
		if verifyAggregateSignature(qc, f.set, vote, "QC") == nil {
			r.Verdict = syncanchor.PrepareDomain
		}
	}
	f.checked.put(key, r)
	return r
}

// HeaderView is the view of a header, as Service.HeaderView gives it.
func (f *DecideFollower) HeaderView(h block.IHeader) (uint64, bool) {
	return profile1HeaderView(h), true
}

// UnaskedViewLimit is Service.UnaskedViewLimit with the view of the highest
// verified certificate in place of a member's own.
func (f *DecideFollower) UnaskedViewLimit(h block.IHeader) uint64 {
	return unaskedViewLimit(f.high.Load(), h, func(qc *QuorumCertificate) bool {
		if f.checkQC(qc).Verdict != syncanchor.Verified {
			return false
		}
		f.note(qc)
		return true
	})
}

// GossipViewWindow is Service.GossipViewWindow with the view of the highest
// verified certificate for both ends.
func (f *DecideFollower) GossipViewWindow(h block.IHeader) (low, sure, high uint64) {
	top := f.high.Load()
	return staleViewLimit(top), satAdd(top, unaskedViewWindow), unaskedViewLimit(top, h, anyQC)
}

// LeaderIndex is Service.LeaderIndex.
func (f *DecideFollower) LeaderIndex(view uint64) (int, bool) { return f.hs.profile1Leader(view) }

// WatchNamedBlocks calls changed after a certificate named a block or raised
// the view, until Stop. No lock is held. One call may stand for several
// changes. Call it once, before Start.
func (f *DecideFollower) WatchNamedBlocks(changed func()) bool {
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			select {
			case <-f.ctx.Done():
				return
			case <-f.named.wake:
				changed()
			}
		}
	}()
	f.named.poke()
	return true
}

// NotifyBlockApplied has a commit that waits for the block made at once. It
// does not block; a notice that finds no room is made up for by the next retry.
func (f *DecideFollower) NotifyBlockApplied(hash types.Hash) {
	select {
	case f.applied <- hash:
	default:
	}
}

// commitApplied commits the block if a verified certificate waits for it.
func (f *DecideFollower) commitApplied(hash types.Hash) {
	f.mu.Lock()
	p, ok := f.pending[hash]
	f.mu.Unlock()
	if ok {
		f.commit(p.view, hash, p.qc)
	}
}
