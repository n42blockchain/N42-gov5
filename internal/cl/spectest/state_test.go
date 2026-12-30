//go:build n42el

package spectest

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/transition"
	"github.com/n42blockchain/N42/internal/cl/transition/impl/eth2"
	sc "github.com/n42blockchain/N42/internal/cl/transition/impl/eth2/statechange"
	"github.com/n42blockchain/N42/internal/cl/transition/machine"
	"github.com/n42blockchain/N42/internal/cl/utils/bls"
)

type metadata struct {
	ParentSlot uint64 `yaml:"parent_slot"`
	Blocks     int    `yaml:"blocks_count"`
	ForkEpoch  uint64 `yaml:"fork_epoch"`
	ForkBlock  *int   `yaml:"fork_block"`
	BLS        int    `yaml:"bls_setting"`
}

func (c vector) has(name string) bool {
	_, err := os.Stat(filepath.Join(c.dir, name))
	if os.IsNotExist(err) {
		return false
	}
	if err != nil {
		panic(err)
	}
	return true
}

func (c vector) stateCase() (string, string) {
	var meta metadata
	if c.has("meta.yaml") {
		c.yaml("meta", &meta)
	}
	cfg := c.configure()
	pre := c
	if c.runner == "transition" || c.runner == "fork" {
		pre.v--
		if c.v == clparams.FuluVersion {
			cfg.FuluForkEpoch = meta.ForkEpoch
		} else {
			cfg.GloasForkEpoch = meta.ForkEpoch
		}
	}
	cfg.InitializeForkSchedule()
	if c.runner == "fork_choice" || c.runner == "sync" {
		return c.forkChoice()
	}
	s := state.New(cfg)
	pre.decode(s, c.ssz("pre"))
	if c.runner == "rewards" {
		return c.rewards(s)
	}
	m := &eth2.Impl{FullValidation: meta.BLS != 2}
	var err error
	switch c.runner {
	case "epoch_processing":
		err = c.epoch(s)
	case "operations":
		err = c.operation(s, m, meta.ParentSlot)
	case "fork":
		if c.v == clparams.FuluVersion {
			err = s.UpgradeToFulu()
		} else {
			err = s.UpgradeToGloas()
		}
	case "sanity", "finality", "random", "transition":
		if c.handler == "slots" {
			var n uint64
			c.yaml("slots", &n)
			err = m.ProcessSlots(s, s.Slot()+n)
		} else {
			if meta.Blocks == 0 {
				return "fail", "missing blocks_count"
			}
			for i := 0; i < meta.Blocks; i++ {
				b := c
				if meta.ForkBlock != nil && i <= *meta.ForkBlock {
					b = pre
				}
				block := cltypes.NewSignedBeaconBlock(cfg, b.v)
				b.decode(block, c.ssz(fmt.Sprintf("blocks_%d", i)))
				if err = transition.TransitionState(s, block, nil, m.FullValidation); err != nil {
					break
				}
			}
		}
	default:
		return "not-run", c.runner
	}
	if !c.has("post.ssz_snappy") {
		if err == nil {
			return "fail", "accepted invalid vector"
		}
		return "pass", ""
	}
	if err != nil {
		return "fail", err.Error()
	}
	if !bytes.Equal(must(s.EncodeSSZ(nil)), c.ssz("post")) {
		return "fail", "post-state bytes"
	}
	return "pass", ""
}

func (c vector) operation(s *state.CachingBeaconState, m *eth2.Impl, parentSlot uint64) error {
	read := func(file, name string) object { x := c.newObject(name); c.decode(x, c.ssz(file)); return x }
	switch c.handler {
	case "attestation":
		a := solid.NewDynamicListSSZ[*solid.Attestation](1)
		a.Append(read("attestation", "Attestation").(*solid.Attestation))
		return m.ProcessAttestations(s, a, parentSlot)
	case "attester_slashing":
		return m.ProcessAttesterSlashing(s, read(c.handler, "AttesterSlashing").(*cltypes.AttesterSlashing))
	case "proposer_slashing", "bls_to_execution_change", "voluntary_exit", "voluntary_exit_churn":
		// These signatures are checked in the block-level batch.
		body := cltypes.NewBeaconBody(c.cfg, c.v)
		switch c.handler {
		case "proposer_slashing":
			body.ProposerSlashings.Append(read(c.handler, "ProposerSlashing").(*cltypes.ProposerSlashing))
		case "bls_to_execution_change":
			body.ExecutionChanges.Append(read("address_change", "SignedBLSToExecutionChange").(*cltypes.SignedBLSToExecutionChange))
		default:
			body.VoluntaryExits.Append(read("voluntary_exit", "SignedVoluntaryExit").(*cltypes.SignedVoluntaryExit))
		}
		sigs, msgs, keys, err := machine.ProcessOperations(m, s, body, parentSlot)
		if err != nil || len(sigs) == 0 {
			return err
		}
		ok, err := bls.VerifyMultipleSignatures(sigs, msgs, keys)
		if err == nil && !ok {
			return fmt.Errorf("invalid operation signature")
		}
		return err
	case "builder_deposit_request":
		return m.ProcessBuilderDepositRequest(s, read(c.handler, "BuilderDepositRequest").(*solid.BuilderDepositRequest))
	case "builder_exit_request":
		return m.ProcessBuilderExitRequest(s, read(c.handler, "BuilderExitRequest").(*solid.BuilderExitRequest))
	case "deposit_request":
		return m.ProcessDepositRequest(s, read(c.handler, "DepositRequest").(*solid.DepositRequest))
	case "withdrawal_request":
		return m.ProcessWithdrawalRequest(s, read(c.handler, "WithdrawalRequest").(*solid.WithdrawalRequest))
	case "consolidation_request":
		return m.ProcessConsolidationRequest(s, read(c.handler, "ConsolidationRequest").(*solid.ConsolidationRequest))
	case "sync_aggregate":
		return m.ProcessSyncAggregate(s, read(c.handler, "SyncAggregate").(*cltypes.SyncAggregate))
	case "payload_attestation":
		return m.ProcessPayloadAttestation(s, read(c.handler, "PayloadAttestation").(*cltypes.PayloadAttestation))
	case "block_header":
		b := read("block", "BeaconBlock").(*cltypes.BeaconBlock)
		return m.ProcessBlockHeader(s, b.Slot, b.ProposerIndex, b.ParentRoot, must(b.Body.HashSSZ()))
	case "execution_payload":
		body := read("body", "BeaconBlockBody").(*cltypes.BeaconBody)
		var engine struct {
			Valid *bool `yaml:"execution_valid"`
		}
		c.yaml("execution", &engine)
		if engine.Valid == nil {
			panic("missing execution_valid")
		}
		if err := m.ProcessExecutionPayload(s, body); err != nil {
			return err
		}
		// The client calls the execution engine outside the transition. Supply its
		// fixture response independently of whether the case contains a post-state.
		if !*engine.Valid {
			return fmt.Errorf("execution engine rejected payload %v", body.ExecutionPayload.BlockHash)
		}
		return nil
	case "parent_execution_payload":
		return m.ProcessParentExecutionPayload(s, read("block", "BeaconBlock").(*cltypes.BeaconBlock))
	case "execution_payload_bid":
		b := cltypes.NewBeaconBlock(c.cfg, c.v)
		b.Slot = s.Slot()
		header := s.LatestBlockHeader()
		b.ParentRoot = must(header.HashSSZ())
		b.Body.SignedExecutionPayloadBid = read(c.handler, "SignedExecutionPayloadBid").(*cltypes.SignedExecutionPayloadBid)
		return m.ProcessExecutionPayloadBid(s, b)
	case "withdrawals":
		if c.v == clparams.GloasVersion {
			return m.ProcessWithdrawals(s, nil)
		}
		return m.ProcessWithdrawals(s, read("execution_payload", "ExecutionPayload").(*cltypes.Eth1Block).Withdrawals)
	}
	panic("unknown operation " + c.handler)
}

func (c vector) epoch(s *state.CachingBeaconState) error {
	switch c.handler {
	case "effective_balance_updates":
		return sc.ProcessEffectiveBalanceUpdates(s)
	case "eth1_data_reset":
		sc.ProcessEth1DataReset(s)
	case "historical_summaries_update":
		return sc.ProcessHistoricalRootsUpdate(s)
	case "participation_flag_updates":
		sc.ProcessParticipationFlagUpdates(s)
	case "pending_consolidations":
		sc.ProcessPendingConsolidations(s)
	case "pending_deposits", "pending_deposits_churn":
		sc.ProcessPendingDeposits(s)
	case "proposer_lookahead":
		return sc.ProcessProposerLookahead(s)
	case "ptc_window":
		return sc.ProcessPtcWindow(s)
	case "builder_pending_payments":
		sc.ProcessBuilderPendingPayments(s)
	case "randao_mixes_reset":
		sc.ProcessRandaoMixesReset(s)
	case "registry_updates":
		return sc.ProcessRegistryUpdates(s)
	case "slashings":
		return sc.ProcessSlashings(s)
	case "slashings_reset":
		sc.ProcessSlashingsReset(s)
	case "sync_committee_updates":
		return sc.ProcessSyncCommitteeUpdate(s)
	default:
		flags := sc.GetUnslashedIndiciesSet(c.cfg, state.PreviousEpoch(s), s.ValidatorSet(), s.PreviousEpochParticipation())
		switch c.handler {
		case "justification_and_finalization":
			return sc.ProcessJustificationBitsAndFinality(s, flags)
		case "inactivity_updates":
			return sc.ProcessInactivityScores(s, state.EligibleValidatorsIndicies(s), flags)
		case "rewards_and_penalties":
			return sc.ProcessRewardsAndPenalties(s, state.EligibleValidatorsIndicies(s), flags)
		default:
			panic("unknown epoch handler " + c.handler)
		}
	}
	return nil
}

// The port exposes aggregate balance changes rather than per-flag deltas.
func (c vector) rewards(s *state.CachingBeaconState) (string, string) {
	n := s.Balances().Length()
	want := make([]uint64, n)
	for i := range want {
		want[i] = s.Balances().Get(i)
	}
	for _, name := range []string{"source", "target", "head", "inactivity_penalty"} {
		b := c.ssz(name + "_deltas")
		u := binary.LittleEndian
		if len(b) != 8+16*n || u.Uint32(b) != 8 || int(u.Uint32(b[4:])) != 8+8*n {
			return "fail", "invalid deltas"
		}
		for i := range want {
			want[i] += u.Uint64(b[8+8*i:]) - u.Uint64(b[8+8*(i+n):])
		}
	}
	// Delta vectors include genesis even though epoch processing skips it.
	flags := sc.GetUnslashedIndiciesSet(c.cfg, state.PreviousEpoch(s), s.ValidatorSet(), s.PreviousEpochParticipation())
	if err := sc.ProcessRewardsAndPenaltiesPostAltair(s, state.EligibleValidatorsIndicies(s), flags); err != nil {
		return "fail", err.Error()
	}
	for i, v := range want {
		if s.Balances().Get(i) != v {
			return "fail", "net reward"
		}
	}
	return "pass", "net balances only"
}

func (c vector) configure() *clparams.BeaconChainConfig {
	cfg := c.cfg
	cfg.AltairForkEpoch, cfg.BellatrixForkEpoch, cfg.CapellaForkEpoch, cfg.DenebForkEpoch, cfg.ElectraForkEpoch = 0, 0, 0, 0, 0
	cfg.FuluForkEpoch, cfg.GloasForkEpoch = 0, math.MaxUint64
	if c.v == clparams.GloasVersion {
		cfg.GloasForkEpoch = 0
	}
	if cfg.PresetBase == "minimal" {
		cfg.ShardCommitteePeriod = 64
		cfg.MinPerEpochChurnLimit = 2
		cfg.ChurnLimitQuotient = 32
		cfg.MinPerEpochChurnLimitElectra = 64_000_000_000
		cfg.MaxPerEpochActivationExitChurnLimit = 128_000_000_000
		cfg.ChurnLimitQuotientGloas = 16
		cfg.ConsolidationChurnLimitQuotient = 32
		cfg.MaxPerEpochActivationChurnLimitGloas = 128_000_000_000
		cfg.GenesisForkVersion = 1
		cfg.AltairForkVersion, cfg.BellatrixForkVersion, cfg.CapellaForkVersion = 0x01000001, 0x02000001, 0x03000001
		cfg.DenebForkVersion, cfg.ElectraForkVersion, cfg.FuluForkVersion, cfg.GloasForkVersion = 0x04000001, 0x05000001, 0x06000001, 0x07000001
	}
	cfg.BlobSchedule = nil
	if c.has("config.yaml") {
		c.yaml("config", cfg)
	}
	return cfg
}
