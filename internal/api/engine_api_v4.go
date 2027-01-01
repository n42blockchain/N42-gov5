// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

// Engine API v4 for Pectra
// Reference: https://github.com/ethereum/execution-apis/blob/main/src/engine/prague.md

package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/bal"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// =============================================================================
// Engine API v4 Types (Pectra)
// =============================================================================

// ExecutionPayloadV4 extends ExecutionPayloadV3 with Pectra fields
type ExecutionPayloadV4 struct {
	// Base fields from V3
	ParentHash    types.Hash      `json:"parentHash"`
	FeeRecipient  types.Address   `json:"feeRecipient"`
	StateRoot     types.Hash      `json:"stateRoot"`
	ReceiptsRoot  types.Hash      `json:"receiptsRoot"`
	LogsBloom     hexutil.Bytes   `json:"logsBloom"`
	PrevRandao    types.Hash      `json:"prevRandao"`
	BlockNumber   hexutil.Uint64  `json:"blockNumber"`
	GasLimit      hexutil.Uint64  `json:"gasLimit"`
	GasUsed       hexutil.Uint64  `json:"gasUsed"`
	Timestamp     hexutil.Uint64  `json:"timestamp"`
	ExtraData     hexutil.Bytes   `json:"extraData"`
	BaseFeePerGas *hexutil.Big    `json:"baseFeePerGas"`
	BlockHash     types.Hash      `json:"blockHash"`
	Transactions  []hexutil.Bytes `json:"transactions"`
	Withdrawals   []*Withdrawal   `json:"withdrawals"`

	// Cancun fields
	BlobGasUsed   *hexutil.Uint64 `json:"blobGasUsed"`
	ExcessBlobGas *hexutil.Uint64 `json:"excessBlobGas"`

	// Pectra fields (EIP-7685: Execution layer requests)
	DepositRequests       []DepositRequest       `json:"depositRequests,omitempty"`
	WithdrawalRequests    []WithdrawalRequest    `json:"withdrawalRequests,omitempty"`
	ConsolidationRequests []ConsolidationRequest `json:"consolidationRequests,omitempty"`

	// Amsterdam fields, which belong to newPayloadV5. They are decoded here
	// only so that newPayloadV4 can refuse a payload that carries them.
	BlockAccessList hexutil.Bytes   `json:"blockAccessList,omitempty"`
	SlotNumber      *hexutil.Uint64 `json:"slotNumber,omitempty"`
}

// DepositRequest represents a validator deposit request (EIP-6110)
type DepositRequest struct {
	Pubkey                hexutil.Bytes  `json:"pubkey"`                // BLS public key
	WithdrawalCredentials hexutil.Bytes  `json:"withdrawalCredentials"` // Withdrawal credentials
	Amount                hexutil.Uint64 `json:"amount"`                // Amount in Gwei
	Signature             hexutil.Bytes  `json:"signature"`             // BLS signature
	Index                 hexutil.Uint64 `json:"index"`                 // Deposit index
}

// WithdrawalRequest represents a validator withdrawal request (EIP-7002)
type WithdrawalRequest struct {
	SourceAddress   types.Address  `json:"sourceAddress"`   // Source address
	ValidatorPubkey hexutil.Bytes  `json:"validatorPubkey"` // Validator BLS public key
	Amount          hexutil.Uint64 `json:"amount"`          // Amount in Gwei
}

// ConsolidationRequest represents a validator consolidation request (EIP-7251)
type ConsolidationRequest struct {
	SourceAddress types.Address `json:"sourceAddress"` // Source address
	SourcePubkey  hexutil.Bytes `json:"sourcePubkey"`  // Source validator BLS public key
	TargetPubkey  hexutil.Bytes `json:"targetPubkey"`  // Target validator BLS public key
}

// PayloadAttributesV4 extends PayloadAttributesV3 with the Amsterdam slot
// number, and with an N42 Pectra field.
type PayloadAttributesV4 struct {
	Timestamp             hexutil.Uint64 `json:"timestamp"`
	PrevRandao            types.Hash     `json:"prevRandao"`
	SuggestedFeeRecipient types.Address  `json:"suggestedFeeRecipient"`
	Withdrawals           []*Withdrawal  `json:"withdrawals"`
	ParentBeaconBlockRoot *types.Hash    `json:"parentBeaconBlockRoot"`

	// Pectra additions
	TargetBlobsPerBlock *hexutil.Uint64 `json:"targetBlobsPerBlock,omitempty"` // EIP-7840

	// Amsterdam additions
	SlotNumber *hexutil.Uint64 `json:"slotNumber,omitempty"` // EIP-7843
	// TargetGasLimit is the gas limit the consensus client wants the chain
	// to move towards, which with ePBS (EIP-7732) it passes in the
	// attributes; optional, as in geth.
	TargetGasLimit *hexutil.Uint64 `json:"targetGasLimit,omitempty"`
}

// GetPayloadResponseV4 is the response for engine_getPayloadV4
type GetPayloadResponseV4 struct {
	ExecutionPayload      *ExecutionPayloadV4 `json:"executionPayload"`
	BlockValue            *hexutil.Big        `json:"blockValue"`
	BlobsBundle           *BlobsBundleV1      `json:"blobsBundle"`
	ShouldOverrideBuilder bool                `json:"shouldOverrideBuilder"`
	ExecutionRequests     []hexutil.Bytes     `json:"executionRequests"` // EIP-7685
}

// =============================================================================
// Engine API v4 Methods
// =============================================================================

// EngineAPIv4 provides Engine API v4 methods for Pectra
type EngineAPIv4 struct {
	api  *BlockChainAPI
	blob *EngineAPIBlob // cached to avoid per-call allocation
	v1   *EngineAPIV1   // cached to avoid per-call allocation
}

// NewEngineAPIv4 creates a new Engine API v4 instance
func NewEngineAPIv4(api *BlockChainAPI) *EngineAPIv4 {
	blob := NewEngineAPIBlob(api)
	return &EngineAPIv4{
		api:  api,
		blob: blob,
		v1:   &EngineAPIV1{api: api},
	}
}

func (e *EngineAPIv4) SetStateAdapter(adapter *EngineStateAdapter) {
	if e == nil {
		return
	}
	if e.blob != nil {
		e.blob.SetStateAdapter(adapter)
	}
	if e.v1 != nil {
		e.v1.SetStateAdapter(adapter)
	}
}

func (e *EngineAPIv4) EnableEthELReorgDepth() {
	if e == nil {
		return
	}
	if e.blob != nil {
		e.blob.EnableEthELReorgDepth()
	}
	if e.v1 != nil {
		e.v1.EnableEthELReorgDepth()
	}
}

func (e *EngineAPIv4) SetMissingAncestorObserver(observer func(types.Hash)) {
	if e == nil {
		return
	}
	if e.blob != nil {
		e.blob.SetMissingAncestorObserver(observer)
	}
	if e.v1 != nil {
		e.v1.SetMissingAncestorObserver(observer)
	}
}

func (e *EngineAPIv4) blobAPI() *EngineAPIBlob {
	return e.blob
}

// NewPayloadV4 processes a new execution payload with Pectra support
// engine_newPayloadV4
func (e *EngineAPIv4) NewPayloadV4(
	ctx context.Context,
	payload *ExecutionPayloadV4,
	expectedBlobVersionedHashes []types.Hash,
	parentBeaconBlockRoot *types.Hash,
	executionRequests []hexutil.Bytes,
) (*PayloadStatusV1, error) {
	if payload == nil {
		return invalidPayloadResponse("missing execution payload"), nil
	}
	switch {
	case payload.SlotNumber != nil:
		return nil, &engineInvalidParamsError{msg: "slotNumber before amsterdam"}
	case payload.BlockAccessList != nil:
		return nil, &engineInvalidParamsError{msg: "blockAccessList before amsterdam"}
	}

	// Engine API spec: newPayloadV4 is for Prague and Osaka payloads.
	if !engineForkIn(e.v1.chainConfig(), uint64(payload.BlockNumber), uint64(payload.Timestamp), engineForkPrague, engineForkOsaka) {
		return nil, &engineUnsupportedForkError{msg: "newPayloadV4 called for a timestamp outside Prague/Osaka"}
	}
	return e.newPayloadV4(payload, expectedBlobVersionedHashes, parentBeaconBlockRoot, executionRequests, nil)
}

// AmsterdamPayloadFields are the header inputs an Amsterdam payload adds, for
// in-process callers of NewPayloadV4AnyFork. BlockAccessList is the RLP-encoded
// EIP-7928 list; a caller that has only the header's hash of it sets
// BlockAccessListHash instead.
type AmsterdamPayloadFields struct {
	BlockAccessList     []byte
	BlockAccessListHash *types.Hash
	SlotNumber          uint64
}

// NewPayloadV4AnyFork runs the newPayloadV4 validation and import without
// the fork-range check. It is for in-process callers (the embedded consensus
// client in cmd/eth-el) that import historical blocks of every fork through
// the V4 shape. A package function, not a method, so the RPC server does not
// expose it.
//
// amsterdam is required for a payload whose block carries the EIP-7928 access
// list and slot number, and refused for any other.
func NewPayloadV4AnyFork(
	e *EngineAPIv4,
	payload *ExecutionPayloadV4,
	expectedBlobVersionedHashes []types.Hash,
	parentBeaconBlockRoot *types.Hash,
	executionRequests []hexutil.Bytes,
	amsterdam *AmsterdamPayloadFields,
) (*PayloadStatusV1, error) {
	if payload == nil {
		return invalidPayloadResponse("missing execution payload"), nil
	}
	wantAmsterdam := false
	if cfg := e.v1.chainConfig(); cfg != nil {
		wantAmsterdam = cfg.UsesEIP7928AccessList(uint64(payload.Timestamp))
	}
	switch {
	case wantAmsterdam && amsterdam == nil:
		return nil, &engineInvalidParamsError{msg: "missing block access list and slot number post-amsterdam"}
	case !wantAmsterdam && amsterdam != nil:
		return nil, &engineInvalidParamsError{msg: "block access list and slot number before amsterdam"}
	case amsterdam != nil && amsterdam.BlockAccessList == nil && amsterdam.BlockAccessListHash == nil:
		return nil, &engineInvalidParamsError{msg: "missing block access list post-amsterdam"}
	}
	var fields *amsterdamPayloadFields
	if amsterdam != nil {
		fields = &amsterdamPayloadFields{
			blockAccessList:     amsterdam.BlockAccessList,
			blockAccessListHash: amsterdam.BlockAccessListHash,
			slotNumber:          amsterdam.SlotNumber,
		}
		if amsterdam.BlockAccessList != nil {
			fields.blockAccessListHash = nil
		}
	}
	return e.newPayloadV4(payload, expectedBlobVersionedHashes, parentBeaconBlockRoot, executionRequests, fields)
}

// newPayloadV4 validates and imports a Prague+ payload. amsterdam carries the
// fields an Amsterdam payload (newPayloadV5) adds; it is nil before Amsterdam.
func (e *EngineAPIv4) newPayloadV4(
	payload *ExecutionPayloadV4,
	expectedBlobVersionedHashes []types.Hash,
	parentBeaconBlockRoot *types.Hash,
	executionRequests []hexutil.Bytes,
	amsterdam *amsterdamPayloadFields,
) (*PayloadStatusV1, error) {
	if parentBeaconBlockRoot == nil {
		return invalidPayloadResponse("missing parent beacon block root"), nil
	}
	if payload.Withdrawals == nil {
		return invalidPayloadResponse("missing withdrawals in Pectra+ payload"), nil
	}
	if payload.BlobGasUsed == nil || payload.ExcessBlobGas == nil {
		return nil, &engineInvalidParamsError{msg: "missing blob gas fields"}
	}

	maxBlobGas := uint64(vm.PectraMaxBlobGasPerBlock)
	maxBlobs := uint64(vm.PectraMaxBlobsPerBlock)
	gasPerBlob := uint64(vm.PectraBlobGasPerBlob)
	if cfg := e.v1.chainConfig(); cfg != nil {
		maxBlobGas = cfg.BlobMaxGasPerBlock(uint64(payload.Timestamp))
		maxBlobs = cfg.BlobMaxBlobsPerBlock(uint64(payload.Timestamp))
		gasPerBlob = cfg.BlobGasPerBlob(uint64(payload.Timestamp))
	}
	// Validate blob gas and versioned hashes for the active blob schedule.
	if resp := validateBlobGasAndHashes(
		payload.BlobGasUsed,
		payload.ExcessBlobGas,
		expectedBlobVersionedHashes,
		maxBlobGas,
		maxBlobs,
		gasPerBlob,
	); resp != nil {
		setBlobGasValidationLatestValidHash(resp, payload.ParentHash, e.v1.parentHeader(payload.ParentHash))
		return resp, nil
	}
	if err := ValidateBlobTransactions(payload.Transactions, expectedBlobVersionedHashes); err != nil {
		return invalidPayloadResponse(err.Error()), nil
	}
	blk, err := executionPayloadV4ToBlock(payload)
	if err != nil {
		return invalidPayloadResponse(err.Error()), nil
	}
	// Validate execution requests (EIP-7685)
	if err := validateExecutionRequests(executionRequests, payload); err != nil {
		return nil, &engineInvalidParamsError{msg: err.Error()}
	}
	blk = applyExecutionPayloadForkFields(blk, nil, nil, nil, parentBeaconBlockRoot, executionRequests)
	if amsterdam != nil {
		blk = amsterdam.apply(blk)
	}
	requestsHash := executionRequestsHash(executionRequests)
	blockHash := ethCompatibleEngineBlockHash(blk, e.v1.chainConfig(), enginePayloadHashOptions{
		includeWithdrawals: true,
		withdrawals:        payload.Withdrawals,
		includeBlobFields:  true,
		parentBeaconRoot:   parentBeaconBlockRoot,
		requestsHash:       &requestsHash,
	})
	if payload.BlockHash != blockHash {
		return invalidPayloadResponse("blockhash mismatch"), nil
	}
	body := &ExecutionPayloadBodyV1{
		Transactions:      cloneHexutilBytesList(payload.Transactions),
		Withdrawals:       clonePayloadBodyWithdrawals(payload.Withdrawals),
		executionRequests: cloneHexutilBytesList(executionRequests),
	}
	parent := e.v1.parentHeader(payload.ParentHash)
	if latestValidHash, ok := e.v1.rejectedAncestorLatestValidHash(payload.ParentHash); ok {
		return e.v1.invalidPayloadStatus(engineRejectedAncestorReason, blk, blockHash, latestValidHash, body), nil
	}
	if amsterdam != nil && amsterdam.blockAccessListHash == nil {
		body.blockAccessList = amsterdam.blockAccessList
		list, err := bal.Decode(amsterdam.blockAccessList)
		if err != nil {
			// engine_newPayloadV5 rule 3: null for this payload, while a
			// descendant is still answered with the last valid ancestor.
			status := e.v1.invalidPayloadStatus("invalid block access list: "+err.Error(), blk, blockHash, latestValidHashForParent(payload.ParentHash, parent), body)
			status.LatestValidHash = nil
			return status, nil
		}
		for i := 1; i < len(list); i++ {
			if bytes.Compare(list[i-1].Address[:], list[i].Address[:]) >= 0 {
				return e.v1.invalidPayloadStatus("invalid block access list: accounts not in strictly ascending order", blk, blockHash, latestValidHashForParent(payload.ParentHash, parent), body), nil
			}
		}
	}
	if err := validateExecutionPayloadBlobHeader(blockHeader(blk), parent, e.v1.chainConfig()); err != nil {
		return e.v1.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(payload.ParentHash, parent), body), nil
	}
	if err := validateExecutionPayloadTransactionsWithBaseFee(payload.Transactions, e.v1.chainConfig(), uint64(payload.BlockNumber), uint64(payload.Timestamp), blockHeader(blk).BaseFee, uint64(*payload.ExcessBlobGas), uint64(payload.GasLimit)); err != nil {
		return e.v1.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(payload.ParentHash, parent), body), nil
	}
	if err := validateExecutionPayloadBlockRLPSize(blk, payload.Transactions, e.v1.chainConfig(), enginePayloadHashOptions{
		includeWithdrawals: true,
		withdrawals:        payload.Withdrawals,
		includeBlobFields:  true,
		parentBeaconRoot:   parentBeaconBlockRoot,
		requestsHash:       &requestsHash,
	}); err != nil {
		return e.v1.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(payload.ParentHash, parent), body), nil
	}
	if err := validateExecutionPayloadHeader(blockHeader(blk), parent, e.v1.chainConfig()); err != nil {
		return e.v1.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(payload.ParentHash, parent), body), nil
	}
	var (
		overlayState *engineStateOverlay
		receipts     block.Receipts
	)
	if parent != nil && e.v1.stateAdapter == nil {
		overlayState, receipts, err = e.v1.executePayloadOnParentStateAndValidateWithWithdrawals(blk, payload.ParentHash, parentBeaconBlockRoot, executionRequests, payload.Withdrawals)
		if noPayloadVerdict(err) {
			return nil, err
		}
		if err != nil {
			return e.v1.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(payload.ParentHash, parent), body), nil
		}
	}
	if parent == nil {
		if overlay := e.v1.overlay(); overlay != nil {
			overlay.stageBlockWithBody(blk, blockHash, nil, nil, false, body)
		}
		if e.v1.missingAncestorObserver != nil {
			e.v1.missingAncestorObserver(payload.ParentHash)
		}
		return syncingPayloadResponse(), nil
	}
	if e.v1.stateAdapter != nil {
		return e.v1.executeOrValidateWithBody(blk, blockHash, payload.ParentHash, parentBeaconBlockRoot, executionRequests, body)
	}
	headHash := e.v1.currentHeadHash()
	if headHash == (types.Hash{}) || payload.ParentHash != headHash {
		if overlay := e.v1.overlay(); overlay != nil {
			overlay.stageBlockWithBody(blk, blockHash, overlayState, receipts, true, body)
		}
		return acceptedPayloadResponse(), nil
	}
	if overlay := e.v1.overlay(); overlay != nil {
		overlay.stageBlockWithBody(blk, blockHash, overlayState, receipts, true, body)
		overlay.importBlockWithBody(blk, blockHash, receipts, body)
	}
	return validPayloadResponse(blockHash), nil
}

// GetPayloadV4 retrieves a payload with Pectra fields
// engine_getPayloadV4
func (e *EngineAPIv4) GetPayloadV4(ctx context.Context, payloadID PayloadID) (*GetPayloadResponseV4, error) {
	if built := e.v1.builtPayload(payloadID); built != nil && built.v4 != nil {
		if !builtPayloadForkIn(e.v1.chainConfig(), built, engineForkPrague) {
			return nil, &engineUnsupportedForkError{msg: "getPayloadV4 called for a payload outside Prague"}
		}
		return &GetPayloadResponseV4{
			ExecutionPayload:      built.v4,
			BlockValue:            enginePayloadBlockValue(built.blockValue),
			BlobsBundle:           built.blobsBundle,
			ShouldOverrideBuilder: false,
			ExecutionRequests:     executionRequestsList(built.executionRequests),
		}, nil
	}
	return nil, errPayloadNotFound
}

// ForkchoiceUpdatedV4 updates the fork choice and starts Amsterdam builds,
// whose attributes carry the slot number; the payload is fetched with
// getPayloadV6. engine_forkchoiceUpdatedV4
//
// Attributes for an earlier fork are refused with unsupported fork, as the
// spec requires: Prague and Osaka builds start with forkchoiceUpdatedV3.
//
// custodyColumns is the consensus client's custody set, 16 bytes or null. Only
// its length is checked: the blob pool holds whole blobs and samples no cells.
func (e *EngineAPIv4) ForkchoiceUpdatedV4(
	ctx context.Context,
	state *ForkchoiceStateV1,
	attrs *PayloadAttributesV4,
	custodyColumns *hexutil.Bytes,
) (*ForkchoiceUpdatedResponseV3, error) {
	if custodyColumns != nil && len(*custodyColumns) != 16 {
		return nil, &engineInvalidParamsError{msg: "custodyColumns must be 16 bytes"}
	}
	if state == nil {
		return invalidForkchoiceResponse("missing forkchoice state"), nil
	}
	head, headHash, syncResp, err := e.v1.resolveForkchoiceState(state)
	if syncResp != nil || err != nil {
		return syncResp, err
	}
	if attrs == nil {
		return validForkchoiceResponse(headHash, nil), nil
	}
	if attrs.Withdrawals == nil {
		return nil, &engineInvalidPayloadAttributesError{msg: "missing withdrawals"}
	}
	if attrs.ParentBeaconBlockRoot == nil {
		return nil, &engineInvalidPayloadAttributesError{msg: "missing parent beacon block root"}
	}
	if attrs.TargetBlobsPerBlock != nil {
		target := uint64(*attrs.TargetBlobsPerBlock)
		maxTarget := uint64(vm.PectraMaxBlobsPerBlock)
		if cfg := e.v1.chainConfig(); cfg != nil {
			maxTarget = cfg.BlobMaxBlobsPerBlock(uint64(attrs.Timestamp))
		}
		if target > maxTarget {
			return invalidForkchoiceResponse("target blobs exceeds maximum"), nil
		}
	}
	if uint64(attrs.Timestamp) <= head.Time() {
		return nil, &engineInvalidPayloadAttributesError{msg: "payload timestamp must be greater than parent"}
	}
	nextNumber := uint64(0)
	if head != nil && head.Number64() != nil {
		nextNumber = head.Number64().Uint64() + 1
	}
	if cfg := e.v1.chainConfig(); cfg == nil || engineLatestFork(cfg, nextNumber, uint64(attrs.Timestamp)) < engineForkAmsterdam {
		return nil, &engineUnsupportedForkError{msg: "forkchoiceUpdatedV4 called for pre-Amsterdam timestamp, use forkchoiceUpdatedV3"}
	}
	if attrs.SlotNumber == nil {
		return nil, &engineInvalidPayloadAttributesError{msg: "missing slot number"}
	}
	return e.buildAndStorePayloadV4(head, headHash, attrs), nil
}

// buildAndStorePayloadV4 builds a Prague+ payload on head, stores every
// payload representation under its id and returns the forkchoice response.
// An Amsterdam payload also keeps its block access list and slot number.
func (e *EngineAPIv4) buildAndStorePayloadV4(head block.IBlock, headHash types.Hash, attrs *PayloadAttributesV4) *ForkchoiceUpdatedResponseV3 {
	amsterdam := false
	if cfg := e.v1.chainConfig(); cfg != nil {
		amsterdam = cfg.UsesEIP7928AccessList(uint64(attrs.Timestamp))
	}
	if amsterdam && attrs.SlotNumber == nil {
		return invalidForkchoiceResponse("failed to build payload")
	}
	withdrawalsRoot := withdrawalsRoot(attrs.Withdrawals)
	var targetBlobBytes [8]byte
	if attrs.TargetBlobsPerBlock != nil {
		binary.BigEndian.PutUint64(targetBlobBytes[:], uint64(*attrs.TargetBlobsPerBlock))
	}
	extras := [][]byte{withdrawalsRoot[:], attrs.ParentBeaconBlockRoot[:], targetBlobBytes[:]}
	var slotNumber *hexutil.Uint64
	if amsterdam {
		var slotBytes [8]byte
		binary.BigEndian.PutUint64(slotBytes[:], uint64(*attrs.SlotNumber))
		extras = append(extras, slotBytes[:])
		if attrs.TargetGasLimit != nil {
			var targetBytes [8]byte
			binary.BigEndian.PutUint64(targetBytes[:], uint64(*attrs.TargetGasLimit))
			extras = append(extras, targetBytes[:])
		}
		slot := *attrs.SlotNumber
		slotNumber = &slot
	}
	payloadID := makePayloadIDWithExtras(
		headHash,
		uint64(attrs.Timestamp),
		attrs.SuggestedFeeRecipient,
		attrs.PrevRandao,
		extras...,
	)
	if !e.v1.startPayload(payloadID, headHash, func(v1 *EngineAPIV1) *engineBuiltPayload {
		e := &EngineAPIv4{api: e.api, blob: e.blob, v1: v1}
		payload, executionRequests, blockValue, blobsBundle, accessList := e.buildExecutionPayloadV4Stateful(head, headHash, attrs, nil)
		if amsterdam && (payload == nil || accessList == nil) {
			// An Amsterdam payload commits to the access list its execution
			// builds; there is no stateless fallback.
			return nil
		}
		if payload == nil && v1.emptyPayloadAllowed() {
			payload = buildExecutionPayloadV4(head, headHash, attrs, e.v1.chainConfig())
			executionRequests = []hexutil.Bytes{}
			blockValue = new(big.Int)
			blobsBundle = emptyBlobsBundle()
		}
		if payload == nil {
			return nil
		}
		return &engineBuiltPayload{
			blockAccessList:   append(hexutil.Bytes(nil), accessList...),
			slotNumber:        slotNumber,
			blockValue:        blockValue,
			v4:                payload,
			v3:                &ExecutionPayloadV3{ParentHash: payload.ParentHash, FeeRecipient: payload.FeeRecipient, StateRoot: payload.StateRoot, ReceiptsRoot: payload.ReceiptsRoot, LogsBloom: append(hexutil.Bytes(nil), payload.LogsBloom...), PrevRandao: payload.PrevRandao, BlockNumber: payload.BlockNumber, GasLimit: payload.GasLimit, GasUsed: payload.GasUsed, Timestamp: payload.Timestamp, ExtraData: append(hexutil.Bytes(nil), payload.ExtraData...), BaseFeePerGas: payload.BaseFeePerGas, BlockHash: payload.BlockHash, Transactions: cloneHexutilBytesList(payload.Transactions), Withdrawals: cloneWithdrawals(payload.Withdrawals), BlobGasUsed: payload.BlobGasUsed, ExcessBlobGas: payload.ExcessBlobGas},
			v2:                &ExecutionPayloadV2{ExecutionPayloadV1: ExecutionPayloadV1{ParentHash: payload.ParentHash, FeeRecipient: payload.FeeRecipient, StateRoot: payload.StateRoot, ReceiptsRoot: payload.ReceiptsRoot, LogsBloom: append(hexutil.Bytes(nil), payload.LogsBloom...), PrevRandao: payload.PrevRandao, BlockNumber: payload.BlockNumber, GasLimit: payload.GasLimit, GasUsed: payload.GasUsed, Timestamp: payload.Timestamp, ExtraData: append(hexutil.Bytes(nil), payload.ExtraData...), BaseFeePerGas: payload.BaseFeePerGas, BlockHash: payload.BlockHash, Transactions: cloneHexutilBytesList(payload.Transactions)}, Withdrawals: cloneWithdrawals(payload.Withdrawals)},
			v1:                &ExecutionPayloadV1{ParentHash: payload.ParentHash, FeeRecipient: payload.FeeRecipient, StateRoot: payload.StateRoot, ReceiptsRoot: payload.ReceiptsRoot, LogsBloom: append(hexutil.Bytes(nil), payload.LogsBloom...), PrevRandao: payload.PrevRandao, BlockNumber: payload.BlockNumber, GasLimit: payload.GasLimit, GasUsed: payload.GasUsed, Timestamp: payload.Timestamp, ExtraData: append(hexutil.Bytes(nil), payload.ExtraData...), BaseFeePerGas: payload.BaseFeePerGas, BlockHash: payload.BlockHash, Transactions: cloneHexutilBytesList(payload.Transactions)},
			blobsBundle:       blobsBundle,
			executionRequests: cloneHexutilBytesList(executionRequests),
		}
	}) {
		return e.v1.noPayload(headHash)
	}
	return validForkchoiceResponse(headHash, &payloadID)
}

// GetBlobsV1 retrieves blob sidecars by versioned hashes.
// engine_getBlobsV1 (new in Pectra)
//
// Per Engine API spec: returns an array of BlobAndProofV1 entries
// matching the requested versioned hashes. Entries are null if the
// blob is not available locally.
func (e *EngineAPIv4) GetBlobsV1(ctx context.Context, versionedHashes []types.Hash) ([]*BlobAndProofV1, error) {
	if len(versionedHashes) > 128 {
		return nil, &engineTooLargeRequestError{msg: fmt.Sprintf("requested blob count too large: %d", len(versionedHashes))}
	}
	// Osaka replaces the V1 proofs with cell proofs (getBlobsV2), so V1 is
	// served for Cancun and Prague heads only, as in geth.
	if head := blockHeader(e.v1.currentHead()); head != nil && head.Number64() != nil &&
		!engineForkIn(e.v1.chainConfig(), head.Number64().Uint64(), head.Time, engineForkCancun, engineForkPrague) {
		return nil, &engineUnsupportedForkError{msg: "getBlobsV1 is only available at Cancun/Prague"}
	}
	if len(versionedHashes) == 0 {
		return []*BlobAndProofV1{}, nil
	}

	// Search through built payloads' blob bundles for matching hashes.
	overlay := e.v1.overlay()
	results := make([]*BlobAndProofV1, len(versionedHashes))

	if overlay == nil {
		return results, nil // all null entries
	}

	// Build an index of versioned hash → (blob, commitment, proof) from all
	// built payloads. This is a scan over recently built payloads, which is
	// bounded by maxOverlayPayloads.
	type blobEntry struct {
		blob  hexutil.Bytes
		proof hexutil.Bytes
	}
	blobIndex := make(map[types.Hash]*blobEntry)

	overlay.mu.RLock()
	for _, built := range overlay.builtPayloads {
		if built == nil || built.blobsBundle == nil {
			continue
		}
		bundle := built.blobsBundle
		for i := 0; i < len(bundle.Commitments) && i < len(bundle.Blobs) && i < len(bundle.Proofs); i++ {
			// Compute versioned hash from commitment: SHA256(commitment)[1:] with version prefix
			if len(bundle.Commitments[i]) >= 48 {
				vHash := computeVersionedHash(bundle.Commitments[i])
				blobIndex[vHash] = &blobEntry{
					blob:  bundle.Blobs[i],
					proof: bundle.Proofs[i],
				}
			}
		}
	}
	overlay.mu.RUnlock()

	// Match requested hashes
	for i, h := range versionedHashes {
		if entry, ok := blobIndex[h]; ok {
			results[i] = &BlobAndProofV1{
				Blob:  entry.blob,
				Proof: entry.proof,
			}
		}
		// else: results[i] remains nil (blob not available)
	}

	return results, nil
}

// computeVersionedHash computes a versioned hash from a KZG commitment.
// versionedHash = 0x01 || SHA256(commitment)[1:]
func computeVersionedHash(commitment []byte) types.Hash {
	h := sha256.Sum256(commitment)
	h[0] = 0x01 // KZG version byte
	return types.Hash(h)
}

// Standalone eth-el has no BlockChain backend. Resolve the Engine hash
// through its height index and read the canonical body in the same snapshot.
func (a *EngineStateAdapter) storedPayloadBody(ctx context.Context, number uint64, hash *types.Hash) (*ExecutionPayloadBodyV1, error) {
	var body *ExecutionPayloadBodyV1
	err := a.db.View(ctx, func(tx kv.Tx) error {
		if hash != nil {
			height := rawdb.ReadHeaderNumber(tx, *hash)
			if height == nil {
				return nil
			}
			number = *height
		}
		stored, err := rawdb.ReadCanonicalHash(tx, number)
		if err != nil || stored == (types.Hash{}) {
			return err
		}
		blk := rawdb.ReadBlock(tx, stored, number)
		if blk == nil || (hash != nil && *hash != stored && *hash != ethCompatibleBlockHash(blk, a.chainCfg)) {
			return nil
		}
		var withdrawals []*Withdrawal
		raw, err := rawdb.ReadEngineWithdrawalsRLP(tx, stored, number)
		if err != nil {
			return err
		}
		if raw != nil {
			if err := rlp.DecodeBytes(raw, &withdrawals); err != nil {
				return err
			}
		}
		body = payloadBodyFromBlock(blk, withdrawals)
		if a.chainCfg.UsesEIP7928AccessList(blockHeader(blk).Time) {
			body.blockAccessList = append(hexutil.Bytes(nil), rawdb.ReadBlockAccessList(tx, stored)...)
		}
		return nil
	})
	return body, err
}

// GetPayloadBodiesByHashV1 returns execution payload bodies for the given block hashes.
// engine_getPayloadBodiesByHashV1
func (e *EngineAPIv4) GetPayloadBodiesByHashV1(ctx context.Context, hashes []types.Hash) ([]*ExecutionPayloadBodyV1, error) {
	if len(hashes) > 1024 {
		return nil, &engineTooLargeRequestError{msg: fmt.Sprintf("requested hash count too large: %d", len(hashes))}
	}
	results := make([]*ExecutionPayloadBodyV1, len(hashes))

	overlay := e.v1.overlay()
	for i, hash := range hashes {
		if overlay != nil {
			if body := overlay.payloadBodyByHash(hash); body != nil {
				results[i] = body
				continue
			}
		}
		if adapter := e.v1.stateAdapter; adapter != nil {
			body, err := adapter.storedPayloadBody(ctx, 0, &hash)
			if err != nil {
				return nil, err
			}
			if body != nil {
				results[i] = body
				continue
			}
		}
		if e.api == nil || e.api.api == nil || e.api.api.BlockChain() == nil {
			continue
		}
		blk, err := e.api.api.BlockChain().GetBlockByHash(hash)
		if err != nil || blk == nil {
			continue
		}
		results[i] = payloadBodyFromBlock(blk, nil)
	}
	return results, nil
}

// GetPayloadBodiesByRangeV1 returns execution payload bodies for a range of blocks.
// engine_getPayloadBodiesByRangeV1
func (e *EngineAPIv4) GetPayloadBodiesByRangeV1(ctx context.Context, start hexutil.Uint64, count hexutil.Uint64) ([]*ExecutionPayloadBodyV1, error) {
	if start == 0 || count == 0 {
		return nil, &engineInvalidParamsError{msg: fmt.Sprintf("invalid start or count, start: %d count: %d", start, count)}
	}
	if count > 1024 {
		return nil, &engineTooLargeRequestError{msg: fmt.Sprintf("requested count too large: %d", count)}
	}

	results := make([]*ExecutionPayloadBodyV1, 0, count)

	overlay := e.v1.overlay()
	for i := uint64(0); i < uint64(count); i++ {
		num := uint64(start) + i
		var body *ExecutionPayloadBodyV1
		if overlay != nil {
			body = overlay.payloadBodyByNumber(num)
		}
		if adapter := e.v1.stateAdapter; body == nil && adapter != nil {
			var err error
			body, err = adapter.storedPayloadBody(ctx, num, nil)
			if err != nil {
				return nil, err
			}
		}
		if body == nil {
			if e.api == nil || e.api.api == nil || e.api.api.BlockChain() == nil {
				break
			}
			blk, err := e.api.api.BlockChain().GetBlockByNumber(uint256.NewInt(num))
			if err != nil || blk == nil {
				break
			}
			body = payloadBodyFromBlock(blk, nil)
		}
		results = append(results, body)
	}
	return results, nil
}

// ExecutionPayloadBodyV1 is the response type for getPayloadBodies methods.
type ExecutionPayloadBodyV1 struct {
	Transactions      []hexutil.Bytes `json:"transactions"`
	Withdrawals       []*Withdrawal   `json:"withdrawals"`
	executionRequests []hexutil.Bytes
	blockAccessList   hexutil.Bytes
}

// ExecutionPayloadBodyV2 includes the RLP list when retained. Before Amsterdam
// and after pruning the field must be present as JSON null.
type ExecutionPayloadBodyV2 struct {
	*ExecutionPayloadBodyV1
	BlockAccessList *hexutil.Bytes `json:"blockAccessList"`
}

func (e *EngineAPIv4) GetPayloadBodiesByHashV2(ctx context.Context, hashes []types.Hash) ([]*ExecutionPayloadBodyV2, error) {
	return payloadBodiesV2(e.GetPayloadBodiesByHashV1(ctx, hashes))
}

func (e *EngineAPIv4) GetPayloadBodiesByRangeV2(ctx context.Context, start, count hexutil.Uint64) ([]*ExecutionPayloadBodyV2, error) {
	return payloadBodiesV2(e.GetPayloadBodiesByRangeV1(ctx, start, count))
}

func payloadBodiesV2(bodies []*ExecutionPayloadBodyV1, err error) ([]*ExecutionPayloadBodyV2, error) {
	if err != nil {
		return nil, err
	}
	results := make([]*ExecutionPayloadBodyV2, len(bodies))
	for i, body := range bodies {
		if body != nil {
			results[i] = &ExecutionPayloadBodyV2{ExecutionPayloadBodyV1: body}
			if body.blockAccessList != nil {
				results[i].BlockAccessList = &body.blockAccessList
			}
		}
	}
	return results, nil
}

func cloneExecutionPayloadBody(body *ExecutionPayloadBodyV1) *ExecutionPayloadBodyV1 {
	if body == nil {
		return nil
	}
	return &ExecutionPayloadBodyV1{
		Transactions:      cloneHexutilBytesList(body.Transactions),
		Withdrawals:       clonePayloadBodyWithdrawals(body.Withdrawals),
		executionRequests: cloneHexutilBytesList(body.executionRequests),
		blockAccessList:   append(hexutil.Bytes(nil), body.blockAccessList...),
	}
}

// payloadBodyFromBlock extracts the payload body from a block.
func payloadBodyFromBlock(blk block.IBlock, withdrawals []*Withdrawal) *ExecutionPayloadBodyV1 {
	txs := blk.Transactions()
	encodedTxs, _, err := encodeEthereumTransactions(txs)
	if err != nil {
		encodedTxs = nil
	}
	bodyWithdrawals := clonePayloadBodyWithdrawals(withdrawals)
	if bodyWithdrawals == nil {
		if header := blockHeader(blk); header != nil && header.WithdrawalsHash != nil {
			bodyWithdrawals = []*Withdrawal{}
		}
	}
	return &ExecutionPayloadBodyV1{
		Transactions: encodedTxs,
		Withdrawals:  bodyWithdrawals,
	}
}

// buildExecutionPayloadV4Stateful builds a Prague+ payload on parent's state.
// It also returns the encoded block access list of an Amsterdam payload.
func (e *EngineAPIv4) buildExecutionPayloadV4Stateful(parent block.IBlock, parentHash types.Hash, attrs *PayloadAttributesV4, given *givenPayload) (*ExecutionPayloadV4, []hexutil.Bytes, *big.Int, *BlobsBundleV1, []byte) {
	if attrs == nil {
		return nil, nil, nil, nil, nil
	}
	var slotNumber, targetGasLimit *uint64
	if attrs.SlotNumber != nil {
		slot := uint64(*attrs.SlotNumber)
		slotNumber = &slot
	}
	if attrs.TargetGasLimit != nil {
		target := uint64(*attrs.TargetGasLimit)
		targetGasLimit = &target
	}
	result := e.v1.buildExecutionPayloadStatefulWithSlot(parent, parentHash, &PayloadAttributesV1{
		Timestamp:             attrs.Timestamp,
		PrevRandao:            attrs.PrevRandao,
		SuggestedFeeRecipient: attrs.SuggestedFeeRecipient,
	}, attrs.Withdrawals, attrs.ParentBeaconBlockRoot, slotNumber, targetGasLimit, given)
	if result == nil || result.block == nil {
		return nil, nil, nil, nil, nil
	}
	v1 := blockToExecutionPayloadV1(result.block, e.v1.chainConfig())
	header := blockHeader(result.block)
	if v1 == nil || header == nil || header.BlobGasUsed == nil || header.ExcessBlobGas == nil {
		return nil, nil, nil, nil, nil
	}
	payload := &ExecutionPayloadV4{
		ParentHash:            v1.ParentHash,
		FeeRecipient:          v1.FeeRecipient,
		StateRoot:             v1.StateRoot,
		ReceiptsRoot:          v1.ReceiptsRoot,
		LogsBloom:             append(hexutil.Bytes(nil), v1.LogsBloom...),
		PrevRandao:            v1.PrevRandao,
		BlockNumber:           v1.BlockNumber,
		GasLimit:              v1.GasLimit,
		GasUsed:               v1.GasUsed,
		Timestamp:             v1.Timestamp,
		ExtraData:             append(hexutil.Bytes(nil), v1.ExtraData...),
		BaseFeePerGas:         v1.BaseFeePerGas,
		BlockHash:             v1.BlockHash,
		Transactions:          cloneHexutilBytesList(v1.Transactions),
		Withdrawals:           cloneWithdrawals(attrs.Withdrawals),
		BlobGasUsed:           hexutilUint64Ptr(*header.BlobGasUsed),
		ExcessBlobGas:         hexutilUint64Ptr(*header.ExcessBlobGas),
		DepositRequests:       []DepositRequest{},
		WithdrawalRequests:    []WithdrawalRequest{},
		ConsolidationRequests: []ConsolidationRequest{},
	}
	requestsHash := executionRequestsHash(result.executionRequests)
	payload.BlockHash = ethCompatibleEngineBlockHash(result.block, e.v1.chainConfig(), enginePayloadHashOptions{
		includeWithdrawals: true,
		withdrawals:        payload.Withdrawals,
		includeBlobFields:  true,
		parentBeaconRoot:   attrs.ParentBeaconBlockRoot,
		requestsHash:       &requestsHash,
	})
	return payload, cloneHexutilBytesList(result.executionRequests), result.blockValue, result.blobsBundle, result.blockAccessList
}

// =============================================================================
// Pectra-specific Types
// =============================================================================

// BlobAndProofV1 contains blob data with its proof
type BlobAndProofV1 struct {
	Blob  hexutil.Bytes `json:"blob"`  // Blob data
	Proof hexutil.Bytes `json:"proof"` // KZG proof
}

// =============================================================================
// Execution Requests Validation (EIP-7685)
// =============================================================================

// Request type identifiers (EIP-7685)
const (
	DepositRequestType       = 0x00
	WithdrawalRequestType    = 0x01
	ConsolidationRequestType = 0x02
)

// validateExecutionRequests validates the execution requests in a payload
func validateExecutionRequests(requests []hexutil.Bytes, payload *ExecutionPayloadV4) error {
	// Count requests by type
	var depositCount, withdrawalCount, consolidationCount int
	// EIP-7685: request types must appear in ascending order
	lastType := byte(0)
	firstSeen := true

	for _, req := range requests {
		if len(req) == 0 {
			return errInvalidRequestEncoding
		}

		// Enforce ascending request type ordering per EIP-7685
		reqType := req[0]
		if !firstSeen && reqType <= lastType {
			return fmt.Errorf("execution requests not in ascending type order: type %d after %d", reqType, lastType)
		}
		lastType = reqType
		firstSeen = false

		var (
			payloadLen int
			reqSize    int
		)
		switch reqType {
		case DepositRequestType:
			reqSize = vm.DepositRequestSize
			payloadLen = len(payload.DepositRequests)
		case WithdrawalRequestType:
			reqSize = vm.WithdrawalRequestSize
			payloadLen = len(payload.WithdrawalRequests)
		case ConsolidationRequestType:
			reqSize = vm.ConsolidationRequestSize
			payloadLen = len(payload.ConsolidationRequests)
		default:
			if len(req) == 1 {
				return errInvalidRequestEncoding
			}
			// Unknown request types are opaque to the EL request parameter
			// validation layer. They must flow through to later requests-hash or
			// execution validation so the payload is marked INVALID instead of
			// being rejected as an RPC invalid-params error.
			continue
		}

		// When payload-local request arrays are absent, the executionRequests
		// parameter is an opaque byte blob per EIP-7685 and must not be
		// re-parsed into fixed-size records.
		if payloadLen == 0 {
			if len(req) == 1 {
				return errInvalidRequestEncoding
			}
			continue
		}

		if (len(req)-1)%reqSize != 0 {
			return errInvalidRequestEncoding
		}
		count := (len(req) - 1) / reqSize
		switch reqType {
		case DepositRequestType:
			depositCount += count
		case WithdrawalRequestType:
			withdrawalCount += count
		case ConsolidationRequestType:
			consolidationCount += count
		}
		// Current Prague/Osaka fixtures provide the canonical request lists only
		// via the fourth engine_newPayloadV4 parameter. The payload-local request
		// arrays are legacy and may be omitted entirely.
		if payloadLen > 0 && payloadLen != count {
			return errRequestCountMismatch
		}
	}

	// Only enforce count parity when legacy payload-local request arrays are
	// explicitly populated. Current fixtures omit them and rely solely on the
	// flattened executionRequests parameter.
	if len(payload.DepositRequests) > 0 && depositCount != len(payload.DepositRequests) {
		return errRequestCountMismatch
	}
	if len(payload.WithdrawalRequests) > 0 && withdrawalCount != len(payload.WithdrawalRequests) {
		return errRequestCountMismatch
	}
	if len(payload.ConsolidationRequests) > 0 && consolidationCount != len(payload.ConsolidationRequests) {
		return errRequestCountMismatch
	}

	return nil
}

// =============================================================================
// Blob Schedule for Pectra (EIP-7840)
// =============================================================================

// GetBlobScheduleV1 retrieves the current blob schedule
// engine_getBlobScheduleV1 (new in Pectra)
func (e *EngineAPIv4) GetBlobScheduleV1(ctx context.Context) (*BlobScheduleResponse, error) {
	target := uint64(vm.PectraTargetBlobsPerBlock)
	max := uint64(vm.PectraMaxBlobsPerBlock)
	if cfg := e.v1.chainConfig(); cfg != nil {
		head := blockHeader(e.v1.currentHead())
		timestamp := uint64(0)
		if head != nil {
			timestamp = head.Time
		}
		target = cfg.BlobTargetBlobsPerBlock(timestamp)
		max = cfg.BlobMaxBlobsPerBlock(timestamp)
	}
	return &BlobScheduleResponse{
		TargetBlobsPerBlock: target,
		MaxBlobsPerBlock:    max,
		BlobGasPerBlob:      vm.PectraBlobGasPerBlob,
	}, nil
}

// BlobScheduleResponse contains the blob schedule parameters
type BlobScheduleResponse struct {
	TargetBlobsPerBlock uint64 `json:"targetBlobsPerBlock"`
	MaxBlobsPerBlock    uint64 `json:"maxBlobsPerBlock"`
	BlobGasPerBlob      uint64 `json:"blobGasPerBlob"`
}

// =============================================================================
// Client Capabilities (CFI-like mechanism)
// =============================================================================

// ClientCapabilities represents client capabilities for fork management
type ClientCapabilities struct {
	SupportedForks   []string `json:"supportedForks"`   // List of supported forks
	SupportedMethods []string `json:"supportedMethods"` // List of supported Engine API methods
	ProtocolVersion  string   `json:"protocolVersion"`  // Protocol version
	CanCancelFork    bool     `json:"canCancelFork"`    // Whether fork can be cancelled
}

// GetClientCapabilitiesV1 returns the client's capabilities
// engine_getClientCapabilitiesV1
func (e *EngineAPIv4) GetClientCapabilitiesV1(ctx context.Context) (*ClientCapabilities, error) {
	return &ClientCapabilities{
		SupportedForks:   supportedEngineForks(),
		SupportedMethods: clientCapabilityMethods(),
		ProtocolVersion:  "4.0.0",
		CanCancelFork:    true,
	}, nil
}

// =============================================================================
// Fork Candidate Management (CFI mechanism)
// =============================================================================

// ForkCandidate represents a candidate fork for activation
type ForkCandidate struct {
	Name           string     `json:"name"`           // Fork name (e.g., "pectra")
	ActivationTime *big.Int   `json:"activationTime"` // Activation timestamp
	ConfigHash     types.Hash `json:"configHash"`     // Hash of fork configuration
	Status         string     `json:"status"`         // "candidate", "scheduled", "active", "cancelled"
	Cancellable    bool       `json:"cancellable"`    // Whether fork can be cancelled
}

// ForkCandidateStatus represents the status of fork candidates
type ForkCandidateStatus struct {
	Candidates    []ForkCandidate `json:"candidates"`
	ActiveFork    string          `json:"activeFork"`
	NextScheduled *ForkCandidate  `json:"nextScheduled,omitempty"`
}

// GetForkCandidatesV1 returns the current fork candidates
// engine_getForkCandidatesV1
func (e *EngineAPIv4) GetForkCandidatesV1(ctx context.Context) (*ForkCandidateStatus, error) {
	// Return current fork status
	return &ForkCandidateStatus{
		Candidates: []ForkCandidate{
			{
				Name:        "pectra",
				Status:      "candidate",
				Cancellable: true,
			},
		},
		ActiveFork: "cancun",
	}, nil
}

// =============================================================================
// Errors
// =============================================================================

var (
	errUnknownRequestType     = &engineError{"unknown request type"}
	errInvalidRequestEncoding = &engineError{"invalid request encoding"}
	errRequestCountMismatch   = &engineError{"request count mismatch"}
)
