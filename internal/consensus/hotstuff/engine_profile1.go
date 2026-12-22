// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile-1 mode of the consensus engine (standard A13, A14, E13, AM5,
// AM19, AM23): the vote gates and the certificate strictness that only a
// profile-1 chain applies.

package hotstuff

import (
	"bytes"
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
	// ErrProfile1FaultTolerance: a profile-1 set whose f is not
	// ⌊(n - 1)/3⌋. The weak-sync join counts f + 1 Timeouts and its JC
	// must carry exactly ⌊(n - 1)/3⌋ + 1 entries (DecodeJC), so any other
	// f would refuse every join (V14-1 JC amendment).
	ErrProfile1FaultTolerance = errors.New("profile 1: fault tolerance is not (n-1)/3 of the validator set")
	// ErrProfile1PersistedSet: a validator-set record persisted in the
	// consensus store (active or staged epoch) is not the fixed genesis set
	// of a profile-1 chain (AM5). Start-up refuses it; the record is left
	// in place for the operator to inspect.
	ErrProfile1PersistedSet = errors.New("profile 1: persisted validator set differs from the genesis validator set")
	// ErrProfile1SetMissing: the chain config is profile 1 but the engine
	// holds no genesis set (SetProfile1 was not called) when start-up
	// checks the persisted validator-set records. Fail closed instead of
	// skipping the check.
	ErrProfile1SetMissing = errors.New("profile 1: chain config is profile 1 but the engine has no genesis validator set")
)

// profile1SetSafe returns the profile-1 genesis set under the engine lock
// (nil off profile 1).
func (e *ConsensusEngine) profile1SetSafe() *ValidatorSet {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.p1Set
}

// profile1PersistedSetError compares a persisted validator-set record with
// the fixed genesis set of a profile-1 chain and names the first
// difference. nil on other chains and for an identical record.
func (e *ConsensusEngine) profile1PersistedSetError(kind string, epoch uint64, validators []ValidatorInfo, f uint32) error {
	set := e.profile1SetSafe()
	if set == nil {
		return nil
	}
	if diff := validatorSetDiff(set, validators, f); diff != "" {
		return fmt.Errorf("%w: %s epoch %d record: %s", ErrProfile1PersistedSet, kind, epoch, diff)
	}
	return nil
}

// validatorSetDiff describes the first difference between validators/f and
// set: the length, then per index the address and the BLS public key, then
// f. "" when identical. A missing or unserializable key on either side is a
// difference, never equal to another missing key.
func validatorSetDiff(set *ValidatorSet, validators []ValidatorInfo, f uint32) string {
	if uint32(len(validators)) != set.Len() {
		return fmt.Sprintf("%d validators, genesis has %d", len(validators), set.Len())
	}
	for i, v := range validators {
		idx := ValidatorIndex(i)
		addr, _ := set.GetAddress(idx)
		if v.Address != addr {
			return fmt.Sprintf("validator %d address %s, genesis has %s", i, v.Address.Hex(), addr.Hex())
		}
		pk, _ := set.GetPublicKey(idx)
		got, want := publicKeyBytes(v.PublicKey), publicKeyBytes(pk)
		if len(got) == 0 || len(want) == 0 || !bytes.Equal(got, want) {
			return fmt.Sprintf("validator %d BLS key %x, genesis has %x", i, got, want)
		}
	}
	if f != set.FaultTolerance() {
		return fmt.Sprintf("f %d, genesis has %d", f, set.FaultTolerance())
	}
	return ""
}

// publicKeyBytes is the serialized key, nil for a missing key: a nil
// interface, or a typed nil whose Marshal returns nil or panics.
func publicKeyBytes(pk interface{ Marshal() []byte }) (out []byte) {
	if pk == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			out = nil
		}
	}()
	return pk.Marshal()
}

// checkProfile1FaultTolerance refuses a profile-1 set whose f is not
// ⌊(n - 1)/3⌋.
func checkProfile1FaultTolerance(set *ValidatorSet) error {
	if set == nil {
		return nil
	}
	if want := (set.Len() - min(set.Len(), 1)) / 3; set.FaultTolerance() != want {
		return fmt.Errorf("%w: n %d, f %d, want %d", ErrProfile1FaultTolerance, set.Len(), set.FaultTolerance(), want)
	}
	return nil
}

// SetProfile1 puts the engine in profile-1 mode with set, the chain's fixed
// genesis validator set. Call before Start. A set whose f is not
// ⌊(n - 1)/3⌋ is a programming error here (InitEngine refuses it with
// ErrProfile1FaultTolerance before it gets this far) and panics.
func (e *ConsensusEngine) SetProfile1(set *ValidatorSet) {
	if err := checkProfile1FaultTolerance(set); err != nil {
		panic(err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.p1Set = set
	e.p1SetHint.Store(set)
	// The two-phase gate is profile 1's only vote shape (A13).
	e.twoPhaseVote = set != nil || e.twoPhaseVote
	// Profile 1 arms the effective base derived from the genesis (no
	// adaptive base; see Pacemaker.SetFixedBase).
	if set != nil && e.pacemaker != nil {
		e.pacemaker.SetFixedBase(true)
	}
}

// profile1 reports whether the engine runs profile-1 rules.
func (e *ConsensusEngine) profile1() bool { return e.p1Set != nil }

// noteProfile1HeaderView records the view a checked block header carries
// (AM38 item 6). Called by the vote-time header check, which every
// profile-1 block passes before the engine hears it was checked, and by
// Seal for this node's own blocks (read back by onBlockReady).
func (e *ConsensusEngine) noteProfile1HeaderView(blockHash types.Hash, view ViewNumber) {
	e.noteProfile1Header(blockHash, view, types.Hash{})
}

// noteProfile1Header is noteProfile1HeaderView that also records the
// block's parent when it is known (non-zero). Seal and the restart
// re-proposal pass it for this node's own blocks: onBlockReady requires the
// parent of the block it proposes to be positively known. A zero parent
// never erases a recorded one.
func (e *ConsensusEngine) noteProfile1Header(blockHash types.Hash, view ViewNumber, parent types.Hash) {
	e.p1HeaderMu.Lock()
	defer e.p1HeaderMu.Unlock()
	if e.p1HeaderViews == nil {
		e.p1HeaderViews = make(map[types.Hash]ViewNumber)
	}
	if _, known := e.p1HeaderViews[blockHash]; !known {
		if len(e.p1HeaderFIFO) >= MaxImportedBlocks {
			delete(e.p1HeaderViews, e.p1HeaderFIFO[0])
			delete(e.p1HeaderParents, e.p1HeaderFIFO[0])
			e.p1HeaderFIFO = e.p1HeaderFIFO[1:]
		}
		e.p1HeaderFIFO = append(e.p1HeaderFIFO, blockHash)
	}
	e.p1HeaderViews[blockHash] = view
	if parent != (types.Hash{}) {
		if e.p1HeaderParents == nil {
			e.p1HeaderParents = make(map[types.Hash]types.Hash)
		}
		e.p1HeaderParents[blockHash] = parent
	}
}

// profile1OwnParent returns the parent recorded for blockHash by
// noteProfile1Header.
func (e *ConsensusEngine) profile1OwnParent(blockHash types.Hash) (types.Hash, bool) {
	e.p1HeaderMu.Lock()
	defer e.p1HeaderMu.Unlock()
	p, ok := e.p1HeaderParents[blockHash]
	return p, ok
}

// profile1HeaderView returns the recorded header view of blockHash.
func (e *ConsensusEngine) profile1HeaderView(blockHash types.Hash) (ViewNumber, bool) {
	e.p1HeaderMu.Lock()
	defer e.p1HeaderMu.Unlock()
	v, ok := e.p1HeaderViews[blockHash]
	return v, ok
}

// profile1SameProposer reports whether the leader of headerView is the
// leader of view on the fixed genesis set (AM38 item 6 clarification). With
// B2 (seal by leader(header.view)) and B3 (coinbase = leader(header.view)),
// a block whose header view has the proposal view's leader was built and
// sealed by the proposer itself, possibly in an earlier view of its tenure.
func (e *ConsensusEngine) profile1SameProposer(headerView, view ViewNumber) bool {
	return e.LeaderForView(headerView, e.p1Set) == e.LeaderForView(view, e.p1Set)
}

// profile1HeaderViewInRange is the AM38 item 6 vote rule with its
// proposer clarification: on profile 1 the Round-1 vote for view's proposal
// requires justify.view < header.view <= view AND leader(header.view) ==
// leader(view). A fresh proposal has header.view == view; a re-proposal (F6)
// keeps the header the proposer sealed in an earlier view of its own tenure.
// A header at or below the justify view, or above the proposal view, is
// refused and counted under n42_blocks_refused_total{reason="header_view"};
// an in-range header sealed by another leader (B1, B2, B3, E6) is refused
// and counted under
// hotstuff_votes_refused_total{reason="not_proposer_block",round="prepare"}.
// A block with no recorded header view has not passed the vote-time header
// check and gets no vote either, nor does a view without a recorded
// proposal justify. Caller must hold e.mu.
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
	if !(justifyView < headerView && headerView <= view) {
		if e.p1HeaderViewRefused != view {
			e.p1HeaderViewRefused = view
			countProfile1HeaderViewRefusal()
			log.Warn("profile 1: vote REFUSED, block header view outside (justify view, proposal view]",
				"view", view, "headerView", headerView, "justifyView", justifyView, "blockHash", blockHash)
		}
		return false
	}
	if !e.profile1SameProposer(headerView, view) {
		// In range, but sealed by the leader of headerView (B2), who is
		// not this view's proposer (B1, B3, E6).
		if e.p1HeaderViewRefused != view {
			e.p1HeaderViewRefused = view
			metricVoteRefused("not_proposer_block", "prepare").Inc()
			log.Warn("profile 1: vote REFUSED, block was not built and sealed by the proposer",
				"view", view, "headerView", headerView, "blockHash", blockHash)
		}
		return false
	}
	return true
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
