// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The header half of the profile-1 Round-1 vote gate (standard A13, E6,
// AM19, AM23) and the n42_blocks_refused_total{reason} counter (J2).

package hotstuff

import (
	"errors"
	"fmt"
	"time"

	prometheus "github.com/n42blockchain/N42/common/metrics"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/log"
)

// profile1RefusalReasons labels n42_blocks_refused_total by the static rule
// that refused the block.
var profile1RefusalReasons = []struct {
	err    error
	reason string
}{
	{ErrProfile1Extra, "extra"},
	{ErrProfile1QC, "header_qc"},
	{ErrProfile1Seal, "seal"},
	{ErrProfile1Proposer, "proposer"},
	{ErrProfile1Difficulty, "difficulty"},
	{ErrProfile1Nonce, "nonce"},
	{ErrProfile1MixHash, "mix_hash"},
	{ErrProfile1OmmersHash, "ommers_hash"},
	{ErrProfile1TimeBeforeParent, "time_before_parent"},
	{ErrProfile1TimeFuture, "time_future"},
	{ErrProfile1WithdrawalsRoot, "withdrawals_root"},
	{ErrProfile1RequestsHash, "requests_hash"},
	{ErrProfile1ParentBeaconRoot, "parent_beacon_root"},
	{ErrProfile1BlobGas, "blob_gas"},
	{ErrProfile1Element22, "element22"},
	{ErrProfile1GasLimit, "gas_limit"},
	{ErrProfile1BaseFee, "base_fee"},
}

// Profile1RefusalReason is the n42_blocks_refused_total label of a header
// refusal; "header" for a rule shared with other chains.
func Profile1RefusalReason(err error) string {
	for _, r := range profile1RefusalReasons {
		if errors.Is(err, r.err) {
			return r.reason
		}
	}
	return "header"
}

// VoteGateHeaderCheck is the header half of the profile-1 Round-1 gate,
// called by the deferred-execution proposal check: StaticHeaderCheck with
// the clock now. A refusal (not a missing parent) is logged with its
// ErrProfile1* reason and counted in n42_blocks_refused_total{reason} (J2).
func (h *HotStuff) VoteGateHeaderCheck(chain consensus.ChainHeaderReader, header *block.Header, now time.Time) error {
	err := h.StaticHeaderCheck(chain, header, now)
	if err == nil {
		// AM38 item 6: the engine checks this view against the proposal's.
		if ce := h.Engine(); ce != nil && h.chainConfig.IsProfile1() {
			if view, _, _, derr := decodeProfile1Extra(header.Extra); derr == nil {
				ce.noteProfile1HeaderView(header.Hash(), view)
			}
		}
		return nil
	}
	if errors.Is(err, consensus.ErrUnknownAncestor) {
		return err
	}
	reason := Profile1RefusalReason(err)
	prometheus.GetOrCreateCounter(fmt.Sprintf(`n42_blocks_refused_total{reason=%q}`, reason)).Inc()
	log.Warn("profile 1: block refused at the vote gate, not voting", "number", header.Number, "hash", header.Hash(), "reason", reason, "err", err)
	if ce := h.Engine(); ce != nil && errors.Is(err, ErrProfile1TimeFuture) {
		ce.noteBlockAhead(header.Hash(), header.Time, now)
	}
	return err
}

// NotifyBlockPassedEarlier implements sync.PassedBlockNotifier: an applied
// block that passed the Round-1 gate before arrived again. The records of
// header views and checked blocks are bounded, so in a long stall at one
// height other blocks push them out, and this member would not vote when the
// leader proposes the block again. Record both again, as VoteGateHeaderCheck
// and NotifyBlockChecked did; the vote rules then decide as for any block.
func (s *Service) NotifyBlockPassedEarlier(header block.IHeader) {
	hdr, ok := header.(*block.Header)
	if !ok || hdr == nil {
		return
	}
	ce := s.engine.Engine()
	if ce == nil || !ce.profile1() {
		return
	}
	view, _, _, err := decodeProfile1Extra(hdr.Extra)
	if err != nil {
		return
	}
	ce.noteProfile1HeaderView(hdr.Hash(), view)
	s.NotifyBlockChecked(hdr.Hash(), hdr.ParentHash)
}

// countProfile1HeaderViewRefusal counts a Round-1 vote refused because the
// block header's view is outside (justify view, proposal view] (AM38 item 6).
func countProfile1HeaderViewRefusal() {
	prometheus.GetOrCreateCounter(`n42_blocks_refused_total{reason="header_view"}`).Inc()
}

// ReproposalSuperseded implements the miner's re-proposal gate (AM38 item
// 6): on profile 1 a block whose header view is at or below the current
// LockedQC view -- the justify the next proposal carries -- fails
// justify.view < header.view and can never be voted, so the leader must
// propose a freshly sealed block instead of re-proposing it. So is a block
// sealed for a view this node does not lead (never this node's own block),
// or for a view after the one it builds for now: a profile-1 proposal
// carries the proposer's own block, sealed in this view or an earlier view
// of its tenure. A header whose view does not decode is superseded too.
// Always false on other chains.
func (h *HotStuff) ReproposalSuperseded(header block.IHeader) bool {
	if !h.chainConfig.IsProfile1() {
		return false
	}
	ce := h.Engine()
	if ce == nil {
		return false
	}
	hdr, ok := header.(*block.Header)
	if !ok {
		return true
	}
	view, _, _, err := decodeProfile1Extra(hdr.Extra)
	if err != nil {
		return true
	}
	// Own proposals only: a block whose header view another member leads
	// is never re-proposed (onBlockReady drops it).
	if ce.LockedQC().View >= view || !ce.LeadsView(view) || view > ce.BuildView(hdr.ParentHash) {
		return true
	}
	// The proposal needs the block's header view and parent. Their record is
	// bounded: in a long stall at one height other headers push it out while
	// the miner still holds the block, and the proposal would be dropped in
	// every view this member leads. Record them again.
	ce.noteProfile1Header(hdr.Hash(), view, hdr.ParentHash)
	return false
}

// maxKeptBlockAge is how long after its slot start a leader still proposes a
// kept block again.
const maxKeptBlockAge = 60 * time.Second

// ReproposalExpired implements the miner's age gate on profile 1: kept, the
// first block this leader sealed on the parent, gives way to fresh, just sealed
// on the same parent, once kept's slot start is more than maxKeptBlockAge
// before the own clock. A re-proposal keeps its header, so its time would fall
// behind without a limit while a height stands still.
//
// Only in a later view than any that kept was sealed for or proposed in: fresh
// names the present view, and this member is not bound there, neither by a vote
// (its proposal) nor by a seal reservation, both also as the journal restored
// them. So the view still gets one proposal and one signature. The lock must
// still stand on the common parent: a certificate for kept makes kept the next
// parent, and then neither block is proposed. False on other chains.
func (h *HotStuff) ReproposalExpired(kept, fresh block.IHeader) bool {
	k, ok1 := kept.(*block.Header)
	f, ok2 := fresh.(*block.Header)
	ce := h.Engine()
	if !ok1 || !ok2 || ce == nil || !h.chainConfig.IsProfile1() || k.ParentHash != f.ParentHash {
		return false
	}
	now := time.Now
	if h.now != nil {
		now = h.now
	}
	if now().Sub(time.Unix(int64(k.Time), 0)) <= maxKeptBlockAge {
		return false
	}
	keptView, _, _, err := decodeProfile1Extra(k.Extra)
	if err != nil {
		return false
	}
	view, _, _, err := decodeProfile1Extra(f.Extra)
	if err != nil {
		return false
	}
	ce.mu.Lock()
	defer ce.mu.Unlock()
	lock := ce.roundState.LockedQC().BlockHash
	return keptView < view && view == ce.roundState.CurrentView() &&
		ce.productionRefusedBlockLocked(view, f.Hash()) == "" &&
		(lock == types.Hash{} || lock == f.ParentHash)
}

// OwnViewProposalsOnly implements the miner's profile-1 switch: on profile 1
// a leader proposes only a block it built and sealed itself (this view or an
// earlier view of its tenure), so lowest-hash sibling convergence
// (re-proposing another leader's pushed block) is off. False on other chains.
func (h *HotStuff) OwnViewProposalsOnly() bool {
	return h.chainConfig != nil && h.chainConfig.IsProfile1()
}
