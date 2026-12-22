// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// CP1 section 7, "No history below H". A node installed from a snapshot
// holds no body, receipt, log or state below the pivot. This file reports
// what it does hold (n42_lowestAvailableBlock) and gates every request that
// needs more with the -32010 "block below the snapshot" error.

package api

import (
	"fmt"

	"context"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/rlp"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
)

// CodeBelowSnapshot is the JSON-RPC error code for a request below the
// snapshot.
const CodeBelowSnapshot = -32010

// availKind says what a request needs from the block it names; it decides
// the lowest block that can answer it and what the "earliest" tag means.
type availKind int

const (
	kindHeader availKind = iota // a header: from headersFrom
	kindBlock                   // a body and receipts: from number (P+1)
	kindState                   // account or storage state: from stateFrom (P)
	kindLogs                    // logs: from number (P+1)
)

// BelowSnapshotError is the -32010 error with its structured data.
type BelowSnapshotError struct {
	Requested uint64
	Bounds    rawdb.SnapshotBounds
}

func (e *BelowSnapshotError) Error() string  { return "block below the snapshot" }
func (e *BelowSnapshotError) ErrorCode() int { return CodeBelowSnapshot }
func (e *BelowSnapshotError) ErrorData() interface{} {
	return map[string]string{
		"requested":            hexutil.EncodeUint64(e.Requested),
		"lowestAvailableBlock": hexutil.EncodeUint64(e.Bounds.Number),
		"stateFrom":            hexutil.EncodeUint64(e.Bounds.StateFrom),
		"headersFrom":          hexutil.EncodeUint64(e.Bounds.HeadersFrom),
	}
}

// LowestAvailableResult is the n42_lowestAvailableBlock answer.
type LowestAvailableResult struct {
	Number      hexutil.Uint64 `json:"number"`
	Hash        types.Hash     `json:"hash"`
	StateFrom   hexutil.Uint64 `json:"stateFrom"`
	HeadersFrom hexutil.Uint64 `json:"headersFrom"`
}

// lowestFor is the lowest block a request of the given kind can be served from.
func lowestFor(b rawdb.SnapshotBounds, kind availKind) uint64 {
	switch kind {
	case kindHeader:
		return b.HeadersFrom
	case kindState:
		return b.StateFrom
	default:
		return b.Number
	}
}

// resolveAvailable maps nr for a request of the given kind: the "earliest"
// tag becomes the lowest block that kind can be served from, an explicit
// number below it is a *BelowSnapshotError (block 0 excepted for headers and
// blocks: genesis is stored for real), and every other value, including the
// named tags, passes through. A genesis-synced node (zero bounds) only has
// the tag mapped to block 0.
func resolveAvailable(b rawdb.SnapshotBounds, kind availKind, nr jsonrpc.BlockNumber) (jsonrpc.BlockNumber, error) {
	if !b.IsSnapshot() {
		if nr == jsonrpc.EarliestTagBlockNumber {
			return jsonrpc.EarliestBlockNumber, nil
		}
		return nr, nil
	}
	low := lowestFor(b, kind)
	if nr == jsonrpc.EarliestTagBlockNumber {
		return jsonrpc.BlockNumber(low), nil
	}
	if nr < 0 {
		return nr, nil
	}
	if nr == 0 && (kind == kindHeader || kind == kindBlock) {
		return nr, nil
	}
	if uint64(nr) < low {
		return nr, &BelowSnapshotError{Requested: uint64(nr), Bounds: b}
	}
	return nr, nil
}

// resolveAvailableOrHash applies resolveAvailable to the number form of a
// selector. A hash selector is left alone: an unknown hash answers null.
func resolveAvailableOrHash(b rawdb.SnapshotBounds, kind availKind, sel jsonrpc.BlockNumberOrHash) (jsonrpc.BlockNumberOrHash, error) {
	nr, ok := sel.Number()
	if !ok {
		return sel, nil
	}
	got, err := resolveAvailable(b, kind, nr)
	if err != nil {
		return sel, err
	}
	out := sel
	out.BlockNumber = &got
	return out, nil
}

// snapshotBoundsTx reads the bounds through tx; an unreadable marker counts
// as a genesis-synced node.
func snapshotBoundsTx(tx kv.Getter) rawdb.SnapshotBounds {
	b, _, err := rawdb.ReadSnapshotBounds(tx)
	if err != nil {
		return rawdb.SnapshotBounds{}
	}
	return b
}

// snapshotBounds reads the bounds from the node database.
func (n *API) snapshotBounds() rawdb.SnapshotBounds {
	if n == nil || n.db == nil {
		return rawdb.SnapshotBounds{}
	}
	var b rawdb.SnapshotBounds
	_ = n.db.View(context.Background(), func(tx kv.Tx) error {
		b = snapshotBoundsTx(tx)
		return nil
	})
	return b
}

// gateNumber resolves nr for a request of the given kind (see resolveAvailable).
func (n *API) gateNumber(kind availKind, nr jsonrpc.BlockNumber) (jsonrpc.BlockNumber, error) {
	return resolveAvailable(n.snapshotBounds(), kind, nr)
}

// gateSelector is gateNumber for a number-or-hash selector, reading the
// bounds through tx.
func (n *API) gateSelector(tx kv.Getter, kind availKind, sel jsonrpc.BlockNumberOrHash) (jsonrpc.BlockNumberOrHash, error) {
	return resolveAvailableOrHash(snapshotBoundsTx(tx), kind, sel)
}

// LogsRangeGate maps and checks the first block of an eth_getLogs range
// (the filters package reaches it through an optional interface).
func (n *API) LogsRangeGate(begin int64) (int64, error) {
	got, err := resolveAvailable(n.snapshotBounds(), kindLogs, jsonrpc.BlockNumber(begin))
	return int64(got), err
}

// LowestAvailableBlock implements n42_lowestAvailableBlock. A genesis-synced
// node answers 0, the genesis hash, 0, 0.
func (c *ConsensusAPI) LowestAvailableBlock(ctx context.Context) (*LowestAvailableResult, error) {
	res := &LowestAvailableResult{}
	err := c.api.db.View(ctx, func(tx kv.Tx) error {
		b := snapshotBoundsTx(tx)
		if b.IsSnapshot() {
			res.Number, res.Hash = hexutil.Uint64(b.Number), b.NumberHash
			res.StateFrom, res.HeadersFrom = hexutil.Uint64(b.StateFrom), hexutil.Uint64(b.HeadersFrom)
			return nil
		}
		g, err := rawdb.ReadCanonicalHash(tx, 0)
		res.Hash = g
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// gateSelectorDB is gateSelector for callers that hold no transaction.
func (n *API) gateSelectorDB(kind availKind, sel jsonrpc.BlockNumberOrHash) (jsonrpc.BlockNumberOrHash, error) {
	return resolveAvailableOrHash(n.snapshotBounds(), kind, sel)
}

// GetHeaderByNumber implements eth_getHeaderByNumber. A number below
// headersFrom is the -32010 error; a number in the header-only window
// returns the real header; "earliest" is headersFrom.
func (s *BlockChainAPI) GetHeaderByNumber(ctx context.Context, number jsonrpc.BlockNumber) (map[string]interface{}, error) {
	number, err := s.api.gateNumber(kindHeader, number)
	if err != nil {
		return nil, err
	}
	hdr, err := s.api.HeaderByNumber(ctx, number)
	if err != nil || hdr == nil {
		return nil, err
	}
	return RPCMarshalHeader(hdr, s.api.GetChainConfig()), nil
}

// GetHeaderByHash implements eth_getHeaderByHash; an unknown hash, including
// one below headersFrom, is null.
func (s *BlockChainAPI) GetHeaderByHash(ctx context.Context, hash types.Hash) map[string]interface{} {
	hdr, _ := s.api.BlockChain().GetHeaderByHash(hash)
	if hdr == nil {
		return nil
	}
	return RPCMarshalHeader(hdr, s.api.GetChainConfig())
}

// GetRawHeader implements debug_getRawHeader: the RLP of a header by number
// (gated like eth_getHeaderByNumber) or by hash.
func (debug *DebugAPI) GetRawHeader(ctx context.Context, blockNrOrHash jsonrpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	blockNrOrHash, err := debug.api.gateSelectorDB(kindHeader, blockNrOrHash)
	if err != nil {
		return nil, err
	}
	var hdr block.IHeader
	if nr, ok := blockNrOrHash.Number(); ok {
		h, err := debug.api.HeaderByNumber(ctx, nr)
		if err != nil {
			return nil, err
		}
		if h != nil {
			hdr = h
		}
	} else if hash, ok := blockNrOrHash.Hash(); ok {
		hdr, _ = debug.api.BlockChain().GetHeaderByHash(hash)
	}
	if hdr == nil {
		return nil, fmt.Errorf("header not found")
	}
	return rlp.EncodeToBytes(hdr)
}

// enableSnapshotTags makes the "earliest" tag distinguishable from block 0 on
// a snapshot-installed node. Genesis-synced nodes keep the old meaning.
func (n *API) enableSnapshotTags() {
	if n.snapshotBounds().IsSnapshot() {
		jsonrpc.SetEarliestTagDistinct(true)
	}
}
