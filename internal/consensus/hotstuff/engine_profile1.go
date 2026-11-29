// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile-1 mode of the consensus engine (standard A13, A14, E13, AM5,
// AM19, AM23): the vote gates and the certificate strictness that only a
// profile-1 chain applies.

package hotstuff

import (
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

var (
	// ErrProfile1CertSet: a certificate's signer bitmap does not match the
	// fixed genesis set of a profile-1 chain (AM5, E13). There is no other
	// set to try.
	ErrProfile1CertSet = errors.New("profile 1: certificate does not match the genesis validator set")
	// ErrProfile1Domain: a profile-1 engine without the chain-bound H2-v4
	// identity; no certificate verifies (A14, fail closed).
	ErrProfile1Domain = errors.New("profile 1: H2-v4 signing identity not configured")
)

// SetProfile1 puts the engine in profile-1 mode with set, the chain's fixed
// genesis validator set. Call before Start.
func (e *ConsensusEngine) SetProfile1(set *ValidatorSet) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.p1Set = set
	e.p1SetHint.Store(set)
	// The two-phase gate is profile 1's only vote shape (A13).
	e.twoPhaseVote = set != nil || e.twoPhaseVote
}

// profile1 reports whether the engine runs profile-1 rules.
func (e *ConsensusEngine) profile1() bool { return e.p1Set != nil }

// noteProfile1HeaderView records the view a checked block header carries
// (AM38 item 6). Called by the vote-time header check, which every
// profile-1 block passes before the engine hears it was checked, and by
// Seal for this node's own blocks (read back by onBlockReady).
func (e *ConsensusEngine) noteProfile1HeaderView(blockHash types.Hash, view ViewNumber) {
	e.p1HeaderMu.Lock()
	defer e.p1HeaderMu.Unlock()
	if e.p1HeaderViews == nil {
		e.p1HeaderViews = make(map[types.Hash]ViewNumber)
	}
	if _, known := e.p1HeaderViews[blockHash]; !known {
		if len(e.p1HeaderFIFO) >= MaxImportedBlocks {
			delete(e.p1HeaderViews, e.p1HeaderFIFO[0])
			e.p1HeaderFIFO = e.p1HeaderFIFO[1:]
		}
		e.p1HeaderFIFO = append(e.p1HeaderFIFO, blockHash)
	}
	e.p1HeaderViews[blockHash] = view
}

// profile1HeaderView returns the recorded header view of blockHash.
func (e *ConsensusEngine) profile1HeaderView(blockHash types.Hash) (ViewNumber, bool) {
	e.p1HeaderMu.Lock()
	defer e.p1HeaderMu.Unlock()
	v, ok := e.p1HeaderViews[blockHash]
	return v, ok
}

// profile1HeaderViewInRange is the AM38 item 6 vote rule, tightened to own
// proposals only: on profile 1 the Round-1 vote for view's proposal requires
// the block header's view to be view itself -- the block the proposer built
// and sealed for this view, so its coinbase and seal are the proposer's (B1,
// B2, B3, E6). A header at or below the justify view, or above the proposal
// view, is refused and counted under
// n42_blocks_refused_total{reason="header_view"}; a header in (justify view,
// view) -- another view's block re-proposed -- is refused and counted under
// hotstuff_votes_refused_total{reason="not_proposer_block",round="prepare"}. A block
// with no recorded header view has not passed the vote-time header check
// and gets no vote either, nor does a view without a recorded proposal
// justify. Caller must hold e.mu.
func (e *ConsensusEngine) profile1HeaderViewInRange(view ViewNumber, blockHash types.Hash) bool {
	headerView, known := e.profile1HeaderView(blockHash)
	if !known {
		log.Debug("profile 1: no vote yet, block header view not recorded by the vote-time check",
			"view", view, "blockHash", blockHash)
		return false
	}
	justifyView, ok := e.pendingJustifyViews[view]
	if !ok {
		return false
	}
	if justifyView < headerView && headerView < view {
		// In range, but not the proposer's own block for this view: the
		// header's coinbase and seal are the leader of headerView (B2), not
		// of the proposal (B1, B3, E6). A profile-1 leader proposes only the
		// block it built and sealed for its own view.
		if e.p1HeaderViewRefused != view {
			e.p1HeaderViewRefused = view
			metricVoteRefused("not_proposer_block", "prepare").Inc()
			log.Warn("profile 1: vote REFUSED, block was not built and sealed by the proposer for this view",
				"view", view, "headerView", headerView, "blockHash", blockHash)
		}
		return false
	}
	if justifyView < headerView && headerView <= view {
		return true
	}
	if e.p1HeaderViewRefused != view {
		e.p1HeaderViewRefused = view
		countProfile1HeaderViewRefusal()
		log.Warn("profile 1: vote REFUSED, block header view outside (justify view, proposal view]",
			"view", view, "headerView", headerView, "justifyView", justifyView, "blockHash", blockHash)
	}
	return false
}

// profile1ExtendsGenesis is the extends rule for a proposal justified by the
// genesis QC (zero block hash) on profile 1: the block's parent must be the
// chain's genesis block. There is no fail-open: an unknown parent, or an
// engine without the chain-bound identity that names the genesis hash,
// refuses.
func (e *ConsensusEngine) profile1ExtendsGenesis(view ViewNumber, blockHash types.Hash) bool {
	if e.h2V4Identity == nil {
		log.Warn("profile 1: vote REFUSED, genesis hash unknown (H2-v4 identity not configured)",
			"view", view, "blockHash", blockHash)
		return false
	}
	genesis := e.h2V4Identity.GenesisHash
	parent, known := e.importedParents[blockHash]
	if !known || parent != genesis {
		log.Warn("profile 1: vote REFUSED, block justified by the genesis QC does not extend genesis",
			"view", view, "blockHash", blockHash, "blockParent", parent, "parentKnown", known, "genesis", genesis)
		return false
	}
	return true
}

// profile1CertError is the fail-closed pre-check of every certificate
// verification on profile 1: the H2-v4 identity is set and the bitmap is
// the genesis set's width. nil on other chains.
func (e *ConsensusEngine) profile1CertError(view ViewNumber, signers int) error {
	if e.p1Set == nil {
		return nil
	}
	if e.h2V4Identity == nil {
		return ErrProfile1Domain
	}
	if signers != int(e.p1Set.Len()) {
		return fmt.Errorf("%w: view %d bitmap %d, set %d", ErrProfile1CertSet, view, signers, e.p1Set.Len())
	}
	return nil
}
