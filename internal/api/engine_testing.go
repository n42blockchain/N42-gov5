// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The testing_* methods of the Ethereum execution API: build a block of given
// transactions, and make it the head. For test networks only.

package api

import (
	"context"
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
)

// BuildTestingPayload builds an Amsterdam payload on parentHash. It holds every
// transaction of txs in that order, or the pool's when txs is nil.
func BuildTestingPayload(engine *EngineAPIv4, parentHash types.Hash, attrs *PayloadAttributesV4, txs *[]hexutil.Bytes, extraData []byte) (*GetPayloadResponseV6, error) {
	cfg := engine.v1.chainConfig()
	switch {
	case attrs == nil || attrs.ParentBeaconBlockRoot == nil || attrs.SlotNumber == nil || attrs.Withdrawals == nil:
		return nil, &engineInvalidParamsError{msg: "incomplete payload attributes"}
	case cfg == nil || !cfg.UsesEIP7928AccessList(uint64(attrs.Timestamp)):
		return nil, &engineUnsupportedForkError{msg: "the testing methods build Amsterdam payloads"}
	case len(extraData) > maxTestingExtraData:
		return nil, &engineInvalidParamsError{msg: fmt.Sprintf("extraData of %d bytes, at most %d", len(extraData), maxTestingExtraData)}
	}
	parent := engine.v1.blockByHash(parentHash)
	if parentHash == engine.v1.currentHeadHash() {
		parent = engine.v1.currentHead()
	}
	if parent == nil {
		return nil, errors.New("unknown parent block")
	}
	if uint64(attrs.Timestamp) <= parent.Time() {
		return nil, &engineInvalidPayloadAttributesError{msg: "timestamp is not after the parent's"}
	}
	given := &givenPayload{extra: extraData}
	if txs != nil {
		given.txs = make([]*transaction.Transaction, len(*txs))
		for i, raw := range *txs {
			var err error
			if given.txs[i], err = transaction.DecodeEthereumTransaction(raw); err != nil {
				return nil, &engineInvalidParamsError{msg: fmt.Sprintf("transaction %d: %v", i, err)}
			}
		}
	}
	payload, requests, value, blobs, accessList := engine.buildExecutionPayloadV4Stateful(parent, parentHash, attrs, given)
	if payload == nil {
		if given.err == nil {
			given.err = errors.New("the payload could not be built")
		}
		return nil, given.err
	}
	return payloadResponseV6(&engineBuiltPayload{
		v4: payload, executionRequests: requests, blockValue: value, blobsBundle: blobs,
		blockAccessList: accessList, slotNumber: attrs.SlotNumber,
	})
}

// maxTestingExtraData is Ethereum's limit on a header's extra data.
const maxTestingExtraData = 32

// CommitTestingPayload builds a payload on the head and makes it the head, by the
// way a consensus client would.
func CommitTestingPayload(ctx context.Context, engine *EngineAPIv4, attrs *PayloadAttributesV4, txs *[]hexutil.Bytes, extraData []byte) (types.Hash, error) {
	built, err := BuildTestingPayload(engine, engine.v1.currentHeadHash(), attrs, txs, extraData)
	if err != nil {
		return types.Hash{}, err
	}
	payload := built.ExecutionPayload
	blobHashes := []types.Hash{}
	for i, raw := range payload.Transactions {
		tx, err := transaction.DecodeEthereumTransaction(raw)
		if err != nil {
			return types.Hash{}, fmt.Errorf("transaction %d: %w", i, err)
		}
		blobHashes = append(blobHashes, tx.BlobHashes()...)
	}
	status, err := engine.NewPayloadV5(ctx, payload, blobHashes, attrs.ParentBeaconBlockRoot, built.ExecutionRequests)
	if err != nil {
		return types.Hash{}, err
	}
	if status.Status != PayloadStatusValid {
		return types.Hash{}, fmt.Errorf("the built block is %s", status.Status)
	}
	res, err := engine.ForkchoiceUpdatedV4(ctx, &ForkchoiceStateV1{HeadBlockHash: payload.BlockHash}, nil, nil)
	if err != nil {
		return types.Hash{}, err
	}
	if res.PayloadStatus.Status != PayloadStatusValid {
		return types.Hash{}, fmt.Errorf("the built block as head is %s", res.PayloadStatus.Status)
	}
	return payload.BlockHash, nil
}
