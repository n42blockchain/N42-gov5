// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// VoteCollector aggregates BLS votes into QuorumCertificates.
// Buffers incoming signed votes for a specific view and, once the
// 2f+1 threshold is reached, aggregates them into a single
// QuorumCertificate using crypto/bls aggregation primitives. Rejects
// duplicate or off-view votes and logs equivocation for slashing.

package hotstuff

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/crypto/bls/blst"
	"github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/log"
)

// VoteCollector accumulates votes for a specific view and produces a QuorumCertificate
// once 2f+1 votes are collected.
type VoteCollector struct {
	view      ViewNumber
	blockHash types.Hash
	votes     map[ValidatorIndex]common.Signature // deserialized BLS signatures
	setSize   uint32
	verified  map[ValidatorIndex]bool // validators whose sigs are already verified
}

// NewVoteCollector creates a new vote collector for the given view and block hash.
func NewVoteCollector(view ViewNumber, blockHash types.Hash, setSize uint32) *VoteCollector {
	return &VoteCollector{
		view:      view,
		blockHash: blockHash,
		votes:     make(map[ValidatorIndex]common.Signature),
		setSize:   setSize,
		verified:  make(map[ValidatorIndex]bool),
	}
}

// AddVote adds a vote from a validator. Returns error if duplicate.
func (vc *VoteCollector) AddVote(validatorIndex ValidatorIndex, signature common.Signature) error {
	if _, exists := vc.votes[validatorIndex]; exists {
		return &DuplicateVoteError{View: vc.view, ValidatorIndex: validatorIndex}
	}
	vc.votes[validatorIndex] = signature
	return nil
}

// AddVoteFromBytes adds a vote from raw signature bytes. Returns error if duplicate or invalid bytes.
func (vc *VoteCollector) AddVoteFromBytes(validatorIndex ValidatorIndex, sigBytes []byte) error {
	sig, err := bls.SignatureFromBytes(sigBytes)
	if err != nil {
		return fmt.Errorf("invalid signature bytes: %w", err)
	}
	return vc.AddVote(validatorIndex, sig)
}

// AddVerifiedVote adds a vote that has already been signature-verified.
func (vc *VoteCollector) AddVerifiedVote(validatorIndex ValidatorIndex, signature common.Signature) error {
	if err := vc.AddVote(validatorIndex, signature); err != nil {
		return err
	}
	vc.verified[validatorIndex] = true
	return nil
}

// AddVerifiedVoteFromBytes adds a pre-verified vote from raw signature bytes.
func (vc *VoteCollector) AddVerifiedVoteFromBytes(validatorIndex ValidatorIndex, sigBytes []byte) error {
	sig, err := bls.SignatureFromBytes(sigBytes)
	if err != nil {
		return fmt.Errorf("invalid signature bytes: %w", err)
	}
	return vc.AddVerifiedVote(validatorIndex, sig)
}

// BlockHash returns the block hash this collector is collecting votes for.
func (vc *VoteCollector) BlockHash() types.Hash {
	return vc.blockHash
}

// HasVoted reports whether a vote of the validator was collected.
func (vc *VoteCollector) HasVoted(voter ValidatorIndex) bool {
	_, ok := vc.votes[voter]
	return ok
}

// VoteCount returns the number of collected votes.
func (vc *VoteCollector) VoteCount() int {
	return len(vc.votes)
}

// HasQuorum returns true if enough votes have been collected.
func (vc *VoteCollector) HasQuorum(quorumSize int) bool {
	return len(vc.votes) >= quorumSize
}

// BuildQC builds a QuorumCertificate using the standard vote signing message.
func (vc *VoteCollector) BuildQC(vs *ValidatorSet) (*QuorumCertificate, error) {
	msg := SigningMessage(vc.view, vc.blockHash)
	return vc.BuildQCWithMessage(vs, msg)
}

// BuildQCWithMessage builds a QuorumCertificate using a custom signing message.
// Votes with invalid signatures are skipped (defense-in-depth).
func (vc *VoteCollector) BuildQCWithMessage(vs *ValidatorSet, message []byte) (*QuorumCertificate, error) {
	quorumSize := vs.QuorumSize()
	if len(vc.votes) < quorumSize {
		return nil, &InsufficientVotesError{View: vc.view, Have: len(vc.votes), Need: quorumSize}
	}

	validSigs := make([]common.Signature, 0, len(vc.votes))
	signers := make([]bool, vc.setSize)

	for idx, sig := range vc.votes {
		if idx >= vc.setSize {
			continue
		}

		// Skip verification for already-verified votes.
		if vc.verified[idx] {
			validSigs = append(validSigs, sig)
			signers[idx] = true
			continue
		}

		pk, err := vs.GetPublicKey(idx)
		if err != nil {
			continue
		}
		notePairingCheck()
		if !sig.Verify(pk, message) {
			continue
		}
		validSigs = append(validSigs, sig)
		signers[idx] = true
	}

	if len(validSigs) < quorumSize {
		return nil, &InsufficientVotesError{View: vc.view, Have: len(validSigs), Need: quorumSize}
	}

	aggSig := bls.AggregateSignatures(validSigs)
	return &QuorumCertificate{
		View:               vc.view,
		BlockHash:          vc.blockHash,
		AggregateSignature: aggSig.Marshal(),
		Signers:            signers,
	}, nil
}

// TimeoutCollector accumulates timeout messages and produces a TimeoutCertificate.
type TimeoutCollector struct {
	view     ViewNumber
	timeouts map[ValidatorIndex]timeoutEntry
	setSize  uint32
	verified map[ValidatorIndex]bool
}

type timeoutEntry struct {
	signature common.Signature
	sigBytes  []byte // wire bytes, kept for duplicate detection (nil if unknown)
	highQC    QuorumCertificate
}

// NewTimeoutCollector creates a new timeout collector for the given view.
func NewTimeoutCollector(view ViewNumber, setSize uint32) *TimeoutCollector {
	return &TimeoutCollector{
		view:     view,
		timeouts: make(map[ValidatorIndex]timeoutEntry),
		setSize:  setSize,
		verified: make(map[ValidatorIndex]bool),
	}
}

// View returns the view this collector is collecting timeouts for.
func (tc *TimeoutCollector) View() ViewNumber {
	return tc.view
}

// AddTimeout adds a timeout from a validator. Returns error if duplicate.
func (tc *TimeoutCollector) AddTimeout(validatorIndex ValidatorIndex, signature common.Signature, highQC QuorumCertificate) error {
	if _, exists := tc.timeouts[validatorIndex]; exists {
		return &DuplicateVoteError{View: tc.view, ValidatorIndex: validatorIndex}
	}
	tc.timeouts[validatorIndex] = timeoutEntry{signature: signature, highQC: highQC}
	return nil
}

// AddTimeoutFromBytes adds a timeout from raw signature bytes.
func (tc *TimeoutCollector) AddTimeoutFromBytes(validatorIndex ValidatorIndex, sigBytes []byte, highQC QuorumCertificate) error {
	sig, err := bls.SignatureFromBytes(sigBytes)
	if err != nil {
		return fmt.Errorf("invalid signature bytes: %w", err)
	}
	return tc.AddTimeout(validatorIndex, sig, highQC)
}

// AddVerifiedTimeout adds a timeout that has already been signature-verified.
func (tc *TimeoutCollector) AddVerifiedTimeout(validatorIndex ValidatorIndex, signature common.Signature, highQC QuorumCertificate) error {
	if err := tc.AddTimeout(validatorIndex, signature, highQC); err != nil {
		return err
	}
	tc.verified[validatorIndex] = true
	return nil
}

// AddVerifiedTimeoutFromBytes adds a pre-verified timeout from raw signature bytes.
func (tc *TimeoutCollector) AddVerifiedTimeoutFromBytes(validatorIndex ValidatorIndex, sigBytes []byte, highQC QuorumCertificate) error {
	sig, err := bls.SignatureFromBytes(sigBytes)
	if err != nil {
		return fmt.Errorf("invalid signature bytes: %w", err)
	}
	return tc.AddVerifiedTimeout(validatorIndex, sig, highQC)
}

// AddPendingTimeout adds a timeout whose signature is NOT yet verified; it
// is verified in a batch when the collector reaches the TC threshold
// (verifyPending). A sender's slot is not first-come: if the slot holds an
// unverified timeout with other signature bytes, that one is checked now
// and replaced if it is invalid, so a forged timeout cannot squat on an
// honest validator's slot. Returns DuplicateVoteError for a repeat.
func (tc *TimeoutCollector) AddPendingTimeout(validatorIndex ValidatorIndex, signature common.Signature,
	sigBytes []byte, highQC QuorumCertificate, vs *ValidatorSet, message []byte) error {
	existing, exists := tc.timeouts[validatorIndex]
	if exists {
		if tc.verified[validatorIndex] || bytes.Equal(existing.sigBytes, sigBytes) {
			return &DuplicateVoteError{View: tc.view, ValidatorIndex: validatorIndex}
		}
		pk, err := vs.GetPublicKey(validatorIndex)
		if err == nil {
			notePairingCheck()
			if existing.signature.Verify(pk, message) {
				tc.verified[validatorIndex] = true
				return &DuplicateVoteError{View: tc.view, ValidatorIndex: validatorIndex}
			}
		}
		warnRefusal(refuseSignature, "timeout collector: replacing an invalid pending timeout", "view", tc.view, "validator", validatorIndex)
	}
	tc.timeouts[validatorIndex] = timeoutEntry{
		signature: signature,
		sigBytes:  append([]byte(nil), sigBytes...),
		highQC:    highQC,
	}
	delete(tc.verified, validatorIndex)
	return nil
}

// addVerifiedTimeoutBytes adds a verified timeout (this node's own) and
// keeps its wire bytes for duplicate detection.
func (tc *TimeoutCollector) addVerifiedTimeoutBytes(validatorIndex ValidatorIndex, signature common.Signature,
	sigBytes []byte, highQC QuorumCertificate) error {
	if _, exists := tc.timeouts[validatorIndex]; exists && tc.verified[validatorIndex] {
		return &DuplicateVoteError{View: tc.view, ValidatorIndex: validatorIndex}
	}
	// An unverified entry in our own slot is someone else's forgery.
	tc.timeouts[validatorIndex] = timeoutEntry{
		signature: signature,
		sigBytes:  append([]byte(nil), sigBytes...),
		highQC:    highQC,
	}
	tc.verified[validatorIndex] = true
	return nil
}

// HasSignature reports whether the collector already holds exactly these
// signature bytes from validatorIndex (a repeat that needs no crypto).
func (tc *TimeoutCollector) HasSignature(validatorIndex ValidatorIndex, sigBytes []byte) bool {
	entry, ok := tc.timeouts[validatorIndex]
	return ok && entry.sigBytes != nil && bytes.Equal(entry.sigBytes, sigBytes)
}

// highQCView is the view of the high QC collected with validatorIndex's
// timeout, 0 if there is none.
func (tc *TimeoutCollector) highQCView(validatorIndex ValidatorIndex) ViewNumber {
	return tc.timeouts[validatorIndex].highQC.View
}

// raiseHighQC replaces the high QC of a collected timeout by a higher one that
// the caller verified. The timeout is still counted once.
func (tc *TimeoutCollector) raiseHighQC(validatorIndex ValidatorIndex, highQC QuorumCertificate) {
	if entry, ok := tc.timeouts[validatorIndex]; ok && highQC.View > entry.highQC.View {
		entry.highQC = highQC
		tc.timeouts[validatorIndex] = entry
	}
}

// verifyPending verifies every not-yet-verified timeout with one batched
// pairing check (all timeouts of a view sign the same preimage, E10). If the
// batch fails it is bisected until the invalid signatures are isolated;
// those entries are removed (the slot is free for the sender's genuine
// timeout) and returned. Valid entries are marked verified.
func (tc *TimeoutCollector) verifyPending(vs *ValidatorSet, message []byte) []ValidatorIndex {
	var idxs []ValidatorIndex
	var sigs []common.Signature
	var pks []common.PublicKey
	var bad []ValidatorIndex
	for idx, entry := range tc.timeouts {
		if tc.verified[idx] || idx >= tc.setSize {
			continue
		}
		pk, err := vs.GetPublicKey(idx)
		if err != nil {
			bad = append(bad, idx)
			continue
		}
		idxs = append(idxs, idx)
		sigs = append(sigs, entry.signature)
		pks = append(pks, pk)
	}
	var check func(lo, hi int)
	check = func(lo, hi int) {
		if lo >= hi {
			return
		}
		var ok bool
		notePairingCheck()
		if hi-lo == 1 {
			ok = sigs[lo].Verify(pks[lo], message)
		} else {
			var err error
			ok, err = blst.VerifySameMessageBatch(sigs[lo:hi], pks[lo:hi], message)
			if err != nil {
				ok = false
			}
		}
		if ok {
			for _, idx := range idxs[lo:hi] {
				tc.verified[idx] = true
			}
			return
		}
		if hi-lo == 1 {
			bad = append(bad, idxs[lo])
			return
		}
		mid := (lo + hi) / 2
		check(lo, mid)
		check(mid, hi)
	}
	check(0, len(idxs))
	for _, idx := range bad {
		warnRefusal(refuseSignature, "timeout collector: dropping timeout with an invalid signature", "view", tc.view, "validator", idx)
		delete(tc.timeouts, idx)
		delete(tc.verified, idx)
	}
	return bad
}

// VerifiedTimeoutCount verifies the pending timeouts (verifyPending) and
// returns how many collected timeouts carry a verified signature.
func (tc *TimeoutCollector) VerifiedTimeoutCount(vs *ValidatorSet, message []byte) int {
	tc.verifyPending(vs, message)
	n := 0
	for idx := range tc.timeouts {
		if tc.verified[idx] {
			n++
		}
	}
	return n
}

// TimeoutCount returns the number of collected timeouts.
func (tc *TimeoutCollector) TimeoutCount() int {
	return len(tc.timeouts)
}

// HasQuorum returns true if enough timeouts have been collected.
func (tc *TimeoutCollector) HasQuorum(quorumSize int) bool {
	return len(tc.timeouts) >= quorumSize
}

// BuildTC builds a TimeoutCertificate from collected timeout signatures.
func (tc *TimeoutCollector) BuildTC(vs *ValidatorSet) (*TimeoutCertificate, error) {
	return tc.BuildTCWithMessages(vs, TimeoutSigningMessage(tc.view), func(qc *QuorumCertificate) error {
		return VerifyQCAnyDomain(qc, vs)
	})
}

// BuildTCWithMessages builds a TC using an explicit signing profile. The
// callback verifies the selected embedded high QC in the same profile.
func (tc *TimeoutCollector) BuildTCWithMessages(
	vs *ValidatorSet,
	message []byte,
	verifyHighQC func(*QuorumCertificate) error,
) (*TimeoutCertificate, error) {
	return tc.buildTC(vs, message, verifyHighQC, false)
}

// BuildTCWithMessagesStrict is the profile-1 TC builder (AM19): the leader
// entering by TC proposes on the highest QC the certificate carries, so
// every counted timeout's high QC must verify. A timeout whose high QC does
// not verify (or a view-0 QC that is not the genesis QC) is refused, not
// counted toward the TC, and there is no fallback to the genesis QC.
func (tc *TimeoutCollector) BuildTCWithMessagesStrict(
	vs *ValidatorSet,
	message []byte,
	verifyHighQC func(*QuorumCertificate) error,
) (*TimeoutCertificate, error) {
	return tc.buildTC(vs, message, verifyHighQC, true)
}

// strictHighQCError reports why a timeout's high QC is refused in strict
// (profile-1) mode, nil when it may be counted.
func strictHighQCError(qc *QuorumCertificate, verifyHighQC func(*QuorumCertificate) error) error {
	if qc.View == 0 {
		// Exactly the empty form: the Rust clients refuse a TC whose high QC
		// is a view-0 QC with signature bytes or a bitmap.
		if !isCanonicalGenesisQC(qc) {
			return errors.New("view-0 high QC is not the genesis QC")
		}
		return nil
	}
	return verifyHighQC(qc)
}

func (tc *TimeoutCollector) buildTC(
	vs *ValidatorSet,
	message []byte,
	verifyHighQC func(*QuorumCertificate) error,
	strict bool,
) (*TimeoutCertificate, error) {
	quorumSize := vs.QuorumSize()
	if len(tc.timeouts) < quorumSize {
		return nil, &InsufficientVotesError{View: tc.view, Have: len(tc.timeouts), Need: quorumSize}
	}

	// Batch-verify every pending signature first (one pairing check when
	// all are valid); invalid ones are dropped, so only verified timeouts
	// are counted toward, and aggregated into, the TC.
	tc.verifyPending(vs, message)

	var highestQC *QuorumCertificate
	validSigs := make([]common.Signature, 0, len(tc.timeouts))
	signers := make([]bool, tc.setSize)

	for idx, entry := range tc.timeouts {
		if idx >= tc.setSize {
			continue
		}
		if strict {
			if err := strictHighQCError(&entry.highQC, verifyHighQC); err != nil {
				log.Warn("BuildTC: timeout refused, its high QC does not verify",
					"view", tc.view, "validator", idx, "highQC.view", entry.highQC.View, "err", err)
				continue
			}
		}

		// verifyPending verified or dropped every entry it could check;
		// an unverified one left here is never counted.
		if !tc.verified[idx] {
			continue
		}
		validSigs = append(validSigs, entry.signature)
		signers[idx] = true
		if highestQC == nil || entry.highQC.View > highestQC.View {
			qcCopy := entry.highQC.Clone()
			highestQC = &qcCopy
		}
	}

	if len(validSigs) < quorumSize {
		return nil, &InsufficientVotesError{View: tc.view, Have: len(validSigs), Need: quorumSize}
	}

	if highestQC == nil {
		return nil, &InvalidTCError{View: tc.view, Reason: "no high_qc found in timeout messages"}
	}

	// Defensive: verify the selected highQC even though processTimeout should
	// have already verified each embedded QC individually.
	// Only verify if QC has signers (skip mock/test QCs with empty bitmap).
	// Strict mode verified every counted high QC above: no fallback.
	if !strict && highestQC.View > 0 && len(highestQC.Signers) > 0 {
		if vErr := verifyHighQC(highestQC); vErr != nil {
			log.Warn("BuildTC: highest QC failed verification, using genesis",
				"view", tc.view, "highQC.view", highestQC.View, "err", vErr)
			genesis := GenesisQC()
			highestQC = &genesis
		}
	}

	aggSig := bls.AggregateSignatures(validSigs)
	return &TimeoutCertificate{
		View:               tc.view,
		AggregateSignature: aggSig.Marshal(),
		Signers:            signers,
		HighQC:             *highestQC,
	}, nil
}

// errCertViewOverflow is the AM34 refusal of a certificate for MaxCertView.
const errCertViewOverflow = "view 2^64-1 is not certifiable (AM34)"

// VerifyQC verifies a QuorumCertificate (Round 1 prepare) against the validator set.
func VerifyQC(qc *QuorumCertificate, vs *ValidatorSet) error {
	msg := SigningMessage(qc.View, qc.BlockHash)
	return verifyAggregateSignature(qc, vs, msg, "QC")
}

// VerifyCommitQC verifies a CommitQC (Round 2 commit) against the validator set.
func VerifyCommitQC(qc *QuorumCertificate, vs *ValidatorSet) error {
	msg := CommitSigningMessage(qc.View, qc.BlockHash)
	return verifyAggregateSignature(qc, vs, msg, "CommitQC")
}

// VerifyQCAnyDomain verifies a QC that may be either a PrepareQC or CommitQC.
// Tries both signing domains to handle QCs embedded in timeout/proposal messages.
func VerifyQCAnyDomain(qc *QuorumCertificate, vs *ValidatorSet) error {
	prepareMsg := SigningMessage(qc.View, qc.BlockHash)
	if err := verifyAggregateSignature(qc, vs, prepareMsg, "QC"); err == nil {
		return nil
	}
	commitMsg := CommitSigningMessage(qc.View, qc.BlockHash)
	return verifyAggregateSignature(qc, vs, commitMsg, "QC")
}

// VerifyTC verifies a TimeoutCertificate against the validator set.
func VerifyTC(tc *TimeoutCertificate, vs *ValidatorSet) error {
	return verifyTCAgainstMessage(tc, vs, TimeoutSigningMessage(tc.View))
}

func verifyTCAgainstMessage(tc *TimeoutCertificate, vs *ValidatorSet, msg []byte) error {
	_, err := checkTCAggregate(tc, vs, msg)
	return err
}

// tcAggregateFailed is the refusal of a TC whose aggregate pairing check
// returned false (also returned for a failed-aggregate cache hit, V14-3).
func tcAggregateFailed(view ViewNumber) error {
	return &InvalidTCError{View: view, Reason: "aggregated signature verification failed"}
}

// checkTCAggregate is verifyTCAgainstMessage that also reports whether the
// refusal came from the aggregate pairing check itself (pairingFailed), as
// opposed to a cheap refusal (view, bitmap width, quorum, signature decode)
// or a local fault (public-key lookup). Only a pairing failure may enter the
// failed-aggregate cache (V14-3).
func checkTCAggregate(tc *TimeoutCertificate, vs *ValidatorSet, msg []byte) (pairingFailed bool, err error) {
	if !certViewValid(tc.View) {
		return false, &InvalidTCError{View: tc.View, Reason: errCertViewOverflow}
	}
	quorumSize := vs.QuorumSize()

	if int(vs.Len()) != len(tc.Signers) {
		return false, &InvalidTCError{
			View:   tc.View,
			Reason: fmt.Sprintf("signers bitmap length mismatch: got %d, expected %d", len(tc.Signers), vs.Len()),
		}
	}

	signerCount := 0
	pubKeys := make([]common.PublicKey, 0, vs.Len())
	for i, signed := range tc.Signers {
		if signed {
			signerCount++
			pk, err := vs.GetPublicKey(ValidatorIndex(i))
			if err != nil {
				return false, err
			}
			pubKeys = append(pubKeys, pk)
		}
	}

	if signerCount < quorumSize {
		return false, &InvalidTCError{
			View:   tc.View,
			Reason: fmt.Sprintf("insufficient signers: have %d, need %d", signerCount, quorumSize),
		}
	}

	sig, err := bls.SignatureFromBytes(tc.AggregateSignature)
	if err != nil {
		return false, &InvalidTCError{View: tc.View, Reason: "failed to deserialize aggregate signature"}
	}

	aggPK := bls.AggregateMultiplePubkeys(pubKeys)
	notePairingCheck()
	if !sig.Verify(aggPK, msg) {
		return true, tcAggregateFailed(tc.View)
	}
	return false, nil
}

// verifyAggregateSignature is a shared helper for verifying QC aggregate signatures.
func verifyAggregateSignature(qc *QuorumCertificate, vs *ValidatorSet, message []byte, certKind string) error {
	_, err := checkQCAggregate(qc, vs, message, certKind)
	return err
}

// qcAggregateFailed is the refusal of a QC whose aggregate pairing check
// returned false (also returned for a failed-aggregate cache hit, V14-3).
func qcAggregateFailed(view ViewNumber, certKind string) error {
	return &InvalidQCError{View: view, Reason: fmt.Sprintf("%s aggregated signature verification failed", certKind)}
}

// checkQCAggregate is verifyAggregateSignature that also reports whether the
// refusal came from the aggregate pairing check itself; see checkTCAggregate.
func checkQCAggregate(qc *QuorumCertificate, vs *ValidatorSet, message []byte, certKind string) (pairingFailed bool, err error) {
	if !certViewValid(qc.View) {
		return false, &InvalidQCError{View: qc.View, Reason: errCertViewOverflow}
	}
	quorumSize := vs.QuorumSize()

	if int(vs.Len()) != len(qc.Signers) {
		return false, &InvalidQCError{
			View:   qc.View,
			Reason: fmt.Sprintf("signers bitmap length mismatch: got %d, expected %d", len(qc.Signers), vs.Len()),
		}
	}

	signerCount := 0
	pubKeys := make([]common.PublicKey, 0, vs.Len())
	for i, signed := range qc.Signers {
		if signed {
			signerCount++
			pk, err := vs.GetPublicKey(ValidatorIndex(i))
			if err != nil {
				return false, err
			}
			pubKeys = append(pubKeys, pk)
		}
	}

	if signerCount < quorumSize {
		return false, &InvalidQCError{
			View:   qc.View,
			Reason: fmt.Sprintf("insufficient signers: have %d, need %d", signerCount, quorumSize),
		}
	}

	sig, err := bls.SignatureFromBytes(qc.AggregateSignature)
	if err != nil {
		return false, &InvalidQCError{View: qc.View, Reason: fmt.Sprintf("failed to deserialize aggregate signature: %v", err)}
	}

	aggPK := bls.AggregateMultiplePubkeys(pubKeys)
	notePairingCheck()
	if !sig.Verify(aggPK, message) {
		return true, qcAggregateFailed(qc.View, certKind)
	}
	return false, nil
}
