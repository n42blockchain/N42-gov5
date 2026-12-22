// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"crypto/sha256"
	"encoding/binary"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// ExecutedResult is what executing a block produced on this node: the
// header fields that, under deferred execution, the NEXT block's header
// carries. Stored by block hash when the block is written; read by the
// import to check the next header and by the builder to stamp it.
// RequestsHash is the block's EIP-7685 requests hash (carried by the next
// header on profile 1, AM25); it is sha256("") for a block without requests.
type ExecutedResult struct {
	Root         types.Hash
	ReceiptHash  types.Hash
	Bloom        block.Bloom
	GasUsed      uint64
	RequestsHash types.Hash
}

// EmptyRequestsHash is EIP-7685's hash of no requests, sha256("").
var EmptyRequestsHash = types.Hash(sha256.Sum256(nil))

const (
	// executedResultLenV1 is a record written before the requests hash was
	// stored; such a block produced no requests (AM24 stamped sha256("")).
	executedResultLenV1 = 32 + 32 + block.BloomByteLength + 8
	executedResultLen   = executedResultLenV1 + 32
)

// WriteExecutedResult stores r under hash.
func WriteExecutedResult(db kv.Putter, hash types.Hash, r ExecutedResult) error {
	return db.Put(modules.ExecutedResult, hash[:], EncodeExecutedResult(r))
}

// EncodeExecutedResult is r's stored encoding (also its E=1 wire form).
func EncodeExecutedResult(r ExecutedResult) []byte {
	v := make([]byte, executedResultLen)
	copy(v[0:32], r.Root[:])
	copy(v[32:64], r.ReceiptHash[:])
	copy(v[64:64+block.BloomByteLength], r.Bloom[:])
	binary.BigEndian.PutUint64(v[64+block.BloomByteLength:executedResultLenV1], r.GasUsed)
	copy(v[executedResultLenV1:], r.RequestsHash[:])
	return v
}

// DecodeExecutedResult reverses EncodeExecutedResult; ok is false for a
// value of the wrong length. A record without a requests hash (the older
// length) reads as a block without requests.
func DecodeExecutedResult(v []byte) (r ExecutedResult, ok bool) {
	if len(v) != executedResultLen && len(v) != executedResultLenV1 {
		return r, false
	}
	copy(r.Root[:], v[0:32])
	copy(r.ReceiptHash[:], v[32:64])
	copy(r.Bloom[:], v[64:64+block.BloomByteLength])
	r.GasUsed = binary.BigEndian.Uint64(v[64+block.BloomByteLength : executedResultLenV1])
	r.RequestsHash = EmptyRequestsHash
	if len(v) == executedResultLen {
		copy(r.RequestsHash[:], v[executedResultLenV1:])
	}
	return r, true
}

// ReadExecutedResult returns the stored result of hash, if this node
// executed it.
func ReadExecutedResult(db kv.Getter, hash types.Hash) (ExecutedResult, bool, error) {
	v, err := db.GetOne(modules.ExecutedResult, hash[:])
	if err != nil {
		return ExecutedResult{}, false, err
	}
	r, ok := DecodeExecutedResult(v)
	return r, ok, nil
}
