// Copyright 2021-2026 The N42 Authors
// This file is part of the N42 library.
//
// Engine API v1/v2 payload types for Paris and Shanghai forks.
// ExecutionPayloadV1 is the Paris wire format with parent/state/receipts
// roots, logs bloom, prevRandao, gas limit/used, timestamp, base fee,
// block hash and RLP-encoded transaction list. ExecutionPayloadV2
// extends it with withdrawals plus optional Cancun blob gas fields.

package api

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/params"

	"github.com/holiman/uint256"
)

// ExecutionPayloadV1 represents a Paris Engine API payload.
type ExecutionPayloadV1 struct {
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
}

// ExecutionPayloadV2 represents a Shanghai Engine API payload.
type ExecutionPayloadV2 struct {
	ExecutionPayloadV1
	Withdrawals   []*Withdrawal   `json:"withdrawals"`
	BlobGasUsed   *hexutil.Uint64 `json:"blobGasUsed,omitempty"`
	ExcessBlobGas *hexutil.Uint64 `json:"excessBlobGas,omitempty"`
}

// PayloadAttributesV1 represents Paris payload attributes.
type PayloadAttributesV1 struct {
	Timestamp             hexutil.Uint64 `json:"timestamp"`
	PrevRandao            types.Hash     `json:"prevRandao"`
	SuggestedFeeRecipient types.Address  `json:"suggestedFeeRecipient"`
}

// PayloadAttributesV2 represents Shanghai payload attributes.
type PayloadAttributesV2 struct {
	PayloadAttributesV1
	Withdrawals           []*Withdrawal `json:"withdrawals"`
	ParentBeaconBlockRoot *types.Hash   `json:"parentBeaconBlockRoot,omitempty"`
}

// GetPayloadResponseV2 is the response for engine_getPayloadV2.
type GetPayloadResponseV2 struct {
	ExecutionPayload *ExecutionPayloadV2 `json:"executionPayload"`
	BlockValue       *hexutil.Big        `json:"blockValue"`
}

// TransitionConfigurationV1 exchanges merge transition parameters.
type TransitionConfigurationV1 struct {
	TerminalTotalDifficulty *hexutil.Big   `json:"terminalTotalDifficulty"`
	TerminalBlockHash       types.Hash     `json:"terminalBlockHash"`
	TerminalBlockNumber     hexutil.Uint64 `json:"terminalBlockNumber"`
}

// EngineAPIV1 provides Paris/Shanghai compatible Engine API methods.
type EngineAPIV1 struct {
	api                     *BlockChainAPI
	stateAdapter            *EngineStateAdapter // optional: when set, NewPayload persists state (ETH EL mode)
	missingAncestorObserver func(types.Hash)
	// maxReorgDepth caps how far a forkchoice update may rewind the head to a
	// canonical ancestor. Zero means unset and is read as maxForkchoiceReorgDepth
	// (N42 chains, and the blob/v4 inner v1 built by struct literal);
	// EnableEthELReorgDepth raises it for ETH EL mode, where the retained history
	// is the real limit (see canonicalAncestor / reorgCanonicalTo).
	maxReorgDepth uint64
	// updateStopped is set only in the copy that builds a payload again; it
	// reports that the build must give way (engine_payload_update.go).
	updateStopped func() bool
}

type canonicalTransactionRemover interface {
	RemoveCanonical([]*transaction.Transaction)
}

// NewEngineAPIV1 creates a new Engine API v1/v2 handler.
func NewEngineAPIV1(api *BlockChainAPI) *EngineAPIV1 {
	return &EngineAPIV1{api: api, maxReorgDepth: maxForkchoiceReorgDepth}
}

// SetStateAdapter enables persistent state execution for ETH EL mode.
func (e *EngineAPIV1) SetStateAdapter(adapter *EngineStateAdapter) {
	e.stateAdapter = adapter
	if adapter != nil {
		adapter.stagedHeader = e.stagedHeader
	}
}

// EnableEthELReorgDepth removes the fixed forkchoice reorg-depth cap. ETH EL
// replays canonical blocks from history, so a forkchoice update may rewind as
// far as the retained history allows (the Hive engine tests reset a reused
// client to genesis between tests). With the cap off the retained history is
// the limit: a rewind below the state-prune horizon is still refused with
// -38006 before any write (see resolveForkchoiceState / reorgCanonicalTo).
// Call it only when wiring the ETH EL engine; N42 chains keep the default.
func (e *EngineAPIV1) EnableEthELReorgDepth() {
	e.maxReorgDepth = maxReorgDepthUnlimited
}

// stagedHeader returns the header of a payload in the overlay, nil if it is not
// there.
func (e *EngineAPIV1) stagedHeader(hash types.Hash) *block.Header {
	return blockHeader(e.overlay().blockByHash(hash))
}

// SetMissingAncestorObserver installs a non-blocking sync trigger for payloads
// whose parent is not yet available locally.
func (e *EngineAPIV1) SetMissingAncestorObserver(observer func(types.Hash)) {
	e.missingAncestorObserver = observer
}

func (e *EngineAPIV1) removeCanonicalTransactions(blk block.IBlock) {
	if e == nil || blk == nil || e.api == nil || e.api.api == nil {
		return
	}
	if pool, ok := e.api.api.txspool.(canonicalTransactionRemover); ok {
		pool.RemoveCanonical(blk.Transactions())
	}
}

// HasBlockHash reports whether the Engine path can resolve a validated or
// persisted block header by hash.
func (e *EngineAPIV1) HasBlockHash(hash types.Hash) bool {
	return e.parentHeader(hash) != nil
}

// ImportSyncedParisBlock feeds a devp2p-retrieved Paris block through the same
// validation and overlay path as engine_newPayloadV1.
func (e *EngineAPIV1) ImportSyncedParisBlock(ctx context.Context, blk *block.Block) (*PayloadStatusV1, error) {
	payload := blockToExecutionPayloadV1(blk, e.chainConfig())
	if payload == nil {
		return nil, errors.New("cannot convert synced block to execution payload")
	}
	return e.NewPayloadV1(ctx, payload)
}

// ImportSyncedBlock validates a devp2p block without converting it through a
// fork-specific Engine payload version. Keeping the original wire header and
// withdrawals preserves Shanghai/Cancun/Prague fields during hash-directed
// missing-ancestor sync.
func (e *EngineAPIV1) ImportSyncedBlock(ctx context.Context, blk *block.Block, withdrawals []*Withdrawal) (*PayloadStatusV1, error) {
	if blk == nil {
		return invalidPayloadResponse("missing synced block"), nil
	}
	header := blockHeader(blk)
	if header == nil {
		return invalidPayloadResponse("missing synced block header"), nil
	}
	blockHash := ethCompatibleBlockHash(blk, e.chainConfig())
	body := payloadBodyFromBlock(blk, withdrawals)
	parent := e.parentHeader(header.ParentHash)
	if err := validateExecutionPayloadHeader(header, parent, e.chainConfig()); err != nil {
		return e.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(header.ParentHash, parent), body), nil
	}
	if err := validateWireBlockForkFields(blk, withdrawals, e.chainConfig()); err != nil {
		return e.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(header.ParentHash, parent), body), nil
	}
	if err := validateUncles(blk, e.parentHeader, e.chainConfig()); err != nil {
		return e.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(header.ParentHash, parent), body), nil
	}
	// EIP-7934: a synced block is held to the same RLP size cap as a payload.
	if err := validateExecutionPayloadBlockRLPSize(blk, body.Transactions, e.chainConfig(), enginePayloadHashOptions{
		includeWithdrawals: header.WithdrawalsHash != nil,
		withdrawals:        withdrawals,
		includeBlobFields:  header.BlobGasUsed != nil,
		parentBeaconRoot:   header.ParentBeaconRoot,
		requestsHash:       header.RequestsHash,
	}); err != nil {
		return e.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(header.ParentHash, parent), body), nil
	}
	return e.executeOrValidateWithBody(
		blk,
		blockHash,
		header.ParentHash,
		header.ParentBeaconRoot,
		nil,
		body,
	)
}

// EngineAPIs returns the authenticated Engine API namespaces exposed by the node.
func EngineAPIs(api *API) []jsonrpc.API {
	blockChainAPI := NewBlockChainAPI(api)
	return []jsonrpc.API{
		{
			Namespace:     "engine",
			Service:       NewEngineAPIV1(blockChainAPI),
			Authenticated: true,
		},
		{
			Namespace:     "engine",
			Service:       NewEngineAPIBlob(blockChainAPI),
			Authenticated: true,
		},
		{
			Namespace:     "engine",
			Service:       NewEngineAPIv4(blockChainAPI),
			Authenticated: true,
		},
	}
}

// supportedEngineMethods is the engine_exchangeCapabilities answer: every
// method this node serves, except engine_exchangeCapabilities itself (the
// spec forbids listing it).
//
// Osaka reuses newPayloadV4 and forkchoiceUpdatedV3 and adds getPayloadV5
// and getBlobsV2 (EIP-7594 cell proofs). Amsterdam adds newPayloadV5,
// forkchoiceUpdatedV4 and getPayloadV6.
func supportedEngineMethods() []string {
	return []string{
		"engine_newPayloadV1",
		"engine_newPayloadV2",
		"engine_newPayloadV3",
		"engine_newPayloadV4",
		"engine_newPayloadV5",
		"engine_getPayloadV1",
		"engine_getPayloadV2",
		"engine_getPayloadV3",
		"engine_getPayloadV4",
		"engine_getPayloadV5",
		"engine_getPayloadV6",
		"engine_forkchoiceUpdatedV1",
		"engine_forkchoiceUpdatedV2",
		"engine_forkchoiceUpdatedV3",
		"engine_forkchoiceUpdatedV4",
		"engine_getPayloadBodiesByHashV1",
		"engine_getPayloadBodiesByRangeV1",
		"engine_getPayloadBodiesByHashV2",
		"engine_getPayloadBodiesByRangeV2",
		"engine_getBlobsBundleV1",
		"engine_getBlobsV1",
		"engine_getBlobsV2",
		"engine_getBlobScheduleV1",
		"engine_getClientCapabilitiesV1",
		"engine_getForkCandidatesV1",
		"engine_exchangeTransitionConfigurationV1",
	}
}

// clientCapabilityMethods is the engine_getClientCapabilitiesV1 method list:
// the exchangeCapabilities set plus engine_exchangeCapabilities.
func clientCapabilityMethods() []string {
	return append(supportedEngineMethods(), "engine_exchangeCapabilities")
}

func supportedEngineForks() []string {
	return []string{
		"paris",
		"shanghai",
		"cancun",
		"prague",
		"pectra",
	}
}

const engineRejectedAncestorReason = "links to previously rejected block"

// maxForkchoiceReorgDepth is how many blocks a forkchoice update may move the
// head back to a canonical ancestor, as geth's maxReorgDepth. It is the default
// for N42 chains; ETH EL raises the per-handler limit to maxReorgDepthUnlimited.
const maxForkchoiceReorgDepth = 32

// maxReorgDepthUnlimited disables the fixed depth cap. ETH EL uses it so the
// retained history is the only limit; a rewind below the state-prune horizon is
// still refused with -38006 before any write.
const maxReorgDepthUnlimited = ^uint64(0)

// NewPayloadV1 processes a Paris execution payload.
func (e *EngineAPIV1) NewPayloadV1(ctx context.Context, payload *ExecutionPayloadV1) (*PayloadStatusV1, error) {
	if payload == nil {
		return invalidPayloadResponse("missing execution payload"), nil
	}
	blk, err := executionPayloadV1ToBlock(payload)
	if err != nil {
		return invalidPayloadResponse(err.Error()), nil
	}
	blockHash := ethCompatibleBlockHash(blk, e.chainConfig())
	if payload.BlockHash != blockHash {
		return invalidPayloadResponse("blockhash mismatch"), nil
	}
	body := &ExecutionPayloadBodyV1{
		Transactions: cloneHexutilBytesList(payload.Transactions),
	}
	if latestValidHash, ok := e.rejectedAncestorLatestValidHash(payload.ParentHash); ok {
		return e.invalidPayloadStatus(engineRejectedAncestorReason, blk, blockHash, latestValidHash, body), nil
	}
	parent := e.parentHeader(payload.ParentHash)
	if err := validateExecutionPayloadHeader(blockHeader(blk), parent, e.chainConfig()); err != nil {
		return e.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(payload.ParentHash, parent), body), nil
	}
	if err := validateExecutionPayloadTransactionsWithBaseFee(payload.Transactions, e.chainConfig(), uint64(payload.BlockNumber), uint64(payload.Timestamp), blockHeader(blk).BaseFee, 0, uint64(payload.GasLimit)); err != nil {
		return e.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(payload.ParentHash, parent), body), nil
	}
	if err := validateExecutionPayloadBlockRLPSize(blk, payload.Transactions, e.chainConfig(), enginePayloadHashOptions{}); err != nil {
		return e.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(payload.ParentHash, parent), body), nil
	}
	return e.executeOrValidateWithBody(blk, blockHash, payload.ParentHash, nil, nil, body)
}

// NewPayloadV2 processes a Shanghai execution payload.
func (e *EngineAPIV1) NewPayloadV2(ctx context.Context, payload *ExecutionPayloadV2) (*PayloadStatusV1, error) {
	if payload == nil {
		return invalidPayloadResponse("missing execution payload"), nil
	}
	if !engineForkIn(e.chainConfig(), uint64(payload.BlockNumber), uint64(payload.Timestamp), engineForkParis, engineForkShanghai) {
		return nil, &engineUnsupportedForkError{msg: "newPayloadV2 called for Cancun+ timestamp, use newPayloadV3"}
	}
	shanghai := isShanghaiActive(e.chainConfig(), uint64(payload.BlockNumber), uint64(payload.Timestamp))
	if shanghai && payload.Withdrawals == nil {
		return nil, &engineInvalidParamsError{msg: "missing withdrawals"}
	}
	if !shanghai && payload.Withdrawals != nil {
		return nil, &engineInvalidParamsError{msg: "withdrawals before Shanghai"}
	}
	if payload.BlobGasUsed != nil || payload.ExcessBlobGas != nil {
		return nil, &engineInvalidParamsError{msg: "blob fields not allowed before Cancun"}
	}
	blk, err := executionPayloadV2ToBlock(payload)
	if err != nil {
		return invalidPayloadResponse(err.Error()), nil
	}
	blockHash := ethCompatibleEngineBlockHash(blk, e.chainConfig(), enginePayloadHashOptions{
		includeWithdrawals: payload.Withdrawals != nil,
		withdrawals:        payload.Withdrawals,
	})
	if payload.BlockHash != blockHash {
		return invalidPayloadResponse("blockhash mismatch"), nil
	}
	body := &ExecutionPayloadBodyV1{
		Transactions: cloneHexutilBytesList(payload.Transactions),
		Withdrawals:  clonePayloadBodyWithdrawals(payload.Withdrawals),
	}
	if latestValidHash, ok := e.rejectedAncestorLatestValidHash(payload.ParentHash); ok {
		return e.invalidPayloadStatus(engineRejectedAncestorReason, blk, blockHash, latestValidHash, body), nil
	}
	parent := e.parentHeader(payload.ParentHash)
	if err := validateExecutionPayloadHeader(blockHeader(blk), parent, e.chainConfig()); err != nil {
		return e.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(payload.ParentHash, parent), body), nil
	}
	if err := validateExecutionPayloadTransactionsWithBaseFee(payload.Transactions, e.chainConfig(), uint64(payload.BlockNumber), uint64(payload.Timestamp), blockHeader(blk).BaseFee, 0, uint64(payload.GasLimit)); err != nil {
		return e.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(payload.ParentHash, parent), body), nil
	}
	if err := validateExecutionPayloadBlockRLPSize(blk, payload.Transactions, e.chainConfig(), enginePayloadHashOptions{
		includeWithdrawals: payload.Withdrawals != nil,
		withdrawals:        payload.Withdrawals,
	}); err != nil {
		return e.invalidPayloadStatus(err.Error(), blk, blockHash, latestValidHashForParent(payload.ParentHash, parent), body), nil
	}
	return e.executeOrValidateWithBody(blk, blockHash, payload.ParentHash, nil, nil, body)
}

// GetPayloadV1 retrieves a Paris payload.
func (e *EngineAPIV1) GetPayloadV1(ctx context.Context, payloadID PayloadID) (*ExecutionPayloadV1, error) {
	if built := e.builtPayload(payloadID); built != nil && built.v1 != nil {
		return built.v1, nil
	}
	return nil, errPayloadNotFound
}

// GetPayloadV2 retrieves a Shanghai payload.
func (e *EngineAPIV1) GetPayloadV2(ctx context.Context, payloadID PayloadID) (*GetPayloadResponseV2, error) {
	if built := e.builtPayload(payloadID); built != nil && built.v2 != nil {
		if built.v3 != nil || !builtPayloadForkIn(e.chainConfig(), built, engineForkParis, engineForkShanghai) {
			return nil, &engineUnsupportedForkError{msg: "getPayloadV2 called for Cancun+ payload, use getPayloadV3"}
		}
		return &GetPayloadResponseV2{
			ExecutionPayload: built.v2,
			BlockValue:       enginePayloadBlockValue(built.blockValue),
		}, nil
	}
	return nil, errPayloadNotFound
}

// ForkchoiceUpdatedV1 updates the forkchoice state for Paris.
func (e *EngineAPIV1) ForkchoiceUpdatedV1(ctx context.Context, state *ForkchoiceStateV1, attrs *PayloadAttributesV1) (*ForkchoiceUpdatedResponseV3, error) {
	if state == nil {
		return invalidForkchoiceResponse("missing forkchoice state"), nil
	}
	head, headHash, syncResp, err := e.resolveForkchoiceState(state)
	if syncResp != nil || err != nil {
		return syncResp, err
	}
	if attrs == nil {
		return validForkchoiceResponse(headHash, nil), nil
	}
	if uint64(attrs.Timestamp) <= head.Time() {
		return nil, &engineInvalidPayloadAttributesError{msg: "payload timestamp must be greater than parent"}
	}
	payloadID := makePayloadID(headHash, uint64(attrs.Timestamp), attrs.SuggestedFeeRecipient, attrs.PrevRandao)
	if !e.startPayload(payloadID, headHash, func(e *EngineAPIV1) *engineBuiltPayload {
		payload, blockValue := e.buildExecutionPayloadV1WithValue(head, headHash, attrs)
		if payload == nil {
			return nil
		}
		return &engineBuiltPayload{
			v1:         payload,
			v2:         &ExecutionPayloadV2{ExecutionPayloadV1: *payload},
			blockValue: blockValue,
		}
	}) {
		return e.noPayload(headHash), nil
	}
	return validForkchoiceResponse(headHash, &payloadID), nil
}

// ForkchoiceUpdatedV2 updates the forkchoice state for Shanghai.
func (e *EngineAPIV1) ForkchoiceUpdatedV2(ctx context.Context, state *ForkchoiceStateV1, attrs *PayloadAttributesV2) (*ForkchoiceUpdatedResponseV3, error) {
	if state == nil {
		return invalidForkchoiceResponse("missing forkchoice state"), nil
	}
	head, headHash, syncResp, err := e.resolveForkchoiceState(state)
	if syncResp != nil || err != nil {
		return syncResp, err
	}
	if attrs == nil {
		return validForkchoiceResponse(headHash, nil), nil
	}
	if attrs.ParentBeaconBlockRoot != nil {
		return nil, &engineInvalidPayloadAttributesError{msg: "parent beacon block root is not valid for forkchoiceUpdatedV2"}
	}
	nextNumber := uint64(0)
	if head != nil && head.Number64() != nil {
		nextNumber = head.Number64().Uint64() + 1
	}
	shanghai := isShanghaiActive(e.chainConfig(), nextNumber, uint64(attrs.Timestamp))
	if cfg := e.chainConfig(); cfg != nil && cfg.IsCancunAt(nextNumber, uint64(attrs.Timestamp)) {
		return nil, &engineUnsupportedForkError{msg: "forkchoiceUpdatedV2 called for Cancun+ timestamp, use forkchoiceUpdatedV3"}
	}
	if shanghai && attrs.Withdrawals == nil {
		return nil, &engineInvalidPayloadAttributesError{msg: "missing withdrawals"}
	}
	if !shanghai && attrs.Withdrawals != nil {
		return nil, &engineInvalidPayloadAttributesError{msg: "withdrawals before Shanghai"}
	}
	if uint64(attrs.Timestamp) <= head.Time() {
		return nil, &engineInvalidPayloadAttributesError{msg: "payload timestamp must be greater than parent"}
	}
	withdrawalsRoot := withdrawalsRoot(attrs.Withdrawals)
	payloadID := makePayloadIDWithExtras(headHash, uint64(attrs.Timestamp), attrs.SuggestedFeeRecipient, attrs.PrevRandao, withdrawalsRoot[:])
	if !e.startPayload(payloadID, headHash, func(e *EngineAPIV1) *engineBuiltPayload {
		payloadV2, blockValue := e.buildExecutionPayloadV2StatefulWithValue(head, headHash, attrs)
		if payloadV2 == nil && e.emptyPayloadAllowed() {
			payloadV2 = buildExecutionPayloadV2(head, headHash, attrs, e.chainConfig())
			blockValue = new(big.Int)
		}
		if payloadV2 == nil {
			return nil
		}
		return &engineBuiltPayload{
			v1:         &payloadV2.ExecutionPayloadV1,
			v2:         payloadV2,
			blockValue: blockValue,
		}
	}) {
		return e.noPayload(headHash), nil
	}
	return validForkchoiceResponse(headHash, &payloadID), nil
}

// ExchangeCapabilities returns the Engine API methods supported by this node.
func (e *EngineAPIV1) ExchangeCapabilities(ctx context.Context, clCapabilities []string) ([]string, error) {
	return supportedEngineMethods(), nil
}

// ExchangeTransitionConfigurationV1 exchanges transition configuration.
func (e *EngineAPIV1) ExchangeTransitionConfigurationV1(ctx context.Context, conf *TransitionConfigurationV1) (*TransitionConfigurationV1, error) {
	local := localTransitionConfiguration(e)
	if local.TerminalTotalDifficulty == nil && conf != nil {
		return conf, nil
	}
	return local, nil
}

func localTransitionConfiguration(e *EngineAPIV1) *TransitionConfigurationV1 {
	resp := &TransitionConfigurationV1{}
	if e == nil || e.api == nil || e.api.api == nil {
		return resp
	}
	cfg := e.api.api.GetChainConfig()
	if cfg == nil || cfg.TerminalTotalDifficulty == nil {
		return resp
	}
	ttd := hexutil.Big(*new(big.Int).Set(cfg.TerminalTotalDifficulty))
	resp.TerminalTotalDifficulty = &ttd
	return resp
}

func (e *EngineAPIV1) overlay() *engineOverlay {
	if e == nil || e.api == nil || e.api.api == nil {
		return nil
	}
	// engineOverlay is always initialized in NewAPI(); no lazy init needed.
	// Returning nil is safe — all overlay methods are nil-receiver safe.
	return e.api.api.engineOverlay
}

func (e *EngineAPIV1) currentHead() block.IBlock {
	if e == nil {
		return nil
	}
	// EthEL mode: read from chaindata via the state adapter. The eth-el
	// node constructs an EngineAPIV1 with nil bc and a non-nil
	// stateAdapter; without this branch ForkchoiceUpdated would always
	// return SYNCING because the BlockChain path returns nil.
	if e.stateAdapter != nil {
		if blk := e.stateAdapter.CurrentHead(); blk != nil {
			return blk
		}
		return nil
	}
	if e.api == nil || e.api.api == nil || e.api.api.BlockChain() == nil {
		return nil
	}
	base := e.api.api.BlockChain().CurrentBlock()
	if overlay := e.overlay(); overlay != nil {
		return overlay.headBlock(base)
	}
	return base
}

func (e *EngineAPIV1) currentHeadHash() types.Hash {
	if e != nil && e.stateAdapter != nil {
		return e.stateAdapter.CurrentHeadHash()
	}
	head := e.currentHead()
	if overlay := e.overlay(); overlay != nil {
		return overlay.hashForBlock(head, e.chainConfig())
	}
	return ethCompatibleBlockHash(head, e.chainConfig())
}

func (e *EngineAPIV1) rejectedAncestorLatestValidHash(hash types.Hash) (*types.Hash, bool) {
	if hash == (types.Hash{}) {
		return nil, false
	}
	overlay := e.overlay()
	if overlay == nil {
		return nil, false
	}
	headHash := e.currentHeadHash()
	for steps, current := 0, hash; current != (types.Hash{}) && steps < maxOverlayBlocks*2; steps++ {
		if latestValidHash, ok := overlay.rejectedLatestValidHash(current); ok {
			return latestValidHash, true
		}
		if current == headHash || overlay.blockValidated(current) || e.canonicalHeader(current) != nil {
			return nil, false
		}
		blk := overlay.blockByHash(current)
		if blk == nil {
			return nil, false
		}
		header := blockHeader(blk)
		if header == nil {
			return nil, false
		}
		current = header.ParentHash
	}
	return nil, false
}

func latestValidHashForParent(parentHash types.Hash, parent *block.Header) *types.Hash {
	if parent == nil {
		return nil
	}
	hash := parentHash
	return &hash
}

func (e *EngineAPIV1) parentHeader(hash types.Hash) *block.Header {
	if head := e.currentHead(); head != nil && e.currentHeadHash() == hash {
		return blockHeader(head)
	}
	if overlay := e.overlay(); overlay != nil {
		if overlay.blockValidated(hash) {
			if blk := overlay.blockByHash(hash); blk != nil {
				return blockHeader(blk)
			}
		}
	}
	// EthEL mode: read from chaindata via the state adapter. Without
	// this the nil-bc path (used by cmd/eth-el) cannot resolve the
	// parent header for NewPayload verification.
	if e != nil && e.stateAdapter != nil {
		return e.stateAdapter.HeaderByHash(hash)
	}
	if e == nil || e.api == nil || e.api.api == nil || e.api.api.BlockChain() == nil {
		return nil
	}
	header, _ := e.api.api.BlockChain().GetHeaderByHash(hash)
	if concrete, ok := header.(*block.Header); ok && ethCompatibleHeaderHash(concrete, e.chainConfig()) == hash {
		return concrete
	}
	return nil
}

func (e *EngineAPIV1) canonicalHeader(hash types.Hash) *block.Header {
	if hash == (types.Hash{}) {
		return nil
	}
	if head := e.canonicalHead(); head != nil && ethCompatibleBlockHash(head, e.chainConfig()) == hash {
		return blockHeader(head)
	}
	if e != nil && e.stateAdapter != nil {
		if hdr := e.stateAdapter.HeaderByHash(hash); hdr != nil {
			return hdr
		}
	}
	if e == nil || e.api == nil || e.api.api == nil || e.api.api.BlockChain() == nil {
		return nil
	}
	header, _ := e.api.api.BlockChain().GetHeaderByHash(hash)
	if concrete, ok := header.(*block.Header); ok && ethCompatibleHeaderHash(concrete, e.chainConfig()) == hash {
		return concrete
	}
	return nil
}

func (e *EngineAPIV1) builtPayload(payloadID PayloadID) *engineBuiltPayload {
	if overlay := e.overlay(); overlay != nil {
		return overlay.builtPayload(payloadID)
	}
	return nil
}

func (e *EngineAPIV1) blockByHash(hash types.Hash) block.IBlock {
	if hash == (types.Hash{}) {
		return nil
	}
	if overlay := e.overlay(); overlay != nil {
		if blk := overlay.blockByHash(hash); blk != nil {
			return blk
		}
	}
	if e == nil || e.api == nil || e.api.api == nil || e.api.api.BlockChain() == nil {
		return nil
	}
	blk, _ := e.api.api.BlockChain().GetBlockByHash(hash)
	if ethCompatibleBlockHash(blk, e.chainConfig()) == hash {
		return blk
	}
	return nil
}

func (e *EngineAPIV1) headerByHash(hash types.Hash) *block.Header {
	if hash == (types.Hash{}) {
		return nil
	}
	if blk := e.blockByHash(hash); blk != nil {
		return blockHeader(blk)
	}
	// EthEL mode: the in-memory overlay only holds recent blocks and
	// BlockChain() is nil, so after a restart (empty overlay) or once a ref
	// falls past maxOverlayBlocks the header must come from chaindata via the
	// state adapter — mirroring parentHeader. Without this, forkchoiceUpdated
	// hard-rejects a valid safe/finalized hash with -38002 instead of
	// accepting it, until the CL happens to re-deliver those payloads.
	if e != nil && e.stateAdapter != nil {
		if hdr := e.stateAdapter.HeaderByHash(hash); hdr != nil {
			return hdr
		}
	}
	if e == nil || e.api == nil || e.api.api == nil || e.api.api.BlockChain() == nil {
		return nil
	}
	header, _ := e.api.api.BlockChain().GetHeaderByHash(hash)
	if concrete, ok := header.(*block.Header); ok && ethCompatibleHeaderHash(concrete, e.chainConfig()) == hash {
		return concrete
	}
	return nil
}

func (e *EngineAPIV1) isAncestorHash(descendantHash, ancestorHash types.Hash) bool {
	if ancestorHash == (types.Hash{}) {
		return true
	}
	for steps, hash := 0, descendantHash; hash != (types.Hash{}) && steps < maxOverlayBlocks*2; steps++ {
		if hash == ancestorHash {
			return true
		}
		header := e.headerByHash(hash)
		if header == nil {
			return false
		}
		hash = header.ParentHash
	}
	return false
}

func (e *EngineAPIV1) validateForkchoiceState(state *ForkchoiceStateV1) error {
	if state.HeadBlockHash == (types.Hash{}) {
		return &engineInvalidForkchoiceStateError{msg: "head block hash is zero"}
	}
	headKnown := e.headerByHash(state.HeadBlockHash) != nil
	allowUnknownHeadRef := func(hash types.Hash) bool {
		return !headKnown && hash == state.HeadBlockHash
	}
	safeKnown := false
	if state.SafeBlockHash != (types.Hash{}) {
		// Existence is a header-level fact; use headerByHash so the eth-el
		// state-adapter fallback resolves refs that are no longer in the
		// overlay (post-restart, or older than maxOverlayBlocks). blockByHash
		// has no such fallback and would spuriously report a valid finalized
		// ref as unknown.
		safeKnown = e.headerByHash(state.SafeBlockHash) != nil
		if !safeKnown && !allowUnknownHeadRef(state.SafeBlockHash) {
			return &engineInvalidForkchoiceStateError{msg: "unknown safe block hash"}
		}
		if headKnown && safeKnown && !e.isAncestorHash(state.HeadBlockHash, state.SafeBlockHash) {
			return &engineInvalidForkchoiceStateError{msg: "safe block hash is not an ancestor of head block hash"}
		}
	}
	finalizedKnown := false
	if state.FinalizedBlockHash != (types.Hash{}) {
		finalizedKnown = e.headerByHash(state.FinalizedBlockHash) != nil
		if !finalizedKnown && !allowUnknownHeadRef(state.FinalizedBlockHash) {
			return &engineInvalidForkchoiceStateError{msg: "unknown finalized block hash"}
		}
		if headKnown && finalizedKnown && !e.isAncestorHash(state.HeadBlockHash, state.FinalizedBlockHash) {
			return &engineInvalidForkchoiceStateError{msg: "finalized block hash is not an ancestor of head block hash"}
		}
		if state.SafeBlockHash != (types.Hash{}) && safeKnown && finalizedKnown && !e.isAncestorHash(state.SafeBlockHash, state.FinalizedBlockHash) {
			return &engineInvalidForkchoiceStateError{msg: "finalized block hash is not an ancestor of safe block hash"}
		}
	}
	return nil
}

func (e *EngineAPIV1) resolveForkchoiceState(state *ForkchoiceStateV1) (block.IBlock, types.Hash, *ForkchoiceUpdatedResponseV3, error) {
	defer e.holdPayloadUpdates()()
	// Serialize the head read and adoption. Concurrent updates for the same
	// staged block must not both execute it against canonical state.
	if e.stateAdapter != nil {
		e.stateAdapter.forkchoiceMu.Lock()
		defer e.stateAdapter.forkchoiceMu.Unlock()
	}
	head := e.currentHead()
	if head == nil {
		return nil, types.Hash{}, syncingForkchoiceResponse(), nil
	}
	if complete, err := e.validateStagedBranch(state.HeadBlockHash); err != nil {
		return nil, types.Hash{}, nil, err
	} else if !complete {
		return nil, types.Hash{}, syncingForkchoiceResponse(), nil
	}
	if err := e.validateForkchoiceState(state); err != nil {
		return nil, types.Hash{}, nil, err
	}
	headHash := e.currentHeadHash()
	// adoptFromChain is set for a canonical ancestor the overlay no longer
	// holds; the overlay adopts it from chaindata once the head moved back.
	adoptFromChain := false
	if state.HeadBlockHash != headHash {
		if latestValidHash, ok := e.rejectedAncestorLatestValidHash(state.HeadBlockHash); ok {
			return nil, types.Hash{}, invalidForkchoiceResponseWithLatestValid(engineRejectedAncestorReason, latestValidHash), nil
		}
		// A canonical block below the head (execution-apis #786, needed once
		// ePBS lets the consensus client move the head back to a parent whose
		// child's payload was withheld): at or below the finalized block the
		// update is skipped and no build starts; above it the head is moved
		// back, unless that is maxForkchoiceReorgDepth blocks or more.
		rewind := false
		if e.stateAdapter != nil {
			depth, finalized, prunedBelow, ok, err := e.stateAdapter.canonicalAncestor(state.HeadBlockHash, e.stagedHeight(state.HeadBlockHash))
			if err != nil {
				return nil, types.Hash{}, nil, err
			}
			// A zero field means "unset": fall back to the default cap so that
			// the blob/v4 handlers, whose inner v1 is built by struct literal
			// (NewEngineAPIBlob / NewEngineAPIv4), keep N42's 32 rather than
			// refusing every reorg. EnableEthELReorgDepth sets a non-zero cap.
			limit := e.maxReorgDepth
			if limit == 0 {
				limit = maxForkchoiceReorgDepth
			}
			switch {
			case ok && finalized:
				return nil, types.Hash{}, validForkchoiceResponse(state.HeadBlockHash, nil), nil
			case ok && prunedBelow:
				// The changesets needed to unwind to this ancestor have been
				// pruned; refuse before any write rather than reconstruct a
				// wrong state from the half-pruned history.
				return nil, types.Hash{}, nil, &engineTooDeepReorgError{msg: fmt.Sprintf("reorg depth %d below the state-prune horizon", depth)}
			case ok && depth >= limit:
				return nil, types.Hash{}, nil, &engineTooDeepReorgError{msg: fmt.Sprintf("reorg depth %d exceeds limit %d", depth, limit)}
			}
			rewind = ok
		}
		if !e.adoptForkchoiceHead(state.HeadBlockHash) {
			if !rewind {
				return nil, types.Hash{}, syncingForkchoiceResponse(), nil
			}
			adoptFromChain = true
		}
		head = e.currentHead()
		headHash = e.currentHeadHash()
	}
	if overlay := e.overlay(); overlay != nil {
		overlay.setForkchoiceHashes(state.SafeBlockHash, state.FinalizedBlockHash)
	}
	if e.stateAdapter != nil {
		if err := e.persistForkchoiceHead(state.HeadBlockHash); err != nil {
			log.Warn("Persist forkchoice head error", "err", err)
			return nil, types.Hash{}, syncingForkchoiceResponse(), nil
		}
		if err := e.stateAdapter.ForkchoiceUpdated(state.HeadBlockHash, state.SafeBlockHash, state.FinalizedBlockHash); err != nil {
			log.Warn("ForkchoiceUpdated error", "err", err)
		} else {
			head = e.currentHead()
			headHash = e.currentHeadHash()
			e.removeCanonicalTransactions(head)
			// The public eth_* methods read the overlay's head.
			if overlay := e.overlay(); adoptFromChain && overlay != nil && head != nil && headHash == state.HeadBlockHash {
				overlay.importBlock(head, headHash, overlay.receiptsByBlockHash(headHash))
			}
		}
	}
	return head, headHash, nil, nil
}

// validateStagedBranch executes the payloads up to head that arrived before
// their parents and are still unvalidated. It returns false while an ancestor
// is missing, and asks for that one again. An invalid payload is recorded as
// rejected; the caller finds it there.
func (e *EngineAPIV1) validateStagedBranch(head types.Hash) (bool, error) {
	overlay := e.overlay()
	var hashes []types.Hash
	for hash := head; !overlay.blockValidated(hash) && e.canonicalHeader(hash) == nil; {
		if _, rejected := overlay.rejectedLatestValidHash(hash); rejected {
			return true, nil
		}
		header := blockHeader(overlay.blockByHash(hash))
		if header == nil {
			if hash == head {
				return true, nil // not staged: an unknown head
			}
			if e.missingAncestorObserver != nil {
				e.missingAncestorObserver(hash)
			}
			return false, nil
		}
		hashes = append(hashes, hash)
		hash = header.ParentHash
	}
	for _, hash := range slices.Backward(hashes) {
		staged := overlay.blockByHash(hash)
		header := blockHeader(staged)
		if header == nil {
			return false, nil // evicted meanwhile
		}
		body := overlay.payloadBodyByHash(hash)
		var requests []hexutil.Bytes
		if body != nil {
			requests = body.executionRequests
		}
		// A copy: execution seals the block.
		blk := blockCopy(header, staged)
		status, err := e.executeOrValidateWithBody(blk, hash, header.ParentHash, header.ParentBeaconRoot, requests, body)
		if err != nil {
			return false, err
		}
		if status.Status != PayloadStatusValid {
			return status.Status == PayloadStatusInvalid, nil
		}
	}
	return true, nil
}

// stagedHeight is the height of a block the overlay holds, nil for any other.
func (e *EngineAPIV1) stagedHeight(hash types.Hash) *uint64 {
	header := blockHeader(e.overlay().blockByHash(hash))
	if header == nil || header.Number == nil {
		return nil
	}
	number := header.Number.Uint64()
	return &number
}

func (e *EngineAPIV1) persistForkchoiceHead(headHash types.Hash) error {
	if e == nil || e.stateAdapter == nil || headHash == (types.Hash{}) {
		return nil
	}
	currentHash := e.stateAdapter.CurrentHeadHash()
	if currentHash == headHash {
		return nil
	}
	overlay := e.overlay()
	if overlay == nil {
		return nil
	}

	type stagedPayload struct {
		hash types.Hash
		blk  *block.Block
		body *ExecutionPayloadBodyV1
	}
	var reversePath []stagedPayload
	ancestorHash := currentHash
	for hash := headHash; hash != currentHash; {
		_, canonical, err := e.stateAdapter.canonicalBlockNumber(hash, e.stagedHeight(hash))
		if err != nil {
			return err
		}
		if canonical {
			ancestorHash = hash
			break
		}
		staged := overlay.blockByHash(hash)
		concrete, ok := staged.(*block.Block)
		if !ok || concrete == nil {
			return fmt.Errorf("staged forkchoice block not found: %s", hash.Hex())
		}
		header := blockHeader(concrete)
		if header == nil {
			return fmt.Errorf("staged forkchoice header not found: %s", hash.Hex())
		}
		reversePath = append(reversePath, stagedPayload{
			hash: hash,
			blk:  concrete,
			body: overlay.payloadBodyByHash(hash),
		})
		hash = header.ParentHash
	}
	if ancestorHash != currentHash {
		if err := e.stateAdapter.reorgCanonicalTo(ancestorHash); err != nil {
			return err
		}
	}

	for i := len(reversePath) - 1; i >= 0; i-- {
		payload := reversePath[i]
		header := blockHeader(payload.blk)
		var parentBeaconRoot *types.Hash
		if header != nil && header.ParentBeaconRoot != nil {
			root := *header.ParentBeaconRoot
			parentBeaconRoot = &root
		}
		var executionRequests []hexutil.Bytes
		if payload.body != nil {
			executionRequests = cloneHexutilBytesList(payload.body.executionRequests)
		}
		result, err := e.stateAdapter.executePayloadDetailed(
			// A copy: execution seals the block, and one that fails later must
			// leave the staged block as it came.
			blockCopy(header, payload.blk),
			parentBeaconRoot,
			executionRequests,
			bodyWithdrawals(payload.body),
			false,
		)
		if err != nil {
			return err
		}
		if result.validationError != nil {
			return result.validationError
		}
		e.removeCanonicalTransactions(payload.blk)
	}
	return nil
}

func (e *EngineAPIV1) adoptForkchoiceHead(hash types.Hash) bool {
	if hash == (types.Hash{}) {
		return false
	}
	overlay := e.overlay()
	if overlay == nil {
		return false
	}
	if !overlay.blockValidated(hash) {
		return false
	}
	if e.canonicalHeader(hash) != nil {
		// The persistent ETH EL adapter writes a validated payload before
		// forkchoiceUpdated. Even though the header is already canonical in
		// chaindata, the shared overlay still has to adopt it so public eth_*
		// RPC methods observe the same latest head as the Engine API.
		if blk := overlay.blockByHash(hash); blk != nil {
			overlay.importBlock(blk, hash, overlay.receiptsByBlockHash(hash))
		}
		return true
	}
	blk := overlay.blockByHash(hash)
	if blk == nil {
		return false
	}
	overlay.importBlock(blk, hash, overlay.receiptsByBlockHash(hash))
	return true
}

func (e *EngineAPIV1) chainConfig() *params.ChainConfig {
	if e == nil || e.api == nil || e.api.api == nil {
		return nil
	}
	return e.api.api.GetChainConfig()
}

func (e *EngineAPIV1) buildExecutionPayloadV1(parent block.IBlock, parentHash types.Hash, attrs *PayloadAttributesV1) *ExecutionPayloadV1 {
	payload, _ := e.buildExecutionPayloadV1WithValue(parent, parentHash, attrs)
	return payload
}

func (e *EngineAPIV1) buildExecutionPayloadV1WithValue(parent block.IBlock, parentHash types.Hash, attrs *PayloadAttributesV1) (*ExecutionPayloadV1, *big.Int) {
	result := e.buildExecutionPayloadStateful(parent, parentHash, attrs, nil, nil)
	if result != nil && result.block != nil {
		if payload := blockToExecutionPayloadV1(result.block, e.chainConfig()); payload != nil {
			return payload, result.blockValue
		}
	}
	if !e.emptyPayloadAllowed() {
		return nil, nil
	}
	return buildExecutionPayloadV1(parent, parentHash, attrs, e.chainConfig()), new(big.Int)
}

func blockHeader(blk block.IBlock) *block.Header {
	if blk == nil {
		return nil
	}
	header, _ := blk.Header().(*block.Header)
	return header
}

func cloneWithdrawals(withdrawals []*Withdrawal) []*Withdrawal {
	if withdrawals == nil {
		return nil
	}
	cloned := make([]*Withdrawal, 0, len(withdrawals))
	for _, withdrawal := range withdrawals {
		if withdrawal == nil {
			continue
		}
		copy := *withdrawal
		cloned = append(cloned, &copy)
	}
	return cloned
}

func (e *EngineAPIV1) buildExecutionPayloadV2Stateful(parent block.IBlock, parentHash types.Hash, attrs *PayloadAttributesV2) *ExecutionPayloadV2 {
	payload, _ := e.buildExecutionPayloadV2StatefulWithValue(parent, parentHash, attrs)
	return payload
}

func (e *EngineAPIV1) buildExecutionPayloadV2StatefulWithValue(parent block.IBlock, parentHash types.Hash, attrs *PayloadAttributesV2) (*ExecutionPayloadV2, *big.Int) {
	if attrs == nil {
		return nil, nil
	}
	result := e.buildExecutionPayloadStateful(parent, parentHash, &attrs.PayloadAttributesV1, attrs.Withdrawals, nil)
	if result == nil || result.block == nil {
		return nil, nil
	}
	v1 := blockToExecutionPayloadV1(result.block, e.chainConfig())
	if v1 == nil {
		return nil, nil
	}
	payload := &ExecutionPayloadV2{
		ExecutionPayloadV1: *v1,
		Withdrawals:        cloneWithdrawals(attrs.Withdrawals),
	}
	payload.BlockHash = ethCompatibleEngineBlockHash(result.block, e.chainConfig(), enginePayloadHashOptions{
		includeWithdrawals: payload.Withdrawals != nil,
		withdrawals:        payload.Withdrawals,
	})
	return payload, result.blockValue
}

func enginePayloadBlockValue(value *big.Int) *hexutil.Big {
	if value == nil {
		value = new(big.Int)
	}
	return (*hexutil.Big)(new(big.Int).Set(value))
}

func isShanghaiActive(cfg *params.ChainConfig, blockNumber, timestamp uint64) bool {
	return cfg != nil && cfg.IsShanghaiAt(blockNumber, timestamp)
}

func validPayloadResponse(hash types.Hash) *PayloadStatusV1 {
	return &PayloadStatusV1{
		Status:          PayloadStatusValid,
		LatestValidHash: &hash,
	}
}

func invalidPayloadResponseForParent(reason string, parentHash types.Hash, parent *block.Header) *PayloadStatusV1 {
	if parent != nil {
		return invalidPayloadResponseWithLatestValid(reason, &parentHash)
	}
	return invalidPayloadResponse(reason)
}

func (e *EngineAPIV1) invalidPayloadStatus(reason string, blk block.IBlock, blockHash types.Hash, latestValidHash *types.Hash, body *ExecutionPayloadBodyV1) *PayloadStatusV1 {
	if overlay := e.overlay(); overlay != nil && blk != nil && blockHash != (types.Hash{}) {
		overlay.stageRejectedBlockWithBody(blk, blockHash, latestValidHash, body)
	}
	return invalidPayloadResponseWithLatestValid(reason, latestValidHash)
}

// executeOrValidate either persists state (ETH EL) or just validates (N42).
func (e *EngineAPIV1) executeOrValidate(blk block.IBlock, blockHash, parentHash types.Hash, parentBeaconRoot *types.Hash, expectedRequests []hexutil.Bytes) (*PayloadStatusV1, error) {
	return e.executeOrValidateWithBody(blk, blockHash, parentHash, parentBeaconRoot, expectedRequests, nil)
}

func (e *EngineAPIV1) executeOrValidateWithBody(blk block.IBlock, blockHash, parentHash types.Hash, parentBeaconRoot *types.Hash, expectedRequests []hexutil.Bytes, body *ExecutionPayloadBodyV1) (*PayloadStatusV1, error) {
	defer e.holdPayloadUpdates()()
	if err := e.stateAdapter.refusePreCancun(blockHeader(blk), e.chainConfig()); err != nil {
		return nil, err
	}
	if latestValidHash, ok := e.rejectedAncestorLatestValidHash(parentHash); ok {
		return e.invalidPayloadStatus(engineRejectedAncestorReason, blk, blockHash, latestValidHash, body), nil
	}
	if e.parentHeader(parentHash) == nil {
		if overlay := e.overlay(); overlay != nil {
			overlay.stageBlockWithBody(blk, blockHash, nil, nil, false, body)
		}
		if e.missingAncestorObserver != nil {
			e.missingAncestorObserver(parentHash)
		}
		return syncingPayloadResponse(), nil
	}

	// ETH EL mode: execute and persist.
	if e.stateAdapter != nil {
		if overlay := e.overlay(); overlay != nil && overlay.blockValidated(blockHash) {
			return validPayloadResponse(blockHash), nil
		}
		concreteBlock, ok := blk.(*block.Block)
		if !ok {
			return invalidPayloadResponse("unexpected block type"), nil
		}
		parentState, err := e.parentStateOverlay(parentHash)
		if err != nil {
			return nil, err
		}
		result, err := e.stateAdapter.validatePayloadDetailed(
			concreteBlock,
			parentHash,
			parentBeaconRoot,
			expectedRequests,
			bodyWithdrawals(body),
			parentState,
		)
		if errors.Is(err, errOverlayBaseMissing) {
			if e.missingAncestorObserver != nil && parentState != nil {
				e.missingAncestorObserver(parentState.parentHash)
			}
			return syncingPayloadResponse(), nil
		}
		if noPayloadVerdict(err) {
			return nil, err
		}
		if result.validationError != nil {
			return e.invalidPayloadStatus(result.validationError.Error(), blk, blockHash, &parentHash, body), nil
		}
		if overlay := e.overlay(); overlay != nil {
			overlay.stageBlockWithBody(blk, blockHash, result.stateOverlay, result.receipts, true, body)
		}
		return validPayloadResponse(blockHash), nil
	}

	// N42 mode: validate only.
	overlayState, receipts, err := e.executePayloadOnParentStateAndValidateWithWithdrawals(blk, parentHash, parentBeaconRoot, expectedRequests, bodyWithdrawals(body))
	if noPayloadVerdict(err) {
		return nil, err
	}
	if err != nil {
		return e.invalidPayloadStatus(err.Error(), blk, blockHash, &parentHash, body), nil
	}
	if overlay := e.overlay(); overlay != nil {
		overlay.stageBlockWithBody(blk, blockHash, overlayState, receipts, true, body)
	}
	return validPayloadResponse(blockHash), nil
}

func cloneExecutionValidationBlock(blk block.IBlock) (block.IBlock, bool) {
	concreteBlock, ok := blk.(*block.Block)
	if !ok || concreteBlock == nil {
		return nil, false
	}
	header := blockHeader(concreteBlock)
	if header == nil {
		return nil, false
	}
	headerCopy := *header
	headerCopy.Extra = append([]byte(nil), header.Extra...)
	if header.Number != nil {
		headerCopy.Number = new(uint256.Int).Set(header.Number)
	}
	if header.Difficulty != nil {
		headerCopy.Difficulty = new(uint256.Int).Set(header.Difficulty)
	}
	if header.BaseFee != nil {
		headerCopy.BaseFee = new(uint256.Int).Set(header.BaseFee)
	}
	if header.WithdrawalsHash != nil {
		withdrawalsHash := *header.WithdrawalsHash
		headerCopy.WithdrawalsHash = &withdrawalsHash
	}
	if header.BlobGasUsed != nil {
		blobGasUsed := *header.BlobGasUsed
		headerCopy.BlobGasUsed = &blobGasUsed
	}
	if header.ExcessBlobGas != nil {
		excessBlobGas := *header.ExcessBlobGas
		headerCopy.ExcessBlobGas = &excessBlobGas
	}
	if header.ParentBeaconRoot != nil {
		parentBeaconRoot := *header.ParentBeaconRoot
		headerCopy.ParentBeaconRoot = &parentBeaconRoot
	}
	if header.RequestsHash != nil {
		requestsHash := *header.RequestsHash
		headerCopy.RequestsHash = &requestsHash
	}
	return blockCopy(&headerCopy, concreteBlock), true
}

// blockCopy returns a block with header and the body of blk.
func blockCopy(header *block.Header, blk block.IBlock) *block.Block {
	c := block.NewBlock(header, append([]*transaction.Transaction(nil), blk.Transactions()...)).(*block.Block)
	if b, ok := blk.(*block.Block); ok {
		c.SetUncles(b.Uncles())
	}
	return c
}

func bodyWithdrawals(body *ExecutionPayloadBodyV1) []*Withdrawal {
	if body == nil {
		return nil
	}
	return body.Withdrawals
}

func validForkchoiceResponse(hash types.Hash, payloadID *PayloadID) *ForkchoiceUpdatedResponseV3 {
	return &ForkchoiceUpdatedResponseV3{
		PayloadStatus: PayloadStatusV1{
			Status:          PayloadStatusValid,
			LatestValidHash: &hash,
		},
		PayloadID: payloadID,
	}
}

func acceptedPayloadResponse() *PayloadStatusV1 {
	return &PayloadStatusV1{
		Status: PayloadStatusAccepted,
	}
}

// syncingPayloadResponse answers a payload whose parent is not known, and
// which therefore cannot be validated yet.
func syncingPayloadResponse() *PayloadStatusV1 {
	return &PayloadStatusV1{
		Status: PayloadStatusSyncing,
	}
}

func syncingForkchoiceResponse() *ForkchoiceUpdatedResponseV3 {
	return &ForkchoiceUpdatedResponseV3{
		PayloadStatus: PayloadStatusV1{
			Status: PayloadStatusSyncing,
		},
	}
}
