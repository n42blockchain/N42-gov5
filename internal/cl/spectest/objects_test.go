//go:build n42el

package spectest

import (
	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/merkle_tree"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state/raw"
	"github.com/n42blockchain/N42/internal/cl/ssz"
)

func (c vector) newObject(name string) object {
	cfg, v := c.cfg, c.v
	switch name {
	case "DepositMessage":
		return &specContainer{fields: []any{make([]byte, 48), make([]byte, 32), new(uint64)}}
	case "Eth1Block":
		// Phase 0 validator.md uses this name for the deposit snapshot.
		return &specContainer{fields: []any{new(uint64), make([]byte, 32), new(uint64)}}
	case "ForkData":
		return &specContainer{fields: []any{make([]byte, 4), make([]byte, 32)}}
	case "SigningData":
		return &specContainer{fields: []any{make([]byte, 32), make([]byte, 32)}}
	case "PowBlock":
		return &specContainer{fields: []any{make([]byte, 32), make([]byte, 32), make([]byte, 32)}}
	case "PartialDataColumnGroupID":
		fields := []any{make([]byte, 32)}
		if v >= clparams.GloasVersion {
			fields = append(fields, new(uint64))
		}
		return &specContainer{fields: fields}
	case "NewPayloadRequest":
		return &specContainer{progressive: v >= clparams.GloasVersion, fields: []any{
			cltypes.NewEth1Block(v, cfg),
			solid.NewHashList(cltypes.MaxBlobsCommittmentsPerBlock),
			make([]byte, 32),
			cltypes.NewExecutionRequestsWithVersion(cfg, v),
		}}

	case "AggregateAndProof":
		return new(cltypes.AggregateAndProof)
	case "AggregationBits":
		return solid.NewBitList(0, int(cfg.MaxCommitteesPerSlot)*2048)
	case "Attestation":
		return new(solid.Attestation)
	case "AttestationData":
		return new(solid.AttestationData)
	case "Attestations":
		return cltypes.NewBeaconBody(cfg, v).Attestations
	case "AttesterSlashing":
		return cltypes.NewAttesterSlashing(v)
	case "AttesterSlashings":
		return cltypes.NewBeaconBody(cfg, v).AttesterSlashings
	case "AttestingIndices":
		return solid.NewUint64ListSSZ(int(cfg.MaxCommitteesPerSlot) * 2048)
	case "BLSToExecutionChange":
		return new(cltypes.BLSToExecutionChange)
	case "BLSToExecutionChanges":
		return cltypes.NewBeaconBody(cfg, v).ExecutionChanges
	case "BeaconBlock":
		return cltypes.NewBeaconBlock(cfg, v)
	case "BeaconBlockBody":
		return cltypes.NewBeaconBody(cfg, v)
	case "BeaconBlockHeader":
		return new(cltypes.BeaconBlockHeader)
	case "BeaconState":
		return raw.New(cfg)
	case "BlobKZGCommitments":
		if v >= clparams.GloasVersion {
			return solid.NewStaticProgressiveListSSZ[*cltypes.KZGCommitment](int(cfg.MaxBlobCommittmentsPerBlock), 48)
		}
		return solid.NewStaticListSSZ[*cltypes.KZGCommitment](int(cfg.MaxBlobCommittmentsPerBlock), 48)
	case "BuilderDepositRequest":
		return new(solid.BuilderDepositRequest)
	case "BuilderDepositRequests":
		return cltypes.NewExecutionRequestsWithVersion(cfg, v).BuilderDeposits
	case "BuilderExitRequest":
		return new(solid.BuilderExitRequest)
	case "BuilderExitRequests":
		return cltypes.NewExecutionRequestsWithVersion(cfg, v).BuilderExits
	case "Builder":
		return new(cltypes.Builder)
	case "BuilderPendingPayment":
		return new(cltypes.BuilderPendingPayment)
	case "BuilderPendingWithdrawal":
		return new(cltypes.BuilderPendingWithdrawal)
	case "CellsBitList":
		return solid.NewBitList(0, int(cfg.MaxBlobCommittmentsPerBlock))
	case "DataColumn":
		return cltypes.NewDataColumnSidecarWithVersion(v).Column
	case "KZGProofs":
		return cltypes.NewDataColumnSidecarWithVersion(v).KzgProofs
	case "Checkpoint":
		return new(solid.Checkpoint)
	case "ConsolidationRequest":
		return new(solid.ConsolidationRequest)
	case "ConsolidationRequests":
		return cltypes.NewExecutionRequestsWithVersion(cfg, v).Consolidations
	case "ContributionAndProof":
		return &cltypes.ContributionAndProof{Contribution: c.newContribution()}
	case "DataColumnSidecar":
		return cltypes.NewDataColumnSidecarWithVersion(v)
	case "DataColumnsByRootIdentifier":
		return cltypes.NewDataColumnsByRootIdentifier()
	case "Deposit":
		return new(cltypes.Deposit)
	case "DepositData":
		return new(cltypes.DepositData)
	case "DepositRequest":
		return new(solid.DepositRequest)
	case "Deposits":
		return cltypes.NewBeaconBody(cfg, v).Deposits
	case "Eth1Data":
		return new(cltypes.Eth1Data)
	case "ExecutionPayload":
		return cltypes.NewEth1Block(v, cfg)
	case "ExecutionPayloadBid":
		return new(cltypes.ExecutionPayloadBid)
	case "ExecutionPayloadEnvelope":
		return cltypes.NewExecutionPayloadEnvelope(cfg)
	case "ExecutionPayloadHeader":
		return cltypes.NewEth1Header(v)
	case "ExecutionRequests":
		return cltypes.NewExecutionRequestsWithVersion(cfg, v)
	case "Fork":
		return new(cltypes.Fork)
	case "HistoricalSummary":
		return new(cltypes.HistoricalSummary)
	case "IndexedAttestation":
		return cltypes.NewIndexedAttestationWithConfig(v, cfg)
	case "IndexedPayloadAttestation":
		return cltypes.NewIndexedPayloadAttestation(cfg)
	case "LightClientBootstrap":
		return cltypes.NewLightClientBootstrap(v, cfg)
	case "LightClientFinalityUpdate":
		return cltypes.NewLightClientFinalityUpdate(v, cfg)
	case "LightClientHeader":
		return cltypes.NewLightClientHeader(v)
	case "LightClientOptimisticUpdate":
		return cltypes.NewLightClientOptimisticUpdate(v, cfg)
	case "LightClientUpdate":
		return cltypes.NewLightClientUpdate(v, cfg)
	case "MatrixEntry":
		return new(cltypes.MatrixEntry)
	case "PartialDataColumnHeader":
		return new(cltypes.PartialDataColumnHeader)
	case "PartialDataColumnPartsMetadata":
		return cltypes.NewPartialDataColumnPartsMetadata(v)
	case "PartialDataColumnSidecar":
		return new(cltypes.PartialDataColumnSidecar)
	case "PayloadAttestation":
		return &cltypes.PayloadAttestation{AggregationBits: solid.NewBitVector(int(cfg.PtcSize))}
	case "PayloadAttestationData":
		return new(cltypes.PayloadAttestationData)
	case "PayloadAttestationMessage":
		return new(cltypes.PayloadAttestationMessage)
	case "PayloadAttestations":
		return cltypes.NewBeaconBody(cfg, v).PayloadAttestations
	case "PendingConsolidation":
		return new(solid.PendingConsolidation)
	case "PendingDeposit":
		return new(solid.PendingDeposit)
	case "PendingPartialWithdrawal":
		return new(solid.PendingPartialWithdrawal)
	case "ProposerPreferences":
		return new(cltypes.ProposerPreferences)
	case "ProposerSlashing":
		return new(cltypes.ProposerSlashing)
	case "ProposerSlashings":
		return cltypes.NewBeaconBody(cfg, v).ProposerSlashings
	case "SignedAggregateAndProof":
		return new(cltypes.SignedAggregateAndProof)
	case "SignedBLSToExecutionChange":
		return new(cltypes.SignedBLSToExecutionChange)
	case "SignedBeaconBlock":
		return cltypes.NewSignedBeaconBlock(cfg, v)
	case "SignedBeaconBlockHeader":
		return new(cltypes.SignedBeaconBlockHeader)
	case "SignedContributionAndProof":
		return &cltypes.SignedContributionAndProof{Message: &cltypes.ContributionAndProof{Contribution: c.newContribution()}}
	case "SignedExecutionPayloadBid":
		return new(cltypes.SignedExecutionPayloadBid)
	case "SignedExecutionPayloadEnvelope":
		return &cltypes.SignedExecutionPayloadEnvelope{Message: cltypes.NewExecutionPayloadEnvelope(cfg)}
	case "SignedProposerPreferences":
		return new(cltypes.SignedProposerPreferences)
	case "SignedVoluntaryExit":
		return new(cltypes.SignedVoluntaryExit)
	case "SingleAttestation":
		return new(solid.SingleAttestation)
	case "SyncAggregate":
		return cltypes.NewSyncAggregateWithSize(int(cfg.SyncCommitteeSize) / 8)
	case "SyncAggregatorSelectionData":
		return new(cltypes.SyncAggregatorSelectionData)
	case "SyncCommittee":
		return solid.NewSyncCommitteeWithSize(int(cfg.SyncCommitteeSize))
	case "SyncCommitteeContribution":
		return c.newContribution()
	case "SyncCommitteeMessage":
		return new(cltypes.SyncCommitteeMessage)
	case "Transactions":
		return new(solid.TransactionsSSZ)
	case "Validator":
		return solid.NewValidator()
	case "VoluntaryExit":
		return new(cltypes.VoluntaryExit)
	case "VoluntaryExits":
		return cltypes.NewBeaconBody(cfg, v).VoluntaryExits
	case "Withdrawal":
		return new(cltypes.Withdrawal)
	case "WithdrawalRequest":
		return new(solid.WithdrawalRequest)
	case "WithdrawalRequests":
		return cltypes.NewExecutionRequestsWithVersion(cfg, v).Withdrawals
	case "Withdrawals":
		return cltypes.NewExecutionPayloadWithdrawals(v, cfg)
	}
	return nil
}

func (c vector) newContribution() *cltypes.Contribution {
	contribution := new(cltypes.Contribution)
	contribution.SetAggregationBitsSize(c.cfg.SyncCommitteeAggregationBitsSize())
	return contribution
}

// specContainer uses the client codec for spec containers without standalone Go types.
type specContainer struct {
	fields      []any
	progressive bool
}

func (o *specContainer) DecodeSSZ(data []byte, version int) error {
	return ssz2.UnmarshalSSZStrict(data, version, o.fields...)
}
func (o *specContainer) EncodeSSZ(dst []byte) ([]byte, error) {
	return ssz2.MarshalSSZ(dst, o.fields...)
}
func (o *specContainer) HashSSZ() ([32]byte, error) {
	if o.progressive {
		return merkle_tree.ProgressiveContainerRootAll(o.fields...)
	}
	return merkle_tree.HashTreeRoot(o.fields...)
}
