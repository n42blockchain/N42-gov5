//go:build n42el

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

package forkchoice

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/n42blockchain/N42/internal/cl/beacon/beaconevents"
	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	common "github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/depshim/elmisc"
	"github.com/n42blockchain/N42/internal/cl/depshim/hexutil"
	"github.com/n42blockchain/N42/internal/cl/depshim/types"
	"github.com/n42blockchain/N42/internal/cl/monitor"
	"github.com/n42blockchain/N42/internal/cl/persistence/beacon_indicies"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/phase1/execution_client"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice/fork_graph"
	"github.com/n42blockchain/N42/internal/cl/transition/impl/eth2"
	"github.com/n42blockchain/N42/internal/cl/transition/impl/eth2/statechange"
	"github.com/n42blockchain/N42/internal/cl/utils"
	"github.com/n42blockchain/N42/internal/cl/utils/eth_clock"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/log/v3"
)

const foreseenProposers = 16

var (
	ErrEIP4844DataNotAvailable       = errors.New("EIP-4844 blob data is not available")
	ErrEIP7594ColumnDataNotAvailable = errors.New("EIP-7594 column data is not available")
	ErrNewPayloadNoStatus            = errors.New("newPayload returned no status")
	ErrMissingSegment                = errors.New("missing segment: parent state not available")
	ErrParentEnvelopePending         = errors.New("parent execution payload envelope not yet available")
	ErrNotFinalizedDescendant        = errors.New("block is not a descendant of the finalized checkpoint")
)

func verifyKzgCommitmentsAgainstTransactions(cfg *clparams.BeaconChainConfig, block *cltypes.BeaconBlock) error {
	expectedBlobHashes := []common.Hash{}
	transactions, err := types.DecodeTransactions(block.Body.ExecutionPayload.Transactions.UnderlyngReference())
	if err != nil {
		return fmt.Errorf("unable to decode transactions: %v", err)
	}
	block.Body.BlobKzgCommitments.Range(func(index int, value *cltypes.KZGCommitment, length int) bool {
		var kzg common.Hash
		kzg, err = utils.KzgCommitmentToVersionedHash(common.Bytes48(*value))
		if err != nil {
			return false
		}
		expectedBlobHashes = append(expectedBlobHashes, kzg)
		return true
	})
	if err != nil {
		return err
	}

	maxBlobsPerBlock := cfg.MaxBlobsPerBlockByVersion(block.Version())
	if block.Version() >= clparams.FuluVersion {
		maxBlobsPerBlock = cfg.GetBlobParameters(block.Slot / cfg.SlotsPerEpoch).MaxBlobsPerBlock
	}
	return misc.ValidateBlobs(block.Body.ExecutionPayload.BlobGasUsed, cfg.MaxBlobGasPerBlock, maxBlobsPerBlock, expectedBlobHashes, &transactions)
}

func collectOnBlockLatencyToUnixTime(ethClock eth_clock.EthereumClock, slot uint64) {
	currSlot := ethClock.GetCurrentSlot()
	if slot != currSlot {
		return
	}
	initialSlotTime := ethClock.GetSlotTime(slot)
	monitor.ObserveBlockImportingLatency(initialSlotTime)
}

func (f *ForkChoiceStore) OnBlock(ctx context.Context, block *cltypes.SignedBeaconBlock, newPayload, fullValidation, checkDataAvaiability bool) error {
	blockEpoch := f.computeEpochAtSlot(block.Block.Slot)
	blockVersion := f.beaconCfg.GetCurrentStateVersion(blockEpoch)
	var dependentSlot uint64
	if blockVersion == clparams.FuluVersion && blockEpoch > f.beaconCfg.MinSeedLookahead {
		dependentSlot = f.computeStartSlotAtEpoch(blockEpoch-f.beaconCfg.MinSeedLookahead) - 1
	}

	// Loading the justified state can hit disk. Retry if the checkpoint changed
	// while loading, before making any changes to the store.
	var cs *checkpointState
	var justified solid.Checkpoint
	for {
		if f.Slot() < block.Block.Slot {
			return errors.New("block is too early compared to current_slot")
		}
		justified = f.JustifiedCheckpoint()
		cs = nil
		if dependentSlot > f.computeStartSlotAtEpoch(f.FinalizedCheckpoint().Epoch) &&
			block.Block.Slot == f.Slot() && f.shouldApplyProposerBoost() && f.ProposerBoostRoot() == (common.Hash{}) {
			if _, ok := f.forkGraph.GetHeader(justified.Root); ok {
				var err error
				cs, err = f.getCheckpointState(justified)
				if err != nil {
					return err
				}
			}
		}
		f.mu.Lock()
		if justified == f.JustifiedCheckpoint() {
			break
		}
		f.mu.Unlock()
	}
	unlocked := false
	defer func() {
		if !unlocked {
			f.mu.Unlock()
		}
	}()
	f.headHash = common.Hash{}
	f.headPayloadStatus = cltypes.PayloadStatusPending
	start := time.Now()
	blockRoot, err := block.Block.HashSSZ()
	if err != nil {
		return err
	}
	if blockVersion < clparams.GloasVersion && f.forkGraph.IsInvalidExecution(blockRoot) {
		return errors.New("invalid execution branch")
	}
	if f.forkGraph.IsInvalidExecution(block.Block.ParentRoot) {
		parent, ok := f.forkGraph.GetBlock(block.Block.ParentRoot)
		if !ok || parent == nil || parent.Version() < clparams.GloasVersion {
			return errors.New("invalid execution branch")
		}
	}
	// Check that block is later than the finalized epoch slot (optimization to reduce calls to get_ancestor)
	finalizedCheckpoint := f.finalizedCheckpoint.Load().(solid.Checkpoint)
	finalizedSlot := f.finalizedAncestorSlot(finalizedCheckpoint.Epoch)
	if block.Block.Slot <= finalizedSlot {
		return ErrNotFinalizedDescendant
	}
	// Check block is a descendant of the finalized block at the checkpoint finalized slot
	if ancestorNode := f.Ancestor(block.Block.ParentRoot, finalizedSlot); ancestorNode.Root != finalizedCheckpoint.Root {
		return ErrNotFinalizedDescendant
	}

	// Validate parent payload status path early (before expensive operations)
	if blockVersion >= clparams.FuluVersion && blockEpoch >= f.beaconCfg.AttesterSlashingsDisabledEpoch && block.Block.Body.AttesterSlashings.Len() != 0 {
		return errors.New("attester slashings disabled at block epoch")
	}
	isGloas := blockVersion >= clparams.GloasVersion
	if isGloas {
		if err := f.validateParentPayloadPath(block.Block); err != nil {
			return err
		}
	}

	// Pre-GLOAS execution payload processing.
	// In GLOAS, ExecutionPayload and BlobKzgCommitments are nil in BeaconBlock.
	// These fields are handled separately in OnExecutionPayload when the envelope arrives.
	startEngine := time.Now()
	isVerifiedExecutionPayload := f.verifiedExecutionPayload.Contains(blockRoot)
	if blockVersion < clparams.GloasVersion {
		// Find the versioned hashes from blob commitments
		var versionedHashes []common.Hash
		if newPayload && f.engine != nil && block.Version() >= clparams.DenebVersion {
			versionedHashes = []common.Hash{}
			solid.RangeErr[*cltypes.KZGCommitment](block.Block.Body.BlobKzgCommitments, func(i1 int, k *cltypes.KZGCommitment, i2 int) error {
				versionedHash, err := utils.KzgCommitmentToVersionedHash(common.Bytes48(*k))
				if err != nil {
					return err
				}
				versionedHashes = append(versionedHashes, versionedHash)
				return nil
			})
		}

		// Check if EL has blobs
		elHasBlobs := false
		if f.engine != nil && f.peerDas != nil && checkDataAvaiability && block.Block.Body.BlobKzgCommitments.Len() > 0 && !f.peerDas.IsArchivedMode() {
			blobsWithProof, proofs, err := f.engine.GetBlobs(ctx, versionedHashes, block.Version())
			if err != nil {
				log.Warn("OnBlock: GetBlobs failed", "blockRoot", common.Hash(blockRoot), "err", err)
			}
			elHasBlobs = err == nil && len(blobsWithProof) == len(versionedHashes) && len(proofs) == len(versionedHashes)
			log.Trace("OnBlock: EL blob data availability", "blockRoot", common.Hash(blockRoot), "elHasBlobs", elHasBlobs)
		}

		// Check if blob data is available (skip if blobs are in txpool)
		if checkDataAvaiability && block.Block.Body.BlobKzgCommitments.Len() > 0 && !elHasBlobs {
			if block.Version() >= clparams.FuluVersion && f.peerDas != nil {
				available, err := f.peerDas.IsDataAvailable(block.Block.Slot, blockRoot)
				if err != nil {
					return err
				}
				if !available {
					if f.syncedDataManager.Syncing() {
						return ErrEIP7594ColumnDataNotAvailable
					} else {
						if err := f.peerDas.SyncColumnDataLater(block); err != nil {
							log.Warn("failed to schedule deferred column data sync", "slot", block.Block.Slot, "blockRoot", blockRoot, "err", err)
						}
					}
				}
			} else if block.Version() >= clparams.DenebVersion {
				if err := f.isDataAvailable(ctx, block.Block.Slot, blockRoot, block.Block.Body.BlobKzgCommitments); err != nil {
					if errors.Is(err, ErrEIP4844DataNotAvailable) {
						return err
					}
					return fmt.Errorf("OnBlock: data is not available for block %x: %v", common.Hash(blockRoot), err)
				}
				if f.highestSeen.Load() < block.Block.Slot {
					collectOnBlockLatencyToUnixTime(f.ethClock, block.Block.Slot)
				}
			}
		}

		// Get execution requests list for Electra+
		var executionRequestsList []hexutil.Bytes
		if block.Version() >= clparams.ElectraVersion {
			executionRequestsList = block.Block.Body.GetExecutionRequestsList()
			if executionRequestsList == nil {
				executionRequestsList = []hexutil.Bytes{}
			}
		}

		// Call NewPayload to validate execution payload
		if newPayload && f.engine != nil && !isVerifiedExecutionPayload {
			if block.Version() >= clparams.DenebVersion {
				if err := verifyKzgCommitmentsAgainstTransactions(f.beaconCfg, block.Block); err != nil {
					return fmt.Errorf("OnBlock: failed to process kzg commitments: %v", err)
				}
			}
			timeStartExec := time.Now()
			payloadStatus, err := f.engine.NewPayload(ctx, block.Block.Body.ExecutionPayload, &block.Block.ParentRoot, versionedHashes, executionRequestsList)
			monitor.ObserveNewPayloadTime(timeStartExec)
			log.Trace("[OnBlock] NewPayload", "status", payloadStatus, "blockSlot", block.Block.Slot)

			// Track payload status by execution block hash for GLOAS parent payload validation
			executionBlockHash := block.Block.Body.ExecutionPayload.BlockHash
			f.executionPayloadStatus.Add(executionBlockHash, payloadStatus)

			switch payloadStatus {
			case execution_client.PayloadStatusNone:
				log.Debug("OnBlock: EL failed to process block", "block", common.Hash(blockRoot), "err", err)
				return fmt.Errorf("%w: %v", ErrNewPayloadNoStatus, err)
			case execution_client.PayloadStatusNotValidated:
				log.Trace("OnBlock: block is not validated yet", "block", common.Hash(blockRoot))
				// optimistic block candidate
				if err := f.optimisticStore.AddOptimisticCandidate(blockRoot, block.Block); err != nil {
					return fmt.Errorf("failed to add block to optimistic store: %v", err)
				}
			case execution_client.PayloadStatusInvalidated:
				log.Warn("OnBlock: block is invalid", "block", common.Hash(blockRoot), "err", err)
				f.forkGraph.MarkHeaderAsInvalid(blockRoot)
				var invalid *execution_client.InvalidPayload
				if errors.As(err, &invalid) {
					if err := f.invalidateOptimisticBranch(block.Block, invalid.LatestValidHash); err != nil {
						return err
					}
				}
				// remove from optimistic candidate
				if err := f.optimisticStore.InvalidateBlock(blockRoot, block.Block); err != nil {
					return fmt.Errorf("failed to remove block from optimistic store: %v", err)
				}
				return errors.New("block is invalid")
			case execution_client.PayloadStatusValidated:
				log.Trace("OnBlock: block is validated", "block", common.Hash(blockRoot))
				// remove from optimistic candidate
				if err := f.optimisticStore.ValidateBlock(blockRoot, block.Block); err != nil {
					return fmt.Errorf("failed to validate block in optimistic store: %v", err)
				}
				f.verifiedExecutionPayload.Add(blockRoot, struct{}{})
			}
			if err != nil {
				return fmt.Errorf("newPayload failed: %v", err)
			}
		}
	}
	log.Trace("OnBlock: engine", "elapsed", time.Since(startEngine))
	// Update highestSeen early so aggregate/attestation acceptance uses the
	// latest slot even if AddChainSegment returns PreValidated.
	if block.Block.Slot > f.highestSeen.Load() {
		f.highestSeen.Store(block.Block.Slot)
		f.highestSeenRoot.Store(common.Hash(blockRoot))
	}
	// A timely Fulu block must share the pre-import head's shuffling dependency.
	sameShuffling := true
	if dependentSlot > finalizedSlot && block.Block.Slot == f.Slot() && f.shouldApplyProposerBoost() && f.ProposerBoostRoot() == (common.Hash{}) {
		head := f.forkGraph.AnchorRoot()
		if cs != nil {
			head, _, err = f.getHeadLocked(justified, cs, nil)
			f.headHash = common.Hash{}
			if err != nil {
				return err
			}
		}
		sameShuffling = f.Ancestor(head, dependentSlot).Root == f.Ancestor(block.Block.ParentRoot, dependentSlot).Root
	}
	startStateProcess := time.Now()

	// [Modified in Gloas:EIP7732 defer-payload] With deferred payload processing,
	// there is only one state per block root. The execution effects from the parent's
	// payload are applied during ProcessParentExecutionPayload (called by TransitionState),
	// not via a separate execution_payload_state. We still validate that the parent's
	// payload was received (store.payloads check) via validateParentPayloadPath above.

	lastProcessedState, status, err := f.forkGraph.AddChainSegment(block, fullValidation)
	if err != nil {
		return err
	}
	monitor.ObserveFullBlockProcessingTime(startStateProcess)
	if status != fork_graph.Success {
		log.Debug("[OnBlock] AddChainSegment non-success", "status", status.String(), "slot", block.Block.Slot)
	}
	switch status {
	case fork_graph.PreValidated:
		return nil
	case fork_graph.Success:
		f.updateChildren(block.Block.Slot-1, block.Block.ParentRoot, blockRoot) // parent slot can be innacurate
	case fork_graph.BelowAnchor:
		log.Debug("replay block", "status", status.String())
		return nil
	case fork_graph.MissingSegment:
		return ErrMissingSegment
	default:
		return fmt.Errorf("replay block, status %+v", status)
	}
	if block.Block.Body.ExecutionPayload != nil {
		f.eth2Roots.Add(blockRoot, block.Block.Body.ExecutionPayload.BlockHash)
	} else if blockVersion >= clparams.GloasVersion {
		// [New in Gloas:EIP7732] No ExecutionPayload in beacon block (GLOAS separates them).
		// Inherit parent's execution head as a placeholder so FCU sends a valid (non-zero) hash.
		// OnExecutionPayload will overwrite this with the real payload hash if the envelope arrives (FULL path).
		// If the envelope never arrives (EMPTY path), the parent hash is the correct EL head anyway.
		if parentHash, ok := f.eth2Roots.Get(block.Block.ParentRoot); ok {
			f.eth2Roots.Add(blockRoot, parentHash)
		}
	}
	// Note: highestSeen was already updated before AddChainSegment (line ~216)
	// so aggregates/attestations for this slot are accepted promptly. No second
	// update needed here.

	// Remove the parent from the head set
	delete(f.headSet, block.Block.ParentRoot)
	f.headSet[blockRoot] = struct{}{}
	// record_block_timeliness: store [block_timely, ptc_timely] vector.
	// [Modified in Gloas:EIP7732] Post-GLOAS stores a two-element timeliness vector;
	// pre-GLOAS stores [block_timely, false]. See recordBlockTimeliness for details.
	f.recordBlockTimeliness(block.Block, common.Hash(blockRoot))
	// update_proposer_boost_root: conditionally set proposer boost root.
	// Separated from recordBlockTimeliness per spec: checks timeliness + proposer index.
	if sameShuffling {
		f.updateProposerBoostRoot(block.Block, common.Hash(blockRoot))
	}

	// [New in Gloas:EIP7732] GLOAS-specific on_block logic (post state transition)
	var appliedEnvelope *cltypes.ExecutionPayloadEnvelope
	if blockVersion >= clparams.GloasVersion {
		// Initialize payload timeliness and data availability votes for this block
		f.payloadTimelinessVote.Store(common.Hash(blockRoot), [clparams.PtcSize]int8{})
		f.payloadDataAvailabilityVote.Store(common.Hash(blockRoot), [clparams.PtcSize]int8{})

		// Notify PTC messages from payload attestations in the block.
		// Skip during forward sync (newPayload=false) — PTC votes only matter
		// for fork choice at the chain tip, not for historical blocks.
		if block.Block.Body.PayloadAttestations != nil && newPayload {
			f.notifyPtcMessages(lastProcessedState, block.Block.Body.PayloadAttestations)
		}

		// [New in Gloas:EIP7732] Check if there's a pending envelope waiting for this block.
		// This handles the case where envelope arrives before the block via gossip.
		// IMPORTANT: must run BEFORE ProcessJustificationBitsAndFinality below, which
		// temporarily mutates the state for unrealized justification. The envelope's
		// ProcessExecutionPayloadEnvelope spec check requires state.HashSSZ() to match
		// the block's state_root, and the mutation+restoration cycle can cause the
		// incremental hash cache to diverge.
		if pending, ok := f.pendingLocalSelfBuildEnvelopes.Get(common.Hash(blockRoot)); ok {
			f.pendingLocalSelfBuildEnvelopes.Remove(common.Hash(blockRoot))
			log.Trace("OnBlock: processing pending local self-build envelope", "blockRoot", common.Hash(blockRoot))
			applied, applyErr := f.applyLocalSelfBuildEnvelopeLocked(ctx, pending)
			if applyErr != nil {
				log.Warn("OnBlock: failed to process pending local self-build envelope", "blockRoot", common.Hash(blockRoot), "err", applyErr)
			} else if applied {
				appliedEnvelope = pending.Message
			}
		}
	}
	if lastProcessedState.Slot()%f.beaconCfg.SlotsPerEpoch == 0 {
		// Update randao mixes
		r := solid.NewHashVector(int(f.beaconCfg.EpochsPerHistoricalVector))
		lastProcessedState.RandaoMixes().CopyTo(r)
		f.randaoMixesLists.Add(blockRoot, r)
	} else {
		f.randaoDeltas.Add(blockRoot, randaoDelta{
			epoch: state.Epoch(lastProcessedState),
			delta: lastProcessedState.GetRandaoMixes(state.Epoch(lastProcessedState)),
		})
	}
	f.participation.Add(state.Epoch(lastProcessedState), lastProcessedState.CurrentEpochParticipation().Copy())
	f.preverifiedSizes.Add(blockRoot, preverifiedAppendListsSizes{
		validatorLength:           uint64(lastProcessedState.ValidatorLength()),
		historicalRootsLength:     lastProcessedState.HistoricalRootsLength(),
		historicalSummariesLength: lastProcessedState.HistoricalSummariesLength(),
	})
	f.finalityCheckpoints.Add(blockRoot, finalityCheckpoints{
		finalizedCheckpoint:         lastProcessedState.FinalizedCheckpoint(),
		currentJustifiedCheckpoint:  lastProcessedState.CurrentJustifiedCheckpoint(),
		previousJustifiedCheckpoint: lastProcessedState.PreviousJustifiedCheckpoint(),
	})

	if err := f.addPendingConsolidations(blockRoot, lastProcessedState.PendingConsolidations()); err != nil {
		return err
	}
	if err := f.addPendingDeposits(blockRoot, lastProcessedState.PendingDeposits()); err != nil {
		return err
	}
	if err := f.addPendingPartialWithdrawals(blockRoot, lastProcessedState.PendingPartialWithdrawals()); err != nil {
		return err
	}
	if err := f.addProposerLookahead(block.Block.Slot, lastProcessedState.ProposerLookahead()); err != nil {
		return err
	}

	f.totalActiveBalances.Add(blockRoot, lastProcessedState.GetTotalActiveBalance())
	// Update checkpoints
	f.updateCheckpoints(lastProcessedState.CurrentJustifiedCheckpoint(), lastProcessedState.FinalizedCheckpoint())
	// First thing save previous values of the checkpoints (avoid memory copy of all states and ensure easy revert)
	var (
		previousJustifiedCheckpoint = lastProcessedState.PreviousJustifiedCheckpoint()
		currentJustifiedCheckpoint  = lastProcessedState.CurrentJustifiedCheckpoint()
		stateFinalized              = lastProcessedState.FinalizedCheckpoint()
		justificationBits           = lastProcessedState.JustificationBits().Copy()
	)
	f.operationsPool.NotifyBlock(block.Block)

	// Eagerly compute unrealized justification and finality (spec: compute_pulled_up_tip)
	if err := statechange.ProcessJustificationBitsAndFinality(lastProcessedState, nil); err != nil {
		return err
	}
	// Capture post-pull-up values BEFORE restoring lastProcessedState so the
	// prior-epoch updateCheckpoints below can use them per spec
	// (compute_pulled_up_tip uses state.current_justified_checkpoint AFTER
	// process_justification_and_finalization, not before).
	postPullupJustified := lastProcessedState.CurrentJustifiedCheckpoint()
	postPullupFinalized := lastProcessedState.FinalizedCheckpoint()
	// Store per-block unrealized checkpoints (spec: store.unrealized_justifications[block_root])
	f.unrealizedJustifications.Store(common.Hash(blockRoot), postPullupJustified)
	f.unrealizedFinalizations.Store(common.Hash(blockRoot), postPullupFinalized)
	f.updateUnrealizedCheckpoints(postPullupJustified, postPullupFinalized)
	// Set the changed value pre-simulation
	lastProcessedState.SetPreviousJustifiedCheckpoint(previousJustifiedCheckpoint)
	lastProcessedState.SetCurrentJustifiedCheckpoint(currentJustifiedCheckpoint)
	lastProcessedState.SetFinalizedCheckpoint(stateFinalized)
	lastProcessedState.SetJustificationBits(justificationBits)

	// Spec compute_pulled_up_tip: if the block is from a prior epoch, apply the
	// post-pull-up checkpoints to the store. Previously this used the restored
	// pre-pull-up values, which meant store.justified/finalized lagged what
	// the spec would have for late-arriving prior-epoch blocks.
	currentEpoch := f.computeEpochAtSlot(f.Slot())
	if blockEpoch < currentEpoch {
		f.updateCheckpoints(postPullupJustified, postPullupFinalized)
	}
	f.emitters.State().SendBlock(&beaconevents.BlockData{
		Slot:                block.Block.Slot,
		Block:               blockRoot,
		ExecutionOptimistic: f.optimisticStore.IsOptimistic(blockRoot),
	})

	if !isVerifiedExecutionPayload {
		log.Debug("OnBlock", "elapsed", time.Since(start), "slot", block.Block.Slot)
	}

	if f.peerDas != nil {
		if connectedValidators := f.localValidators.GetValidators(); len(connectedValidators) > 0 {
			// update the custody requirement whenever we see a new block
			custodyRequirement := state.GetValidatorsCustodyRequirement(lastProcessedState, connectedValidators)
			f.peerDas.UpdateValidatorsCustody(custodyRequirement)
		}
	}

	// Release lock (via defer) before writing DB indices for the applied envelope.
	unlocked = true
	f.mu.Unlock()

	// Write execution payload envelope indices outside f.mu to avoid deadlock
	// with postForkchoiceOperations (which holds MDBX tx then needs f.mu.RLock).
	if appliedEnvelope != nil && f.db != nil {
		if err := f.db.Update(ctx, func(tx kv.RwTx) error {
			return beacon_indicies.WriteExecutionPayloadEnvelopeIndicies(tx, common.Hash(blockRoot), appliedEnvelope)
		}); err != nil {
			log.Warn("OnBlock: failed to write execution payload indices for pending envelope",
				"blockRoot", common.Hash(blockRoot), "err", err)
		}
	}

	return nil
}

func (f *ForkChoiceStore) isDataAvailable(ctx context.Context, slot uint64, blockRoot common.Hash, blobKzgCommitments *solid.ListSSZ[*cltypes.KZGCommitment]) error {
	if f.blobStorage == nil {
		return nil
	}

	commitmentsLeftToCheck := map[common.Bytes48]struct{}{}
	blobKzgCommitments.Range(func(index int, value *cltypes.KZGCommitment, length int) bool {
		commitmentsLeftToCheck[common.Bytes48(*value)] = struct{}{}
		return true
	})
	// Blobs are preverified so we skip verification, we just need to check if commitments checks out.
	sidecars, foundOnDisk, err := f.blobStorage.ReadBlobSidecars(ctx, slot, blockRoot)
	if err != nil {
		return fmt.Errorf("cannot check data avaiability. failed to read blob sidecars: %v", err)
	}
	if !foundOnDisk {
		sidecars = f.hotSidecars[blockRoot] // take it from memory
	}

	if blobKzgCommitments.Len() != len(sidecars) {
		return ErrEIP4844DataNotAvailable // This should then schedule the block for reprocessing
	}
	for _, sidecar := range sidecars {
		delete(commitmentsLeftToCheck, sidecar.KzgCommitment)
	}
	if len(commitmentsLeftToCheck) > 0 {
		return ErrEIP4844DataNotAvailable // This should then schedule the block for reprocessing
	}
	if !foundOnDisk {
		// If we didn't find the sidecars on disk, we should write them to disk now
		sort.Slice(sidecars, func(i, j int) bool {
			return sidecars[i].Index < sidecars[j].Index
		})
		if err := f.blobStorage.WriteBlobSidecars(ctx, blockRoot, sidecars); err != nil {
			return fmt.Errorf("failed to write blob sidecars: %v", err)
		}
	}
	return nil
}

// invalidateOptimisticBranch only cuts an optimistic chain if it connects to
// the engine's latest valid execution hash. The caller holds f.mu.
func (f *ForkChoiceStore) invalidateOptimisticBranch(block *cltypes.BeaconBlock, latest common.Hash) error {
	if latest == (common.Hash{}) {
		return nil
	}
	root := block.ParentRoot
	parentHash := block.Body.ExecutionPayload.ParentHash
	var first common.Hash
	var firstBlock *cltypes.BeaconBlock
	finalizedSlot := f.computeStartSlotAtEpoch(f.FinalizedCheckpoint().Epoch)
	justified := f.JustifiedCheckpoint().Root
	for parentHash != latest {
		if root == justified || !f.optimisticStore.IsOptimistic(root) || f.verifiedExecutionPayload.Contains(root) {
			return nil
		}
		parent, ok := f.forkGraph.GetBlock(root)
		if !ok || parent.Block.Slot <= finalizedSlot || parent.Block.Body.ExecutionPayload == nil || parent.Block.Body.ExecutionPayload.BlockHash != parentHash {
			return nil
		}
		first, firstBlock = root, parent.Block
		parentHash = firstBlock.Body.ExecutionPayload.ParentHash
		root = firstBlock.ParentRoot
	}
	if firstBlock == nil {
		return nil
	}
	if err := f.optimisticStore.InvalidateBlock(first, firstBlock); err != nil {
		return err
	}
	pending := []common.Hash{first}
	for len(pending) > 0 {
		root := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		pending = append(pending, f.children(root)...)
		f.forkGraph.MarkHeaderAsInvalid(root)
	}
	return nil
}

// VerifyProposer checks a block's proposer and signature against the state of its
// parent, which must be known. Beyond the lookahead of that state any validator
// may have signed: only the block's own import can tell.
func (f *ForkChoiceStore) VerifyProposer(blk *cltypes.SignedBeaconBlock) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	parent, err := f.forkGraph.GetState(blk.Block.ParentRoot, false)
	if err != nil {
		return err
	}
	if parent == nil {
		return errors.New("the parent's state is not known")
	}
	if parent.Version() >= clparams.FuluVersion {
		start := parent.Slot() - parent.Slot()%f.beaconCfg.SlotsPerEpoch
		lookahead := parent.GetProposerLookahead()
		if at := blk.Block.Slot - start; blk.Block.Slot >= start && at < uint64(lookahead.Length()) && lookahead.Get(int(at)) != blk.Block.ProposerIndex {
			return errors.New("not the proposer of the slot")
		}
	}
	if ok, err := eth2.VerifyBlockSignature(parent, blk); err != nil {
		return err
	} else if !ok {
		return errors.New("wrong proposer signature")
	}
	return nil
}

// VerifyGossipProposer checks the signed message without looking up its parent.
// The second result is false if the head cannot yet tell us the proposer.
func (f *ForkChoiceStore) VerifyGossipProposer(blk *cltypes.SignedBeaconBlock) (valid, available bool) {
	root, _, err := f.GetHead(nil)
	if err != nil {
		return false, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	head, err := f.forkGraph.GetState(root, false)
	if err != nil || head == nil {
		return false, false
	}
	slot := blk.Block.Slot
	if blk.Block.ProposerIndex >= uint64(head.ValidatorLength()) {
		return false, blk.Block.ParentRoot == root
	}
	var expected uint64
	if head.Version() >= clparams.FuluVersion {
		start := head.Slot() - head.Slot()%f.beaconCfg.SlotsPerEpoch
		lookahead := head.GetProposerLookahead()
		if slot < start || slot-start >= uint64(lookahead.Length()) {
			return false, false
		}
		expected = lookahead.Get(int(slot - start))
	} else {
		expected, err = head.GetBeaconProposerIndexForSlot(slot)
		if err != nil {
			return false, false
		}
	}
	if expected != blk.Block.ProposerIndex && blk.Block.ParentRoot == root {
		return false, true
	}
	if ok, err := eth2.VerifyBlockSignature(head, blk); err != nil || !ok {
		return false, true
	}
	// A competing branch can have a different shuffle. Ignore it here;
	// range sync or a later child's parent walk can still import it.
	if expected != blk.Block.ProposerIndex {
		return false, false
	}
	return true, true
}
