// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Validator set types and lookup helpers for HotStuff-2.
// ValidatorInfo pairs an Address with a BLS public key. The package
// provides sorted-set helpers backed by bytes.Compare for
// deterministic committee ordering, plus membership and leader
// selection utilities consumed by rotor.go and quorum.go.

package hotstuff

import (
	"bytes"
	"fmt"
	"os"
	"sort"
	"strconv"
	"sync/atomic"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/params"
)

// ValidatorInfo holds the address and BLS public key of a validator.
type ValidatorInfo struct {
	Address   types.Address
	PublicKey common.PublicKey
}

// ValidatorSet manages the active validator set for consensus.
// Validators are indexed by position (0..n-1). The set is fixed within an epoch.
type ValidatorSet struct {
	validators     []ValidatorInfo
	faultTolerance uint32 // f = (n-1)/3
	// id memoizes SetID; the validators slice is never mutated after
	// construction, so the digest is computed at most once per set.
	id atomic.Pointer[types.Hash]
}

// NewValidatorSet creates a new validator set.
// faultTolerance should be (n-1)/3 for BFT safety.
func NewValidatorSet(validators []ValidatorInfo, faultTolerance uint32) *ValidatorSet {
	entries := make([]ValidatorInfo, len(validators))
	copy(entries, validators)
	return &ValidatorSet{
		validators:     entries,
		faultTolerance: faultTolerance,
	}
}

// Len returns the number of validators.
func (vs *ValidatorSet) Len() uint32 {
	return uint32(len(vs.validators))
}

// IsEmpty returns true if the set is empty.
func (vs *ValidatorSet) IsEmpty() bool {
	return len(vs.validators) == 0
}

// QuorumSize returns the minimum number of votes for a quorum: n - f.
//
// For the canonical n = 3f+1 this equals 2f+1, but for any n > 3f+1 (e.g. after
// a validator is added by reconfiguration) 2f+1 no longer guarantees quorum
// intersection. Two quorums of size q intersect in at least 2q - n nodes, and
// safety needs that intersection to contain an honest node (> f), i.e.
// q >= (n + f + 1) / 2 — satisfied by q = n - f whenever n >= 3f+1. Using 2f+1
// for e.g. n = 8, f = 2 (q = 5) lets two quorums intersect in only 2 = f nodes,
// so two conflicting blocks could both gather a "quorum" and commit.
func (vs *ValidatorSet) QuorumSize() int {
	n := len(vs.validators)
	f := int(vs.faultTolerance)
	q := n - f
	if q < 1 {
		// Degenerate/empty set: keep the quorum unreachable-by-zero so an
		// empty vote set never satisfies it.
		return 1
	}
	return q
}

// FaultTolerance returns f.
func (vs *ValidatorSet) FaultTolerance() uint32 {
	return vs.faultTolerance
}

// SetID is the v1.4 set_id of the set: keccak256 of the 48-byte compressed
// public keys in index order (V14-3). ok is false when a validator has no
// public key; such a set has no identity and nothing is keyed on it.
func (vs *ValidatorSet) SetID() (id types.Hash, ok bool) {
	if p := vs.id.Load(); p != nil {
		return *p, true
	}
	h := crypto.NewKeccakState()
	for _, v := range vs.validators {
		if v.PublicKey == nil {
			return types.Hash{}, false
		}
		h.Write(v.PublicKey.Marshal())
	}
	_, _ = h.Read(id[:])
	vs.id.Store(&id)
	return id, true
}

// GetPublicKey returns the BLS public key for a validator by index.
func (vs *ValidatorSet) GetPublicKey(index ValidatorIndex) (common.PublicKey, error) {
	if int(index) >= len(vs.validators) {
		return nil, &UnknownValidatorError{Index: index, SetSize: vs.Len()}
	}
	return vs.validators[index].PublicKey, nil
}

// GetAddress returns the address for a validator by index.
func (vs *ValidatorSet) GetAddress(index ValidatorIndex) (types.Address, error) {
	if int(index) >= len(vs.validators) {
		return types.Address{}, &UnknownValidatorError{Index: index, SetSize: vs.Len()}
	}
	return vs.validators[index].Address, nil
}

// Contains checks if a validator index is valid.
func (vs *ValidatorSet) Contains(index ValidatorIndex) bool {
	return int(index) < len(vs.validators)
}

// FindByAddress returns the validator index for the given address, or -1 if not found.
func (vs *ValidatorSet) FindByAddress(addr types.Address) int {
	for i, v := range vs.validators {
		if v.Address == addr {
			return i
		}
	}
	return -1
}

// IndexOfPublicKey returns the validator index for the given BLS public key, or -1 if not found.
// Used by SyncLocalValidatorIndex at epoch transitions (Rust: index_of_public_key).
func (vs *ValidatorSet) IndexOfPublicKey(pk common.PublicKey) int {
	if pk == nil {
		return -1
	}
	target := pk.Marshal()
	for i, v := range vs.validators {
		if v.PublicKey != nil && bytes.Equal(v.PublicKey.Marshal(), target) {
			return i
		}
	}
	return -1
}

// Addresses returns a sorted list of all validator addresses.
func (vs *ValidatorSet) Addresses() []types.Address {
	addrs := make([]types.Address, len(vs.validators))
	for i, v := range vs.validators {
		addrs[i] = v.Address
	}
	sort.Slice(addrs, func(i, j int) bool {
		return bytes.Compare(addrs[i][:], addrs[j][:]) < 0
	})
	return addrs
}

// Clone returns a deep copy of the validator set.
func (vs *ValidatorSet) Clone() *ValidatorSet {
	entries := make([]ValidatorInfo, len(vs.validators))
	copy(entries, vs.validators)
	return &ValidatorSet{
		validators:     entries,
		faultTolerance: vs.faultTolerance,
	}
}

// leaderTenure is how many consecutive views one validator leads before the
// rotation moves on: N42_HOTSTUFF_LEADER_TENURE, default 1 (leader = view %
// n, the classic round-robin). Consensus-visible: every validator must run
// the same value. With a tenure above 1 the leader that just sealed view v
// is also the leader of v+1, so its speculative build of v+1 (on its own
// in-memory post-state of v) overlaps the followers' import of v instead of
// waiting behind it; a leader that times out keeps the view for the rest of
// its tenure unless rotate-on-timeout is active (see ViewAfterTimeout).
var leaderTenure = func() uint64 {
	if v := os.Getenv("N42_HOTSTUFF_LEADER_TENURE"); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil && n >= 1 {
			return n
		}
	}
	return 1
}()

// rotateOnTimeoutEnv is the bench-only override of the chainspec's
// hotstuff.rotateOnTimeoutView: N42_HOTSTUFF_ROTATE_ON_TIMEOUT=1 (or true)
// enables rotate-on-timeout from the first view, =0 (or false) disables it,
// unset defers to the chainspec. Consensus-visible: every member of a
// network must run the same value, so production sets the chainspec field.
func rotateOnTimeoutEnv() (set, on bool) {
	switch os.Getenv("N42_HOTSTUFF_ROTATE_ON_TIMEOUT") {
	case "1", "true", "TRUE", "on":
		return true, true
	case "0", "false", "FALSE", "off":
		return true, false
	}
	return false, false
}

// rotateOnTimeoutSetting resolves the rotate-on-timeout activation from the
// env override, then the chainspec field. It returns whether the rule is on
// and the first TC view it applies to.
func rotateOnTimeoutSetting(cfg *params.HotStuffConfig) (bool, ViewNumber) {
	if set, on := rotateOnTimeoutEnv(); set {
		return on, 0
	}
	if cfg != nil && cfg.RotateOnTimeoutView != nil {
		return true, *cfg.RotateOnTimeoutView
	}
	return false, 0
}

// rotateOnTimeoutFor is rotateOnTimeoutSetting with the chain's profile
// applied first: under Profile 1 the rule holds from view 0 and no env
// override is read (one set is refused at start-up, P3).
func rotateOnTimeoutFor(chainConfig *params.ChainConfig, cfg *params.HotStuffConfig) (bool, ViewNumber) {
	if chainConfig.IsProfile1() {
		on, from := chainConfig.HotStuffRotateOnTimeout()
		return on, from
	}
	return rotateOnTimeoutSetting(cfg)
}

// LeaderTenure reports the configured consecutive-view tenure.
func LeaderTenure() uint64 { return leaderTenure }

// LeaderForView returns the leader's validator index for the given view:
// round-robin over the set, each validator holding leaderTenure views.
func LeaderForView(view ViewNumber, vs *ValidatorSet) ValidatorIndex {
	return LeaderForViewWithTenure(view, vs, 1)
}

// LeaderForViewWithTenure matches n42-rs: (view / max(tenure, 1)) % n.
// Tenure is a chainspec rule, independent of validator-set epoch changes.
func LeaderForViewWithTenure(view ViewNumber, vs *ValidatorSet, tenure uint64) ValidatorIndex {
	if vs.IsEmpty() {
		return 0
	}
	return ValidatorIndex((view / max(tenure, 1)) % uint64(vs.Len()))
}

// MaxCertView is the last view, 2^64-1. Under AM34 a QC or TC for it is
// invalid: no client signs, accepts or advances past it, and the view after
// a TC for it is undefined (a wrapped successor would be view 0).
const MaxCertView ViewNumber = ^ViewNumber(0)

// certViewValid reports whether a QC/TC may be formed for view (AM34).
func certViewValid(view ViewNumber) bool { return view != MaxCertView }

// ViewAfterTimeout is the view a validator enters once it holds a timeout
// certificate for tcView (rotate-on-timeout rule, consensus-visible).
//
// It is defined only for tcView < MaxCertView (AM34). For MaxCertView it
// returns MaxCertView instead of wrapping to 0, so it never moves a caller
// backwards; such a TC is rejected by verification and by every engine
// caller before this is reached.
//
// The leader schedule itself stays the pure grid (view / tenure) % n; the
// rule moves the view instead. Without rotation (rotate=false), or with a
// tenure of one, the next view is tcView+1, the classic HotStuff view change.
// With rotation the next view is the first view of the NEXT tenure window,
// (tcView/tenure + 1) * tenure, so a timed-out leader loses the rest of its
// tenure and the next validator in rotation leads a full, fresh tenure.
// Because the leader stays a function of the view alone, every follower
// (proposal check, vote routing, NewView check, TC/QC aggregation) agrees
// with no extra state, and a restart recomputes the same leader from the
// persisted view.
//
// The jump never crosses an epoch boundary: epoch transitions (validator-set
// changes) fire only on the exact boundary view b (b-1 divisible by
// epochLength), so when epochs are enabled the target is clamped to the
// first boundary above tcView. The boundary view is then entered normally;
// if its grid leader is the one that timed out, one more timeout moves on.
func ViewAfterTimeout(tcView ViewNumber, tenure, epochLength uint64, rotate bool) ViewNumber {
	if !certViewValid(tcView) {
		return MaxCertView
	}
	next := tcView + 1
	if !rotate || tenure <= 1 {
		return next
	}
	window := tcView/tenure + 1
	target := window * tenure
	if target/tenure != window || target < next { // overflow: stay classic
		return next
	}
	if epochLength > 0 && tcView >= 1 {
		boundary := ((tcView-1)/epochLength+1)*epochLength + 1
		if boundary > tcView && boundary < target {
			target = boundary
		}
	}
	return target
}

// IsLeader checks if the given validator is the leader for the given view.
func IsLeader(validatorIndex ValidatorIndex, view ViewNumber, vs *ValidatorSet) bool {
	return LeaderForView(view, vs) == validatorIndex
}

// EpochManager manages validator set transitions across epochs.
type EpochManager struct {
	epochLength    uint64
	currentEpoch   uint64
	currentSet     *ValidatorSet
	nextSet        *ValidatorSet
	historicalSets map[uint64]*ValidatorSet

	// Cross-boundary QC/TC verification: a certificate formed at a view before the
	// current set took effect must be verified against the set that was active
	// then. prevSet is the set active immediately before the last change, and
	// setSinceView is the boundary view at which currentSet took effect. Because
	// set changes are at least one epoch apart and certificates are ~1 view old,
	// the immediately previous set covers every legitimate cross-boundary check.
	prevSet      *ValidatorSet
	setSinceView uint64

	// setSinceEpoch is the first epoch in which currentSet is known to have
	// been active. Every epoch in [setSinceEpoch, currentEpoch] uses
	// currentSet: AdvanceEpoch carries the set forward across a boundary with
	// nothing staged, because no reconfiguration was committed for it.
	setSinceEpoch uint64
	// setSinceUnsure is set when setSinceEpoch is not known to be the epoch in
	// which currentSet was ACTIVATED: a restored active record that does not
	// say so (written before AM50, or merged from one), or a clamp. Then no
	// epoch of currentSet is exact (AM50-1c (i)). The zero value (genesis, a
	// set activated here, a tagged record) is exact.
	setSinceUnsure bool
	// nextSetEpoch is the epoch nextSet was staged for: currentEpoch+1 when
	// staged here, the record's own epoch when restored (AM50-1c (i), F2).
	nextSetEpoch uint64
	// spans keeps the epoch ranges of the most recent replaced sets, so strict
	// (sync) verification still resolves carried-forward epochs just before a
	// set change. Bounded by maxHistoricalEpochs.
	spans []epochSpan
	// fixedSet pins the genesis validator set (Profile 1, standard AM5): no
	// next set is ever staged, whatever its source. Set once at engine init.
	fixedSet bool

	// published mirrors currentSet for lock-free readers outside the
	// engine (PublishedValidatorSet). It is stored at every point that
	// assigns currentSet, in the same critical section.
	published atomic.Pointer[ValidatorSet]
}

// epochSpan is a closed epoch range in which one validator set was active.
type epochSpan struct {
	from, to uint64
	set      *ValidatorSet
}

// SetFixedSet pins the current validator set: every later StageNextEpoch is
// refused. Profile 1 runs on the genesis set (standard AM5).
func (em *EpochManager) SetFixedSet() { em.fixedSet = true }

// FixedSet reports whether the validator set is pinned.
func (em *EpochManager) FixedSet() bool { return em.fixedSet }

const maxHistoricalEpochs = 3

// NewEpochManager creates an EpochManager with epochs disabled (single static validator set).
func NewEpochManager(validatorSet *ValidatorSet) *EpochManager {
	return publishedEM(&EpochManager{
		epochLength:    0,
		currentEpoch:   0,
		currentSet:     validatorSet,
		historicalSets: make(map[uint64]*ValidatorSet),
	})
}

// NewEpochManagerWithLength creates an EpochManager with epoch transitions enabled.
func NewEpochManagerWithLength(validatorSet *ValidatorSet, epochLength uint64) *EpochManager {
	return publishedEM(&EpochManager{
		epochLength:    epochLength,
		currentEpoch:   0,
		currentSet:     validatorSet,
		historicalSets: make(map[uint64]*ValidatorSet),
	})
}

// EpochLength returns the epoch length (0 = disabled).
func (em *EpochManager) EpochLength() uint64 {
	return em.epochLength
}

// CurrentEpoch returns the current epoch number.
func (em *EpochManager) CurrentEpoch() uint64 {
	return em.currentEpoch
}

// CurrentValidatorSet returns the active validator set.
func (em *EpochManager) CurrentValidatorSet() *ValidatorSet {
	return em.currentSet
}

// PublishedValidatorSet returns the active validator set without the
// engine's lock: the same pointer CurrentValidatorSet returns, published in
// the critical section that changes it, so a reader sees a change no later
// than a locked reader that starts after it.
func (em *EpochManager) PublishedValidatorSet() *ValidatorSet {
	return em.published.Load()
}

func publishedEM(em *EpochManager) *EpochManager {
	em.published.Store(em.currentSet)
	return em
}

// NewEpochManagerFromEpoch creates an EpochManager starting at a non-genesis epoch.
// Used for snapshot/checkpoint start (Rust: EpochManager::from_epoch).
func NewEpochManagerFromEpoch(validatorSet *ValidatorSet, epochLength, startEpoch uint64) *EpochManager {
	return publishedEM(&EpochManager{
		epochLength:    epochLength,
		currentEpoch:   startEpoch,
		currentSet:     validatorSet,
		historicalSets: make(map[uint64]*ValidatorSet),
		setSinceEpoch:  startEpoch,
	})
}

// NewEpochManagerFromSchedule rebuilds an EpochManager with historical sets
// from an epoch schedule. Used for node restart recovery (Rust: from_schedule).
func NewEpochManagerFromSchedule(schedule *EpochSchedule, currentEpoch, epochLength uint64) (*EpochManager, error) {
	if schedule == nil {
		return nil, fmt.Errorf("nil epoch schedule")
	}

	// Find the entry for the current epoch
	entry := schedule.GetForEpoch(currentEpoch)
	if entry == nil {
		return nil, fmt.Errorf("no schedule entry for epoch %d", currentEpoch)
	}

	validators, err := entry.ParseValidators()
	if err != nil {
		return nil, fmt.Errorf("parse current epoch validators: %w", err)
	}

	f := uint32((len(validators) - 1) / 3)
	currentSet := NewValidatorSet(validators, f)

	em := &EpochManager{
		epochLength:    epochLength,
		currentEpoch:   currentEpoch,
		currentSet:     currentSet,
		historicalSets: make(map[uint64]*ValidatorSet),
		setSinceEpoch:  currentEpoch,
	}
	em.published.Store(currentSet)

	// Rebuild historical sets from recovery window
	startRecovery := uint64(0)
	if currentEpoch > maxHistoricalEpochs {
		startRecovery = currentEpoch - maxHistoricalEpochs
	}
	for _, histEntry := range schedule.RecoveryWindow(startRecovery, currentEpoch-1) {
		histValidators, err := histEntry.ParseValidators()
		if err != nil {
			log.Warn("skip historical epoch", "epoch", histEntry.Epoch, "err", err)
			continue
		}
		histF := uint32((len(histValidators) - 1) / 3)
		em.historicalSets[histEntry.Epoch] = NewValidatorSet(histValidators, histF)
	}

	return em, nil
}

// StagedEpochInfo returns the staged next epoch info for persistence.
// Returns (epoch, validators, f, ok). ok=false if nothing staged.
func (em *EpochManager) StagedEpochInfo() (uint64, []ValidatorInfo, uint32, bool) {
	if em.nextSet == nil {
		return 0, nil, 0, false
	}
	nextEpoch := em.nextSetEpoch
	validators := make([]ValidatorInfo, em.nextSet.Len())
	for i := uint32(0); i < em.nextSet.Len(); i++ {
		addr, _ := em.nextSet.GetAddress(ValidatorIndex(i))
		pk, _ := em.nextSet.GetPublicKey(ValidatorIndex(i))
		validators[i] = ValidatorInfo{Address: addr, PublicKey: pk}
	}
	return nextEpoch, validators, em.nextSet.FaultTolerance(), true
}

// PreStageFromSchedule looks up the next epoch in the schedule and stages it.
// Called after AdvanceEpoch to pre-stage the following epoch.
func (em *EpochManager) PreStageFromSchedule(schedule *EpochSchedule) bool {
	if schedule == nil || em.nextSet != nil {
		return false
	}
	nextEpoch := em.currentEpoch + 1
	entry := schedule.GetForEpoch(nextEpoch)
	if entry == nil || entry.Epoch != nextEpoch {
		return false
	}
	validators, err := entry.ParseValidators()
	if err != nil {
		log.Warn("failed to parse scheduled validators", "epoch", nextEpoch, "err", err)
		return false
	}
	f := uint32((len(validators) - 1) / 3)
	em.StageNextEpoch(validators, f)
	log.Info("Pre-staged next epoch from schedule", "epoch", nextEpoch, "validators", len(validators))
	return true
}

// EpochsEnabled returns true if epoch transitions are active.
func (em *EpochManager) EpochsEnabled() bool {
	return em.epochLength > 0
}

// EpochForView computes which epoch a given view belongs to.
func (em *EpochManager) EpochForView(view uint64) uint64 {
	if em.epochLength == 0 {
		return 0
	}
	if view == 0 {
		return 0
	}
	return (view - 1) / em.epochLength
}

// FindValidatorSetByLen returns any known validator set whose size equals n
// (current, previous, staged-next, or a historical set), or nil. Used as the
// size-matching fallback when the view-derived set's size does not match a
// certificate's signer bitmap — epoch drift. The caller's BLS check confirms the
// match, so returning a same-sized wrong set cannot admit an invalid certificate.
func (em *EpochManager) FindValidatorSetByLen(n uint32) *ValidatorSet {
	if em.currentSet != nil && em.currentSet.Len() == n {
		return em.currentSet
	}
	if em.prevSet != nil && em.prevSet.Len() == n {
		return em.prevSet
	}
	if em.nextSet != nil && em.nextSet.Len() == n {
		return em.nextSet
	}
	for _, set := range em.historicalSets {
		if set.Len() == n {
			return set
		}
	}
	return nil
}

// SeedCurrentEpoch aligns the epoch counter with a recovered view after a
// mid-chain restart. Without it the manager stays at currentEpoch=0 while the
// restored view is far ahead, so historicalSets (keyed by currentEpoch in
// AdvanceEpoch) would never match the EpochForView(view) lookups in
// ValidatorSetForView, and every historical resolution would silently fall back
// to currentSet. Fast-forwarding is safe when no validator-set change happened
// at or before this view — the case for a chain enabling epochs for the first
// time, whose set has been static — so no historical set is lost. Moving
// forward carries the current set over the skipped epochs exactly as
// AdvanceEpoch does with nothing staged; a staged set whose epoch the
// recovered view has reached is activated at the boundary of ITS epoch (the
// record's, AM50 F2), one staged for a later epoch stays staged, and one for
// an epoch the active set already covers is dropped. Returns true when that activation changed the set. No-op
// when epochs are disabled. Must be called under the engine lock.
func (em *EpochManager) SeedCurrentEpoch(view uint64) bool {
	if em.epochLength == 0 {
		return false
	}
	target := em.EpochForView(view)
	changed := false
	if em.nextSet != nil && em.nextSetEpoch <= em.setSinceEpoch {
		// A staged record for an epoch the active set already covers is stale.
		em.nextSet, em.nextSetEpoch = nil, 0
	}
	if em.nextSet != nil && em.nextSetEpoch <= target && em.nextSetEpoch > em.currentEpoch {
		// Activate the staged set at the boundary of ITS epoch; the epochs
		// before it carried the current set.
		em.currentEpoch = em.nextSetEpoch - 1
		changed = em.AdvanceEpoch(em.BoundaryViewForEpoch(em.nextSetEpoch))
	}
	em.currentEpoch = target
	if em.setSinceEpoch > em.currentEpoch {
		em.setSinceEpoch = em.currentEpoch
		em.setSinceUnsure = true
	}
	return changed
}

// IsEpochBoundary checks if a given view is the first view of a new epoch.
func (em *EpochManager) IsEpochBoundary(view uint64) bool {
	if em.epochLength == 0 || view <= 1 {
		return false
	}
	return (view-1)%em.epochLength == 0
}

// ValidatorSetForView returns the validator set for verifying QCs at the given view.
// Resolves: current epoch → currentSet, next epoch → staged nextSet (if available),
// historical epoch → historicalSets, fallback → currentSet.
func (em *EpochManager) ValidatorSetForView(view uint64) *ValidatorSet {
	if em.epochLength == 0 {
		return em.currentSet
	}
	// Recent boundary crossing (the common consensus case): a certificate whose
	// view predates the current set's activation must use the previous set. This
	// is what keeps QC/TC verification correct across a validator-set change —
	// verifying a pre-boundary QC against the new set fails with a signer-bitmap
	// length mismatch and stalls the chain.
	if view >= em.setSinceView {
		return em.currentSet
	}
	if em.prevSet != nil {
		return em.prevSet
	}
	// Deeper history (e.g. re-verifying old headers): best-effort epoch-keyed sets.
	if set, ok := em.historicalSets[em.EpochForView(view)]; ok {
		return set
	}
	return em.currentSet
}

// ExactValidatorSetForView returns the validator set of view when this
// manager knows it exactly (AM50-1c (i)), and ok=false otherwise. Exact
// means one of:
//   - fixed membership: a pinned set (SetFixedSet, profile 1) or epochs
//     disabled (a single static set);
//   - the epoch in which the current set took effect (setSinceEpoch): the
//     genesis set for epoch 0, a set activated from a staged (committed)
//     change, or a persisted active-epoch record, which is only written
//     when a set changes;
//   - the next epoch when a set is staged for it.
//
// A set carried forward across an epoch boundary on the assumption that
// nothing changed (an epoch above setSinceEpoch with nothing staged for
// it), an older epoch, or anything further ahead is not exact: a check
// against it is not authoritative. Unlike ValidatorSetForView this never
// falls back to the current set.
func (em *EpochManager) ExactValidatorSetForView(view uint64) (*ValidatorSet, bool) {
	if em.fixedSet || em.epochLength == 0 {
		return em.currentSet, em.currentSet != nil
	}
	epoch := em.EpochForView(view)
	if !em.setSinceUnsure && epoch == em.setSinceEpoch && epoch <= em.currentEpoch && em.currentSet != nil {
		return em.currentSet, true
	}
	// A staged set is exact only for the epoch it was staged for, and only
	// when that is the next epoch now.
	if em.nextSet != nil && epoch == em.nextSetEpoch && em.nextSetEpoch == em.currentEpoch+1 {
		return em.nextSet, true
	}
	return nil, false
}

// StageNextEpoch stages a new validator set for the next epoch.
// A pinned set (SetFixedSet) refuses it.
func (em *EpochManager) StageNextEpoch(validators []ValidatorInfo, faultTolerance uint32) {
	if em.fixedSet {
		log.Warn("Refused to stage a validator set change: the validator set is fixed (profile 1)", "validators", len(validators))
		return
	}
	em.nextSet = NewValidatorSet(validators, faultTolerance)
	em.nextSetEpoch = em.currentEpoch + 1
}

// RestoreStagedEpoch re-stages a persisted staged set for the epoch its
// record names (not for currentEpoch+1): SeedCurrentEpoch activates it at
// that epoch's boundary, and it is exact only while that epoch is next.
// A pinned set refuses it like StageNextEpoch.
func (em *EpochManager) RestoreStagedEpoch(epoch uint64, validators []ValidatorInfo, faultTolerance uint32) {
	if em.fixedSet {
		log.Warn("Refused to stage a validator set change: the validator set is fixed (profile 1)", "validators", len(validators))
		return
	}
	em.nextSet = NewValidatorSet(validators, faultTolerance)
	em.nextSetEpoch = epoch
}

// ActiveSetInfo returns the active set with the epoch it was ACTIVATED in
// (setSinceEpoch) and whether that epoch is known to be the activation
// epoch, for the persisted active record. Unlike CurrentEpochInfo it never
// reports a carried epoch, so a restored record cannot make a carried set
// exact (AM50-1c (i), F1).
func (em *EpochManager) ActiveSetInfo() (epoch uint64, validators []ValidatorInfo, f uint32, activation, ok bool) {
	_, vals, f, ok := em.CurrentEpochInfo()
	if !ok {
		return 0, nil, 0, false, false
	}
	return em.setSinceEpoch, vals, f, !em.setSinceUnsure, true
}

// HasStagedNext returns whether a next epoch validator set has been staged.
func (em *EpochManager) HasStagedNext() bool {
	return em.nextSet != nil
}

// CurrentEpochInfo returns the active validator set's epoch, members and fault
// tolerance, for persistence across restarts. ok is false only if there is no set.
func (em *EpochManager) CurrentEpochInfo() (uint64, []ValidatorInfo, uint32, bool) {
	if em.currentSet == nil {
		return 0, nil, 0, false
	}
	validators := make([]ValidatorInfo, em.currentSet.Len())
	for i := uint32(0); i < em.currentSet.Len(); i++ {
		addr, _ := em.currentSet.GetAddress(ValidatorIndex(i))
		pk, _ := em.currentSet.GetPublicKey(ValidatorIndex(i))
		validators[i] = ValidatorInfo{Address: addr, PublicKey: pk}
	}
	return em.currentEpoch, validators, em.currentSet.FaultTolerance(), true
}

// RestoreActiveSet replaces the current validator set with a persisted one after a
// restart. Reconfiguration is in-memory only, so without this a restarted node
// reverts to the genesis set and can no longer verify QCs signed by the reconfigured
// set (observed as a "signers bitmap length mismatch" that stalls the chain). The
// outgoing set is retained as prevSet so size-matching still resolves certificates
// from just before the last change.
//
// A pinned set (SetFixedSet, profile 1) is never replaced: a record that
// differs from it is refused with ErrProfile1PersistedSet, and an identical
// one changes nothing (not even the epoch, which on profile 1 comes only
// from the recovered view via SeedCurrentEpoch). The caller must handle
// the error.
func (em *EpochManager) RestoreActiveSet(epoch uint64, validators []ValidatorInfo, f uint32) error {
	return em.RestoreActiveRecord(epoch, validators, f, true)
}

// RestoreActiveRecord is RestoreActiveSet for a persisted record: activation
// says whether the record's epoch is known to be the epoch the set was
// activated in (an AM50-tagged record). Without it the set is restored but
// no epoch of it is exact.
func (em *EpochManager) RestoreActiveRecord(epoch uint64, validators []ValidatorInfo, f uint32, activation bool) error {
	if em.fixedSet {
		if diff := validatorSetDiff(em.currentSet, validators, f); diff != "" {
			log.Warn("Refused to restore a validator set: the validator set is fixed (profile 1)", "epoch", epoch, "diff", diff)
			return fmt.Errorf("%w: restore of epoch %d: %s", ErrProfile1PersistedSet, epoch, diff)
		}
		return nil
	}
	newSet := NewValidatorSet(validators, f)
	if em.currentSet != nil && em.currentSet.Len() != newSet.Len() {
		em.prevSet = em.currentSet
	}
	em.currentSet = newSet
	em.published.Store(newSet)
	em.currentEpoch = epoch
	em.setSinceEpoch = epoch
	em.setSinceUnsure = !activation
	return nil
}

// PeekNextSet returns the staged next-epoch validator set without activating it
// (nil if none is staged). Staging happens at CommitQC time, so this set is
// available for QC verification before the epoch boundary — a catching-up node
// can verify post-boundary blocks against it via FindValidatorSetByLen.
func (em *EpochManager) PeekNextSet() *ValidatorSet {
	return em.nextSet
}

// AdvanceEpoch moves the manager into the next epoch at boundaryView. With a
// staged set it activates that set and returns true (the set changed). With
// nothing staged no reconfiguration was committed for this boundary, so the
// current set stays active: the epoch counter still advances (keeping
// currentEpoch == EpochForView of the current view) and false is returned.
func (em *EpochManager) AdvanceEpoch(boundaryView uint64) bool {
	if em.nextSet == nil || em.nextSetEpoch > em.currentEpoch+1 {
		em.currentEpoch++
		return false
	}
	em.historicalSets[em.currentEpoch] = em.currentSet.Clone()
	em.trimHistorical()
	em.spans = append(em.spans, epochSpan{from: em.setSinceEpoch, to: em.currentEpoch, set: em.currentSet})
	if len(em.spans) > maxHistoricalEpochs {
		em.spans = em.spans[len(em.spans)-maxHistoricalEpochs:]
	}
	// Retain the outgoing set for cross-boundary certificate verification: QCs/TCs
	// formed at views < boundaryView carry a signer bitmap sized to this set.
	em.prevSet = em.currentSet
	em.setSinceView = boundaryView
	em.currentEpoch++
	em.setSinceEpoch = em.currentEpoch
	em.setSinceUnsure = false
	em.currentSet = em.nextSet
	em.published.Store(em.currentSet)
	em.nextSet = nil
	em.nextSetEpoch = 0
	return true
}

// BoundaryViewForEpoch returns the first view of epoch (0 when epochs are
// disabled or for epoch 0).
func (em *EpochManager) BoundaryViewForEpoch(epoch uint64) uint64 {
	if em.epochLength == 0 || epoch == 0 {
		return 0
	}
	return epoch*em.epochLength + 1
}

func (em *EpochManager) trimHistorical() {
	for len(em.historicalSets) > maxHistoricalEpochs {
		var oldest uint64
		first := true
		for epoch := range em.historicalSets {
			if first || epoch < oldest {
				oldest = epoch
				first = false
			}
		}
		if !first {
			delete(em.historicalSets, oldest)
		}
	}
}

// String returns a human-readable representation.
func (em *EpochManager) String() string {
	return fmt.Sprintf("EpochManager{epoch=%d, validators=%d, epochLength=%d}",
		em.currentEpoch, em.currentSet.Len(), em.epochLength)
}
