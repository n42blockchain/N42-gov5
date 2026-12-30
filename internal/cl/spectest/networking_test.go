// Copyright 2024 The Erigon Authors
// This file is part of Erigon.
//
// Erigon is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// Erigon is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with Erigon. If not, see <http://www.gnu.org/licenses/>.

//go:build n42el

package spectest

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/fork"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/phase1/network/subnets"
	"github.com/n42blockchain/N42/internal/cl/transition"
	"github.com/n42blockchain/N42/internal/cl/utils"
	"github.com/n42blockchain/N42/internal/cl/utils/bls"
)

// gossipMeta represents the meta.yaml structure for gossip networking tests.
type gossipMeta struct {
	Headers []struct {
		Root   string `yaml:"block_root"`
		Header string
	} `yaml:"seen_partial_data_column_headers"`
	Blocks   []gossipBlock
	Topic    string          `yaml:"topic"`
	Messages []gossipMessage `yaml:"messages"`
}

type gossipMessage struct {
	Group         string `yaml:"group_id"`
	Column        uint64 `yaml:"column_index"`
	CurrentTimeMS uint64 `yaml:"current_time_ms"`
	SubnetID      uint64 `yaml:"subnet_id"`
	Message       string `yaml:"message"`
	Expected      string `yaml:"expected"`
	Reason        string `yaml:"reason"`
}

func validateGossipBLSToExecutionChange(
	beaconState *state.CachingBeaconState,
	signedChange *cltypes.SignedBLSToExecutionChange,
	currentTimeMS uint64,
	capellaForkEpoch uint64,
	seen map[uint64]struct{},
) string {
	if signedChange == nil || signedChange.Message == nil {
		return "reject"
	}
	currentSlot, ok := gossipCurrentSlot(beaconState, currentTimeMS)
	if !ok || currentSlot/beaconState.BeaconConfig().SlotsPerEpoch < capellaForkEpoch {
		return "ignore"
	}
	change := signedChange.Message
	if _, ok := seen[change.ValidatorIndex]; ok {
		return "ignore"
	}
	validator, err := beaconState.ValidatorForValidatorIndex(int(change.ValidatorIndex))
	if err != nil {
		return "reject"
	}
	withdrawalCredentials := validator.WithdrawalCredentials()
	if withdrawalCredentials[0] != byte(beaconState.BeaconConfig().BLSWithdrawalPrefixByte) {
		return "reject"
	}
	hashedFrom := utils.Sha256(change.From[:])
	if !bytes.Equal(withdrawalCredentials[1:], hashedFrom[1:]) {
		return "reject"
	}
	domain, err := fork.ComputeDomain(
		beaconState.BeaconConfig().DomainBLSToExecutionChange[:],
		utils.Uint32ToBytes4(uint32(beaconState.BeaconConfig().GenesisForkVersion)),
		beaconState.GenesisValidatorsRoot(),
	)
	if err != nil {
		return "reject"
	}
	signingRoot, err := fork.ComputeSigningRoot(change, domain)
	if err != nil {
		return "reject"
	}
	valid, err := bls.Verify(signedChange.Signature[:], signingRoot[:], change.From[:])
	if err != nil || !valid {
		return "reject"
	}
	return "valid"
}

type syncCommitteeMessageKey struct {
	slot           uint64
	validatorIndex uint64
	subnetID       uint64
}

func validateGossipSyncCommitteeMessage(
	beaconState *state.CachingBeaconState,
	message *cltypes.SyncCommitteeMessage,
	subnetID uint64,
	currentTimeMS uint64,
	seen map[syncCommitteeMessageKey]struct{},
) string {
	if message == nil || !gossipSlotIsCurrent(beaconState, message.Slot, currentTimeMS) {
		return "ignore"
	}
	if message.ValidatorIndex >= uint64(beaconState.ValidatorLength()) {
		return "reject"
	}
	validSubnets, err := subnets.ComputeSubnetsForSyncCommittee(beaconState, message.ValidatorIndex, message.Slot)
	if errors.Is(err, state.ErrSyncCommitteeNotInState) {
		return "ignore"
	}
	if err != nil || !slices.Contains(validSubnets, subnetID) {
		return "reject"
	}
	key := syncCommitteeMessageKey{message.Slot, message.ValidatorIndex, subnetID}
	if _, ok := seen[key]; ok {
		return "ignore"
	}
	publicKey, err := beaconState.ValidatorPublicKey(int(message.ValidatorIndex))
	if err != nil {
		return "reject"
	}
	domain, err := gossipDomain(beaconState, beaconState.BeaconConfig().DomainSyncCommittee, message.Slot/beaconState.BeaconConfig().SlotsPerEpoch)
	if err != nil {
		return "reject"
	}
	signingRoot := utils.Sha256(message.BeaconBlockRoot[:], domain)
	valid, err := bls.Verify(message.Signature[:], signingRoot[:], publicKey[:])
	if err != nil || !valid {
		return "reject"
	}
	return "valid"
}

type syncContributionKey struct {
	slot              uint64
	beaconBlockRoot   common.Hash
	subcommitteeIndex uint64
}

type syncContributionAggregatorKey struct {
	aggregatorIndex   uint64
	slot              uint64
	subcommitteeIndex uint64
}

func validateGossipSyncContribution(
	beaconState *state.CachingBeaconState,
	signedContribution *cltypes.SignedContributionAndProof,
	currentTimeMS uint64,
	seenContributions map[syncContributionKey][][]byte,
	seenAggregators map[syncContributionAggregatorKey]struct{},
) string {
	if signedContribution == nil || signedContribution.Message == nil || signedContribution.Message.Contribution == nil {
		return "reject"
	}
	message := signedContribution.Message
	contribution := message.Contribution
	if !gossipSlotIsCurrent(beaconState, contribution.Slot, currentTimeMS) {
		return "ignore"
	}
	if contribution.SubcommitteeIndex >= beaconState.BeaconConfig().SyncCommitteeSubnetCount {
		return "reject"
	}
	if !gossipBitsHaveParticipants(contribution.AggregationBits) {
		return "reject"
	}
	config := beaconState.BeaconConfig()
	if config.SyncCommitteeSubnetCount == 0 || config.TargetAggregatorsPerSyncSubcommittee == 0 {
		return "reject"
	}
	modulo := max(uint64(1), config.SyncCommitteeSize/config.SyncCommitteeSubnetCount/config.TargetAggregatorsPerSyncSubcommittee)
	selectionProofHash := utils.Sha256(message.SelectionProof[:])
	if binary.LittleEndian.Uint64(selectionProofHash[:8])%modulo != 0 {
		return "reject"
	}
	if message.AggregatorIndex >= uint64(beaconState.ValidatorLength()) {
		return "reject"
	}
	committee, err := state.SyncCommitteeForMessageSlot(beaconState, contribution.Slot)
	if errors.Is(err, state.ErrSyncCommitteeNotInState) {
		return "ignore"
	}
	if err != nil {
		return "reject"
	}
	subcommitteePublicKeys, ok := gossipSyncSubcommitteePublicKeys(config, committee, contribution.SubcommitteeIndex)
	if !ok || len(contribution.AggregationBits)*8 != len(subcommitteePublicKeys) {
		return "reject"
	}
	aggregatorPublicKey, err := beaconState.ValidatorPublicKey(int(message.AggregatorIndex))
	if err != nil || !slices.Contains(subcommitteePublicKeys, aggregatorPublicKey) {
		return "reject"
	}
	contributionKey := syncContributionKey{contribution.Slot, contribution.BeaconBlockRoot, contribution.SubcommitteeIndex}
	for _, seenBits := range seenContributions[contributionKey] {
		if gossipBitsSuperset(seenBits, contribution.AggregationBits) {
			return "ignore"
		}
	}
	aggregatorKey := syncContributionAggregatorKey{message.AggregatorIndex, contribution.Slot, contribution.SubcommitteeIndex}
	if _, ok := seenAggregators[aggregatorKey]; ok {
		return "ignore"
	}
	selectionData := &cltypes.SyncAggregatorSelectionData{Slot: contribution.Slot, SubcommitteeIndex: contribution.SubcommitteeIndex}
	domain, err := gossipDomain(beaconState, beaconState.BeaconConfig().DomainSyncCommitteeSelectionProof, contribution.Slot/beaconState.BeaconConfig().SlotsPerEpoch)
	if err != nil {
		return "reject"
	}
	signingRoot, err := fork.ComputeSigningRoot(selectionData, domain)
	if err != nil || !gossipSignatureValid(message.SelectionProof[:], signingRoot[:], aggregatorPublicKey[:]) {
		return "reject"
	}
	domain, err = gossipDomain(beaconState, beaconState.BeaconConfig().DomainContributionAndProof, contribution.Slot/beaconState.BeaconConfig().SlotsPerEpoch)
	if err != nil {
		return "reject"
	}
	signingRoot, err = fork.ComputeSigningRoot(message, domain)
	if err != nil || !gossipSignatureValid(signedContribution.Signature[:], signingRoot[:], aggregatorPublicKey[:]) {
		return "reject"
	}
	participantPublicKeys := make([][]byte, 0, len(subcommitteePublicKeys))
	for index, publicKey := range subcommitteePublicKeys {
		if utils.IsBitOn(contribution.AggregationBits, index) {
			participantPublicKeys = append(participantPublicKeys, publicKey[:])
		}
	}
	domain, err = gossipDomain(beaconState, beaconState.BeaconConfig().DomainSyncCommittee, contribution.Slot/beaconState.BeaconConfig().SlotsPerEpoch)
	if err != nil {
		return "reject"
	}
	signingRoot = utils.Sha256(contribution.BeaconBlockRoot[:], domain)
	valid, err := bls.VerifyAggregate(contribution.Signature[:], signingRoot[:], participantPublicKeys)
	if err != nil || !valid {
		return "reject"
	}
	return "valid"
}

func gossipSlotIsCurrent(beaconState *state.CachingBeaconState, slot uint64, currentTimeMS uint64) bool {
	latest, ok := gossipCurrentSlot(beaconState, currentTimeMS+500)
	return ok && slot <= latest && currentTimeMS <= (beaconState.GenesisTime()+(slot+1)*beaconState.BeaconConfig().SecondsPerSlot)*1000+500
}

func gossipCurrentSlot(beaconState *state.CachingBeaconState, currentTimeMS uint64) (uint64, bool) {
	if beaconState.GenesisTime() > ^uint64(0)/1000 {
		return 0, false
	}
	genesisTimeMS := beaconState.GenesisTime() * 1000
	if currentTimeMS < genesisTimeMS || beaconState.BeaconConfig().SecondsPerSlot == 0 {
		return 0, false
	}
	return (currentTimeMS - genesisTimeMS) / (beaconState.BeaconConfig().SecondsPerSlot * 1000), true
}

func gossipSyncSubcommitteePublicKeys(config *clparams.BeaconChainConfig, committee *solid.SyncCommittee, subcommitteeIndex uint64) ([]common.Bytes48, bool) {
	if config.SyncCommitteeSubnetCount == 0 || config.SyncCommitteeSize%config.SyncCommitteeSubnetCount != 0 {
		return nil, false
	}
	if committee == nil {
		return nil, false
	}
	subcommitteeSize := config.SyncCommitteeSize / config.SyncCommitteeSubnetCount
	if subcommitteeSize == 0 || subcommitteeIndex > ^uint64(0)/subcommitteeSize {
		return nil, false
	}
	start := subcommitteeIndex * subcommitteeSize
	publicKeys := committee.GetCommittee()
	if start > uint64(len(publicKeys)) || subcommitteeSize > uint64(len(publicKeys))-start {
		return nil, false
	}
	return publicKeys[start : start+subcommitteeSize], true
}

func markGossipSyncContributionSeen(
	message *cltypes.ContributionAndProof,
	seenContributions map[syncContributionKey][][]byte,
	seenAggregators map[syncContributionAggregatorKey]struct{},
) {
	contribution := message.Contribution
	contributionKey := syncContributionKey{contribution.Slot, contribution.BeaconBlockRoot, contribution.SubcommitteeIndex}
	seenContributions[contributionKey] = append(seenContributions[contributionKey], bytes.Clone(contribution.AggregationBits))
	seenAggregators[syncContributionAggregatorKey{message.AggregatorIndex, contribution.Slot, contribution.SubcommitteeIndex}] = struct{}{}
}

func gossipBitsHaveParticipants(bits []byte) bool {
	for _, value := range bits {
		if value != 0 {
			return true
		}
	}
	return false
}

func gossipBitsSuperset(superset, subset []byte) bool {
	if len(superset) != len(subset) {
		return false
	}
	for index := range subset {
		if superset[index]&subset[index] != subset[index] {
			return false
		}
	}
	return true
}

func gossipSignatureValid(signature, signingRoot, publicKey []byte) bool {
	valid, err := bls.Verify(signature, signingRoot, publicKey)
	return err == nil && valid
}

func gossipResultError(index int, message gossipMessage, result string) error {
	return fmt.Errorf("message %d (%s): expected %q but got %q", index, message.Message, message.Expected, result)
}

// validateAttesterSlashing performs gossip-level validation of an attester slashing.
// Returns "valid", "reject", or "ignore".
func validateAttesterSlashing(
	s *state.CachingBeaconState,
	slashing *cltypes.AttesterSlashing,
	seenIndices map[uint64]bool,
) string {
	att1 := slashing.Attestation_1
	att2 := slashing.Attestation_2

	// 1. Check that the attestation data is slashable.
	if !cltypes.IsSlashableAttestationData(att1.Data, att2.Data) {
		return "reject"
	}

	// 2. Compute the intersection of attesting indices (before full validation).
	// We use raw indices here; full validation happens later.
	intersection := solid.IntersectionOfSortedSets(
		solid.IterableSSZ[uint64](att1.AttestingIndices),
		solid.IterableSSZ[uint64](att2.AttestingIndices),
	)

	// 3. IGNORE if the intersection is empty or all intersection indices are
	// already in our seen cache (i.e., we've already processed a slashing
	// covering those indices).
	if len(intersection) == 0 {
		return "ignore"
	}
	allSeen := true
	for _, idx := range intersection {
		if !seenIndices[idx] {
			allSeen = false
			break
		}
	}
	if allSeen {
		return "ignore"
	}

	// 4. Full validation: indexed attestation validity (sorted, non-empty, BLS signatures).
	valid, err := state.IsValidIndexedAttestation(s, att1)
	if err != nil || !valid {
		return "reject"
	}
	valid, err = state.IsValidIndexedAttestation(s, att2)
	if err != nil || !valid {
		return "reject"
	}

	// 5. Check that process_attester_slashing would succeed:
	// at least one validator in the intersection must be slashable.
	currentEpoch := state.GetEpochAtSlot(s.BeaconConfig(), s.Slot())
	hasSlashable := false
	for _, idx := range intersection {
		validator, err := s.ValidatorForValidatorIndex(int(idx))
		if err != nil {
			return "reject"
		}
		if validator.IsSlashable(currentEpoch) {
			hasSlashable = true
			break
		}
	}
	if !hasSlashable {
		return "reject"
	}

	return "valid"
}

// markAttesterSlashingSeen adds the slashable indices from the intersection to the seen set.
func markAttesterSlashingSeen(
	slashing *cltypes.AttesterSlashing,
	seenIndices map[uint64]bool,
) {
	intersection := solid.IntersectionOfSortedSets(
		solid.IterableSSZ[uint64](slashing.Attestation_1.AttestingIndices),
		solid.IterableSSZ[uint64](slashing.Attestation_2.AttestingIndices),
	)
	for _, idx := range intersection {
		seenIndices[idx] = true
	}
}

// validateProposerSlashing performs gossip-level validation of a proposer slashing.
// Returns "valid", "reject", or "ignore".
func validateProposerSlashing(
	s *state.CachingBeaconState,
	slashing *cltypes.ProposerSlashing,
	seenProposers map[uint64]bool,
) string {
	h1 := slashing.Header1.Header
	h2 := slashing.Header2.Header

	// 1. Check slots match.
	if h1.Slot != h2.Slot {
		return "reject"
	}

	// 2. Check proposer indices match.
	if h1.ProposerIndex != h2.ProposerIndex {
		return "reject"
	}

	// 3. Check headers are different.
	if *h1 == *h2 {
		return "reject"
	}

	// 4. Check if already seen.
	if seenProposers[h1.ProposerIndex] {
		return "ignore"
	}

	// 5. Check proposer exists and is slashable.
	proposer, err := s.ValidatorForValidatorIndex(int(h1.ProposerIndex))
	if err != nil {
		return "reject"
	}
	if !proposer.IsSlashable(state.Epoch(s)) {
		return "reject"
	}

	// 6. Verify both signatures.
	for _, signedHeader := range []*cltypes.SignedBeaconBlockHeader{slashing.Header1, slashing.Header2} {
		domain, err := s.GetDomain(
			s.BeaconConfig().DomainBeaconProposer,
			state.GetEpochAtSlot(s.BeaconConfig(), signedHeader.Header.Slot),
		)
		if err != nil {
			return "reject"
		}
		signingRoot, err := fork.ComputeSigningRoot(signedHeader.Header, domain)
		if err != nil {
			return "reject"
		}
		pk := proposer.PublicKey()
		valid, err := bls.Verify(signedHeader.Signature[:], signingRoot[:], pk[:])
		if err != nil || !valid {
			return "reject"
		}
	}

	return "valid"
}

func validateExit(s *state.CachingBeaconState, signed *cltypes.SignedVoluntaryExit, now uint64, seen map[uint64]bool) string {
	e := signed.VoluntaryExit
	cfg := s.BeaconConfig()
	slot, ok := gossipCurrentSlot(s, now+500)
	if seen[e.ValidatorIndex] || !ok || e.Epoch > slot/cfg.SlotsPerEpoch {
		return "ignore"
	}
	if e.ValidatorIndex >= uint64(s.ValidatorLength()) {
		return "reject"
	}
	v, err := s.ValidatorForValidatorIndex(int(e.ValidatorIndex))
	if err != nil {
		return "reject"
	}
	if v.ExitEpoch() != cfg.FarFutureEpoch {
		return "ignore"
	}
	epoch := state.Epoch(s)
	if !v.Active(epoch) || epoch-v.ActivationEpoch() < cfg.ShardCommitteePeriod {
		return "reject"
	}
	pending := false
	s.GetPendingPartialWithdrawals().Range(func(_ int, w *solid.PendingPartialWithdrawal, _ int) bool {
		pending = w.ValidatorIndex == e.ValidatorIndex && w.Amount > 0
		return !pending
	})
	if pending {
		return "ignore"
	}
	domain, err := fork.ComputeDomain(cfg.DomainVoluntaryExit[:], utils.Uint32ToBytes4(uint32(cfg.CapellaForkVersion)), s.GenesisValidatorsRoot())
	if err != nil {
		return "reject"
	}
	root, err := fork.ComputeSigningRoot(e, domain)
	key := v.PublicKey()
	if err != nil || !gossipSignatureValid(signed.Signature[:], root[:], key[:]) {
		return "reject"
	}
	seen[e.ValidatorIndex] = true
	return "valid"
}

func (c vector) custody() (string, string) {
	var m struct {
		NodeID string `yaml:"node_id"`
		Count  uint64 `yaml:"custody_group_count"`
		Group  uint64 `yaml:"custody_group"`
		Result []uint64
	}
	c.yaml("meta", &m)
	var got []uint64
	groups := c.cfg.NumberOfCustodyGroups
	if c.handler == "get_custody_groups" {
		id, err := uint256.FromDecimal(m.NodeID)
		if err != nil || m.Count > groups {
			return "fail", "invalid custody inputs"
		}
		for uint64(len(got)) < m.Count {
			b := id.Bytes32()
			slices.Reverse(b[:])
			hash := utils.Sha256(b[:])
			index := binary.LittleEndian.Uint64(hash[:8]) % groups
			if !slices.Contains(got, index) {
				got = append(got, index)
			}
			id.AddUint64(id, 1)
		}
		slices.Sort(got)
	} else {
		for index := m.Group; index < c.cfg.NumberOfColumns; index += groups {
			got = append(got, index)
		}
	}
	if !slices.Equal(got, m.Result) {
		return "fail", fmt.Sprint("got ", got)
	}
	return "pass", ""
}

func (c vector) networking() (string, string) {
	switch c.handler {
	case "gossip_data_column_sidecar", "gossip_partial_data_column_sidecar":
		return c.columnGossip()
	case "gossip_beacon_block":
		return c.blockGossip()
	case "gossip_execution_payload_bid", "gossip_execution_payload_envelope", "gossip_proposer_preferences", "gossip_payload_attestation_message":
		return c.payloadGossip()
	case "gossip_beacon_attestation", "gossip_beacon_aggregate_and_proof":
		return c.attestationGossip()
	case "get_custody_groups", "compute_columns_for_custody_group":
		return c.custody()
	case "gossip_voluntary_exit", "gossip_attester_slashing", "gossip_proposer_slashing", "gossip_sync_committee_contribution_and_proof", "gossip_sync_committee_message", "gossip_bls_to_execution_change":
	default:
		return "not-run", c.handler
	}
	cfg := c.configure()
	cfg.InitializeForkSchedule()
	if !c.has("state.ssz_snappy") {
		return "fail", "missing state"
	}
	s := state.New(cfg)
	c.decode(s, c.ssz("state"))
	var meta gossipMeta
	c.yaml("meta", &meta)
	if len(meta.Messages) == 0 {
		return "fail", "missing gossip messages"
	}
	for i, entry := range meta.Blocks {
		if i == 0 {
			continue
		}
		block := cltypes.NewSignedBeaconBlock(cfg, c.v)
		c.decode(block, c.ssz(entry.Block))
		if err := transition.TransitionState(s, block, nil, false); err != nil {
			return "fail", err.Error()
		}
	}
	seen := make(map[uint64]bool)
	changes := make(map[uint64]struct{})
	syncSeen := make(map[syncCommitteeMessageKey]struct{})
	contributions := make(map[syncContributionKey][][]byte)
	aggregators := make(map[syncContributionAggregatorKey]struct{})
	for i, msg := range meta.Messages {
		var result string
		read := func(o object) { c.decode(o, c.ssz(msg.Message)) }
		switch c.handler {
		case "gossip_sync_committee_message":
			x := new(cltypes.SyncCommitteeMessage)
			read(x)
			result = validateGossipSyncCommitteeMessage(s, x, msg.SubnetID, msg.CurrentTimeMS, syncSeen)
			if result == "valid" {
				syncSeen[syncCommitteeMessageKey{x.Slot, x.ValidatorIndex, msg.SubnetID}] = struct{}{}
			}
		case "gossip_sync_committee_contribution_and_proof":
			x := new(cltypes.SignedContributionAndProof)
			read(x)
			result = validateGossipSyncContribution(s, x, msg.CurrentTimeMS, contributions, aggregators)
			if result == "valid" {
				markGossipSyncContributionSeen(x.Message, contributions, aggregators)
			}
		case "gossip_bls_to_execution_change":
			x := new(cltypes.SignedBLSToExecutionChange)
			read(x)
			result = validateGossipBLSToExecutionChange(s, x, msg.CurrentTimeMS, cfg.CapellaForkEpoch, changes)
			if result == "valid" {
				changes[x.Message.ValidatorIndex] = struct{}{}
			}
		case "gossip_voluntary_exit":
			x := new(cltypes.SignedVoluntaryExit)
			read(x)
			result = validateExit(s, x, msg.CurrentTimeMS, seen)
		case "gossip_attester_slashing":
			slot, _ := gossipCurrentSlot(s, msg.CurrentTimeMS)
			if slot/cfg.SlotsPerEpoch >= cfg.AttesterSlashingsDisabledEpoch {
				result = "ignore"
				break
			}
			x := cltypes.NewAttesterSlashing(c.v)
			read(x)
			result = validateAttesterSlashing(s, x, seen)
			if result == "valid" {
				markAttesterSlashingSeen(x, seen)
			}
		case "gossip_proposer_slashing":
			x := new(cltypes.ProposerSlashing)
			read(x)
			result = validateProposerSlashing(s, x, seen)
			if result == "valid" {
				seen[x.Header1.Header.ProposerIndex] = true
			}
		default:
			return "not-run", c.handler
		}
		if result != msg.Expected {
			return "fail", gossipResultError(i, msg, result).Error()
		}
	}
	return "pass", ""
}
