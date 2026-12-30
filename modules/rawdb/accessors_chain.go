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
//
// Canonical chain and header accessors over MDBX buckets.
// ReadCanonicalHash/WriteCanonicalHash maintain the blockNum->hash
// mapping in modules.HeaderCanonical; TruncateCanonicalHash rewinds
// it past a pivot for reorgs. Paired with helpers for total difficulty,
// headers, bodies, and sender lists used by the execution pipeline.

package rawdb

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/holiman/uint256"
	"google.golang.org/protobuf/proto"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	common2 "github.com/n42blockchain/N42/lib/common"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/proto/types_pb"
)

// ReadCanonicalHash retrieves the hash assigned to a canonical block number.
func ReadCanonicalHash(db kv.Getter, number uint64) (types.Hash, error) {
	data, err := db.GetOne(modules.HeaderCanonical, modules.EncodeBlockNumber(number))
	if err != nil {
		return types.Hash{}, fmt.Errorf("failed ReadCanonicalHash: %w, number=%d", err, number)
	}
	if len(data) == 0 {
		return types.Hash{}, nil
	}
	return types.BytesToHash(data), nil
}

// WriteCanonicalHash stores the hash assigned to a canonical block number.
func WriteCanonicalHash(db kv.Putter, hash types.Hash, number uint64) error {
	if err := db.Put(modules.HeaderCanonical, modules.EncodeBlockNumber(number), hash.Bytes()); err != nil {
		return fmt.Errorf("failed to store number to hash mapping: %w", err)
	}
	return nil
}

// TruncateCanonicalHash removes all the number to hash canonical mapping from block number N
func TruncateCanonicalHash(tx kv.RwTx, blockFrom uint64, deleteHeaders bool) error {
	if err := tx.ForEach(modules.HeaderCanonical, modules.EncodeBlockNumber(blockFrom), func(k, v []byte) error {
		if deleteHeaders {
			deleteHeader(tx, types.BytesToHash(v), blockFrom)
		}
		return tx.Delete(modules.HeaderCanonical, k)
	}); err != nil {
		return fmt.Errorf("TruncateCanonicalHash: %w", err)
	}
	return nil
}

// IsCanonicalHash determines whether a header with the given hash is on the canonical chain.
func IsCanonicalHash(db kv.Getter, hash types.Hash) (bool, error) {
	number := ReadHeaderNumber(db, hash)
	if number == nil {
		return false, nil
	}
	canonicalHash, err := ReadCanonicalHash(db, *number)
	if err != nil {
		return false, err
	}
	return canonicalHash != (types.Hash{}) && canonicalHash == hash, nil
}

// ReadHeaderNumber returns the header number assigned to a hash.
func ReadHeaderNumber(db kv.Getter, hash types.Hash) *uint64 {
	data, err := db.GetOne(modules.HeaderNumber, hash.Bytes())
	if err != nil {
		log.Error("ReadHeaderNumber failed", "err", err)
	}
	if len(data) == 0 {
		return nil
	}
	if len(data) != 8 {
		log.Error("ReadHeaderNumber got wrong data len", "len", len(data))
		return nil
	}
	number := binary.BigEndian.Uint64(data)
	return &number
}

// WriteHeaderNumber stores the hash->number mapping.
func WriteHeaderNumber(db kv.Putter, hash types.Hash, number uint64) error {
	return db.Put(modules.HeaderNumber, hash[:], modules.EncodeBlockNumber(number))
}

// DeleteHeaderNumber removes hash->number mapping.
func DeleteHeaderNumber(db kv.Deleter, hash types.Hash) {
	if err := db.Delete(modules.HeaderNumber, hash[:]); err != nil {
		log.Crit("Failed to delete hash mapping", "err", err)
	}
}

// ReadHeaderRAW retrieves a block header in its raw database encoding.
// Sealed ranges fall back to the era store (canonical hashes only).
func ReadHeaderRAW(db kv.Getter, hash types.Hash, number uint64) []byte {
	data, err := db.GetOne(modules.Headers, modules.HeaderKey(number, hash))
	if err != nil {
		log.Error("ReadHeaderRAW failed", "err", err)
	}
	if len(data) == 0 {
		return ancientHeaderRAW(hash, number)
	}
	return data
}

// HasHeader verifies the existence of a block header corresponding to the hash.
// Sealed canonical blocks answer true via the era store.
func HasHeader(db kv.Has, hash types.Hash, number uint64) bool {
	has, err := db.Has(modules.Headers, modules.HeaderKey(number, hash))
	if has && err == nil {
		return true
	}
	return ancientHasHeader(hash, number)
}

// ReadHeader retrieves the block header corresponding to the hash.
func ReadHeader(db kv.Getter, hash types.Hash, number uint64) *block.Header {
	data := ReadHeaderRAW(db, hash, number)
	if len(data) == 0 {
		return nil
	}

	header := new(block.Header)
	if err := header.Unmarshal(data); err != nil {
		log.Error("Invalid block header", "hash", hash, "err", err)
		return nil
	}
	return header
}

func ReadHeadersByNumber(db kv.Tx, number uint64) ([]*block.Header, error) {
	var res []*block.Header
	c, err := db.Cursor(modules.Headers)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	prefix := modules.EncodeBlockNumber(number)
	for k, v, err := c.Seek(prefix); k != nil; k, v, err = c.Next() {
		if err != nil {
			return nil, err
		}
		if !bytes.HasPrefix(k, prefix) {
			break
		}

		header := new(block.Header)
		if err := header.Unmarshal(v); err != nil {
			return nil, fmt.Errorf("invalid block header: hash=%x, err=%w", k[8:], err)
		}
		res = append(res, header)
	}
	return res, nil
}

// CompactHeaderWrites switches WriteHeader (and the pooled block-write path) to
// the compact storage codec (block.MarshalCompact) instead of proto — ~4x
// smaller, dominated savings on empty blocks (no 256B zero Bloom, no constant
// hashes). Read paths accept BOTH formats (Header.Unmarshal dispatches on the
// 0xFF marker), so mixed tables are fine; this only affects new writes.
// DEFAULT ON: all new writes (node and replay) use the compact codec; proto
// remains a read format forever (legacy chains, mixed tables). Note that a
// database touched by compact writes requires a binary with the dispatching
// readers — older binaries cannot read compact records.
var CompactHeaderWrites = true

func marshalHeaderForStorage(header *block.Header) ([]byte, error) {
	if CompactHeaderWrites {
		return header.MarshalCompact(), nil
	}
	return header.Marshal()
}

// WriteHeader stores a block header into the database and also stores the hash-
// to-number mapping.
func WriteHeader(db kv.Putter, header *block.Header) {
	number, err := requireHeaderNumber(header, "header number unavailable")
	if err != nil {
		log.Crit("Failed to store header", "err", err)
	}
	var (
		hash      = header.Hash()
		numberU64 = number.Uint64()
	)

	if err := WriteHeaderNumber(db, hash, numberU64); err != nil {
		log.Crit("Failed to store hash to number mapping", "err", err)
	}

	// Write the encoded header
	data, err := marshalHeaderForStorage(header)
	if err != nil {
		log.Crit("failed to Marshal header", "err", err)
	}
	if err := db.Put(modules.Headers, modules.HeaderKey(numberU64, hash), data); err != nil {
		log.Crit("Failed to store header", "err", err)
	}
}

// deleteHeader - dangerous, use DeleteAncientBlocks/TruncateBlocks methods
func deleteHeader(db kv.Deleter, hash types.Hash, number uint64) {
	if err := db.Delete(modules.Headers, modules.HeaderKey(number, hash)); err != nil {
		log.Crit("Failed to delete header", "err", err)
	}
	if err := db.Delete(modules.HeaderNumber, hash.Bytes()); err != nil {
		log.Crit("Failed to delete hash to number mapping", "err", err)
	}
}

// CompactBodyWrites switches the serialized bodies the freezer stores to the
// compact storage codec, the companion of the header, transaction, receipt and
// log codecs. The proto form rebuilt every transaction as a generated message
// on the way out; the compact one reuses the transaction encoding the
// BlockTransaction table is already written in. Read paths accept both formats
// — DecodeBodyRAW dispatches on the 0xFF marker — so existing freezer segments
// stay readable and mixed segments are fine.
var CompactBodyWrites = true

// ReadBodyRAW retrieves the block body (transactions and uncles) in encoding.
// Returns nil only when the body does not exist; panics on encoding errors
// to prevent silent data corruption (e.g. during freezer operations).
func ReadBodyRAW(db kv.Tx, hash types.Hash, number uint64) []byte {
	body := ReadCanonicalBodyWithTransactions(db, hash, number)
	if body == nil {
		return nil
	}
	return encodeBodyRAW(body, hash, number)
}

func encodeBodyRAW(body *block.Body, hash types.Hash, number uint64) []byte {
	if CompactBodyWrites {
		bodyRaw, err := body.MarshalCompact()
		if err != nil {
			log.Crit("ReadBodyRAW: failed to marshal block body", "number", number, "hash", hash, "err", err)
		}
		return bodyRaw
	}

	pbBody := body.ToProtoMessage()
	bodyRaw, err := proto.Marshal(pbBody)
	if err != nil {
		log.Crit("ReadBodyRAW: failed to marshal block body", "number", number, "hash", hash, "err", err)
	}
	return bodyRaw
}

// DecodeBodyRAW decodes bytes produced by ReadBodyRAW, in either format.
// Consumers of freezer body segments must go through it rather than assuming
// one encoding, since a freezer can hold segments written before and after the
// switch.
func DecodeBodyRAW(data []byte) (*block.Body, error) {
	body := new(block.Body)
	if block.IsCompactBody(data) {
		if err := body.UnmarshalCompact(data); err != nil {
			return nil, err
		}
		return body, nil
	}
	pbBody := new(types_pb.Body)
	if err := proto.Unmarshal(data, pbBody); err != nil {
		return nil, err
	}
	if err := body.FromProtoMessage(pbBody); err != nil {
		return nil, err
	}
	return body, nil
}

func ReadStorageBodyRAW(db kv.Getter, hash types.Hash, number uint64) []byte {
	bodyRaw, err := db.GetOne(modules.BlockBody, modules.BlockBodyKey(number, hash))
	if err != nil {
		log.Error("ReadStorageBodyRAW failed", "number", number, "hash", hash, "err", err)
	}
	return bodyRaw
}

func ReadStorageBody(db kv.Getter, hash types.Hash, number uint64) (block.BodyForStorage, error) {
	bodyRaw, err := db.GetOne(modules.BlockBody, modules.BlockBodyKey(number, hash))
	if err != nil {
		return block.BodyForStorage{}, fmt.Errorf("ReadStorageBody: %w", err)
	}
	if len(bodyRaw) != 8+4 {
		return block.BodyForStorage{}, fmt.Errorf("invalid body raw length: expected 12, got %d", len(bodyRaw))
	}
	return block.BodyForStorage{
		BaseTxId: binary.BigEndian.Uint64(bodyRaw[:8]),
		TxAmount: binary.BigEndian.Uint32(bodyRaw[8:]),
	}, nil
}

func CanonicalTxnByID(db kv.Getter, id uint64) (*transaction.Transaction, error) {
	txIdKey := make([]byte, 8)
	binary.BigEndian.PutUint64(txIdKey, id)
	v, err := db.GetOne(modules.BlockTx, txIdKey)
	if err != nil {
		return nil, err
	}
	return decodeStoredTransaction(v)
}

func CanonicalTransactions(db kv.Getter, baseTxId uint64, amount uint32) ([]*transaction.Transaction, error) {
	if amount == 0 {
		return []*transaction.Transaction{}, nil
	}
	txIdKey := make([]byte, 8)
	txs := make([]*transaction.Transaction, amount)
	binary.BigEndian.PutUint64(txIdKey, baseTxId)
	i := uint32(0)

	if err := db.ForAmount(modules.BlockTx, txIdKey, amount, func(k, v []byte) error {
		var decodeErr error
		tx, decodeErr := decodeStoredTransaction(v)
		if decodeErr != nil {
			return decodeErr
		}
		txs[i] = tx
		i++
		return nil
	}); err != nil {
		return nil, err
	}
	txs = txs[:i] // user may request big "amount", but db can return small "amount". Return as much as we found.
	return txs, nil
}

func decodeStoredTransaction(raw []byte) (*transaction.Transaction, error) {
	tx := new(transaction.Transaction)
	if err := tx.Unmarshal(raw); err == nil {
		return tx, nil
	}
	return transaction.DecodeEthereumTransaction(raw)
}

// CompactTxWrites switches WriteTransactions to the compact storage codec for
// supported tx types (unsupported types fall back to proto per record). Read
// paths accept both formats (Transaction.Unmarshal dispatches on the 0xFF
// marker), so mixed tables are fine. Set by replay-v2's --compact-headers.
var CompactTxWrites = true

// encodeTxForStorage is the per-transaction encoding WriteTransactions stores:
// the compact codec when enabled and the type supports it, else the Ethereum
// RLP, else the proto form. Every path returns a fresh slice.
//
// Ethereum typed transactions that do not yet have a compact storage codec
// (for example EIP-7702 SetCode) must retain their complete wire payload. The
// native protobuf fallback cannot represent an authorization list, so it
// silently loses fields and cannot be read back as the original transaction.
func encodeTxForStorage(tx *transaction.Transaction) ([]byte, error) {
	if CompactTxWrites {
		if data := tx.MarshalCompactStorage(); data != nil { // nil for unsupported types
			return data, nil
		}
	}
	data, err := transaction.EncodeEthereumTransaction(tx)
	if err != nil {
		return tx.Marshal()
	}
	return data, nil
}

// parallelTxEncodeMin is the block size from which WriteTransactions encodes
// across the cores before the single-writer append loop. Round 35zy: the
// "block" phase of a follower's write was 118 ms of a 213 ms write for a
// 163k-transaction block -- an encode and an append per transaction on one
// core, and only the append needs the write transaction.
const parallelTxEncodeMin = 4096

func encodeTxsParallel(txs []*transaction.Transaction) ([][]byte, error) {
	encs := make([][]byte, len(txs))
	workers := runtime.GOMAXPROCS(0)
	if workers > 16 {
		workers = 16
	}
	if workers < 1 {
		workers = 1
	}
	chunk := (len(txs) + workers - 1) / workers
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		start, end := w*chunk, (w+1)*chunk
		if end > len(txs) {
			end = len(txs)
		}
		if start >= end {
			break
		}
		wg.Add(1)
		go func(w, start, end int) {
			defer wg.Done()
			for i := start; i < end; i++ {
				data, err := encodeTxForStorage(txs[i])
				if err != nil {
					errs[w] = err
					return
				}
				encs[i] = data
			}
		}(w, start, end)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return encs, nil
}

func WriteTransactions(db kv.RwTx, txs []*transaction.Transaction, baseTxId uint64) error {
	var encs [][]byte
	if len(txs) >= parallelTxEncodeMin {
		var err error
		if encs, err = encodeTxsParallel(txs); err != nil {
			return err
		}
	}
	txIdKey := make([]byte, 8)
	for i, tx := range txs {
		binary.BigEndian.PutUint64(txIdKey, baseTxId+uint64(i))
		var data []byte
		if encs != nil {
			data = encs[i]
		} else {
			var err error
			if data, err = encodeTxForStorage(tx); err != nil {
				return err
			}
		}
		// If next Append returns KeyExists error - it means you need to open
		// transaction in App code before calling this func. Batch is also fine.
		if err := db.Append(modules.BlockTx, txIdKey, data); err != nil {
			return err
		}
	}
	return nil
}

func WriteRawTransactions(tx kv.RwTx, txs [][]byte, baseTxId uint64) error {
	txIdKey := make([]byte, 8)
	for i, txn := range txs {
		txId := baseTxId + uint64(i)
		binary.BigEndian.PutUint64(txIdKey, txId)
		// If next Append returns KeyExists error - it means you need to open transaction
		// in App code before calling this func. Batch is also fine.
		if err := tx.Append(modules.BlockTx, txIdKey, txn); err != nil {
			return fmt.Errorf("txId=%d, baseTxId=%d, %w", txId, baseTxId, err)
		}
	}
	return nil
}

// WriteBodyForStorage stores an encoded block body into the database.
func WriteBodyForStorage(db kv.Putter, hash types.Hash, number uint64, body *block.BodyForStorage) error {
	v := modules.BodyStorageValue(body.BaseTxId, body.TxAmount)
	return db.Put(modules.BlockBody, modules.BlockBodyKey(number, hash), v)
}

// ReadBodyByNumber - returns canonical block body
func ReadBodyByNumber(db kv.Tx, number uint64) (*block.Body, uint64, uint32, error) {
	hash, err := ReadCanonicalHash(db, number)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("failed ReadCanonicalHash: %w", err)
	}
	if hash == (types.Hash{}) {
		return nil, 0, 0, nil
	}
	body, baseTxId, txAmount := ReadBody(db, hash, number)
	return body, baseTxId, txAmount, nil
}

func ReadBodyWithTransactions(db kv.Getter, hash types.Hash, number uint64) (*block.Body, error) {
	canonicalHash, err := ReadCanonicalHash(db, number)
	if err != nil {
		return nil, fmt.Errorf("read canonical hash failed: %d, %w", number, err)
	}
	if canonicalHash == hash {
		return ReadCanonicalBodyWithTransactions(db, hash, number), nil
	}
	return nil, fmt.Errorf("mismatch hash: %v", hash)
}

func ReadCanonicalBodyWithTransactions(db kv.Getter, hash types.Hash, number uint64) *block.Body {
	body, baseTxId, txAmount := ReadBody(db, hash, number)
	if body == nil {
		// Sealed range: the era record carries the real transactions
		// inline, so the whole assembly happens in one step.
		return ancientCanonicalBody(db, hash, number)
	}
	var err error
	body.Txs, err = CanonicalTransactions(db, baseTxId, txAmount)
	if err != nil {
		log.Error("Failed to read transaction by hash", "hash", hash, "block", number, "err", err)
		return nil
	}

	readVerifiesAndRewards(db, hash, number, body)
	return body
}

// ErrRecordLength marks a verifiers or rewards record whose length is not a
// whole number of entries. Every version in this repository's history, from the
// first commit (0e54b7a83) on, writes 48+20 bytes a verifier and 20+32 a reward,
// so as far as the history shows such a record is damaged. Any other error of
// ReadVerifies and ReadRewards is a failed read.
var ErrRecordLength = errors.New("invalid record length")

// readVerifiesAndRewards fills in the verifiers and the rewards of a stored
// body. What it cannot read does not make the block unreadable: its transactions
// stay available, and the body records the error (block.Body.Unread) for the
// readers that need to tell it from a block that has none.
func readVerifiesAndRewards(db kv.Getter, hash types.Hash, number uint64, body *block.Body) {
	verifies, verr := ReadVerifies(db, hash, number)
	if verr == nil {
		body.Verifiers = verifies
	}
	rewards, rerr := ReadRewards(db, hash, number)
	if rerr == nil {
		body.Rewards = rewards
	}
	body.SetUnread(verr, rerr)
	for _, err := range []error{verr, rerr} {
		if isFailedRead(err) {
			log.Error("Failed to read block verifiers or rewards", "block", number, "hash", hash, "err", err)
		} else if err != nil {
			log.Trace("Block body without its verifiers or rewards: damaged record", "block", number, "err", err)
		}
	}
}

// isFailedRead reports an error of ReadVerifies or ReadRewards that is not
// about the record itself.
func isFailedRead(err error) bool {
	return err != nil && !errors.Is(err, ErrRecordLength)
}

func RawTransactionsRange(db kv.Getter, from, to uint64) (res [][]byte, err error) {
	blockKey := make([]byte, modules.NumberLength+types.HashLength)
	encNum := make([]byte, 8)
	for i := from; i < to+1; i++ {
		binary.BigEndian.PutUint64(encNum, i)
		hash, err := db.GetOne(modules.HeaderCanonical, encNum)
		if err != nil {
			return nil, err
		}
		if len(hash) == 0 {
			continue
		}

		binary.BigEndian.PutUint64(blockKey, i)
		copy(blockKey[modules.NumberLength:], hash)
		bodyRaw, err := db.GetOne(modules.BlockBody, blockKey)
		if err != nil {
			return nil, err
		}
		if len(bodyRaw) == 0 {
			continue
		}
		if len(bodyRaw) < 12 {
			continue
		}

		baseTxId := binary.BigEndian.Uint64(bodyRaw[:8])
		txAmount := binary.BigEndian.Uint32(bodyRaw[8:])

		binary.BigEndian.PutUint64(encNum, baseTxId)
		if err = db.ForAmount(modules.BlockTx, encNum, txAmount, func(k, v []byte) error {
			res = append(res, v)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return
}

func ReadBodyForStorageByKey(db kv.Getter, k []byte) (*block.BodyForStorage, error) {
	bodyRaw, err := db.GetOne(modules.BlockBody, k)
	if err != nil {
		return nil, err
	}
	if len(bodyRaw) == 0 {
		return nil, nil
	}
	if len(bodyRaw) < 12 {
		return nil, fmt.Errorf("invalid body raw length: %d", len(bodyRaw))
	}
	return &block.BodyForStorage{
		BaseTxId: binary.BigEndian.Uint64(bodyRaw[:8]),
		TxAmount: binary.BigEndian.Uint32(bodyRaw[8:]),
	}, nil
}

func ReadBody(db kv.Getter, hash types.Hash, number uint64) (*block.Body, uint64, uint32) {
	data := ReadStorageBodyRAW(db, hash, number)
	if len(data) == 0 {
		return nil, 0, 0
	}
	if len(data) < 12 {
		log.Error("ReadBody: invalid body raw length", "number", number, "hash", hash, "len", len(data))
		return nil, 0, 0
	}
	baseTxId := binary.BigEndian.Uint64(data[:8])
	txAmount := binary.BigEndian.Uint32(data[8:])
	if txAmount < 2 {
		log.Error("ReadBody: block body has too few txs amount", "number", number, "txAmount", txAmount)
		return nil, 0, 0
	}
	// 1 system txn at the beginning of block, and 1 at the end
	return new(block.Body), baseTxId + 1, txAmount - 2
}

func ReadSenders(db kv.Getter, hash types.Hash, number uint64) ([]types.Address, error) {
	data, err := db.GetOne(modules.Senders, modules.BlockBodyKey(number, hash))
	if err != nil {
		return nil, fmt.Errorf("readSenders failed: %w", err)
	}
	senders := make([]types.Address, len(data)/types.AddressLength)
	for i := 0; i < len(senders); i++ {
		copy(senders[i][:], data[i*types.AddressLength:])
	}
	return senders, nil
}

func WriteRawBodyIfNotExists(db kv.RwTx, hash types.Hash, number uint64, body *block.RawBody) (ok bool, lastTxnNum uint64, err error) {
	exists, err := db.Has(modules.BlockBody, modules.BlockBodyKey(number, hash))
	if err != nil {
		return false, 0, err
	}
	if exists {
		return false, 0, nil
	}
	return WriteRawBody(db, hash, number, body)
}

func WriteRawBody(db kv.RwTx, hash types.Hash, number uint64, body *block.RawBody) (ok bool, lastTxnNum uint64, err error) {
	baseTxId, err := db.IncrementSequence(modules.BlockTx, uint64(len(body.Transactions))+2)
	if err != nil {
		return false, 0, err
	}
	data := block.BodyForStorage{
		BaseTxId: baseTxId,
		TxAmount: uint32(len(body.Transactions)) + 2,
	}
	if err = WriteBodyForStorage(db, hash, number, &data); err != nil {
		return false, 0, fmt.Errorf("WriteBodyForStorage: %w", err)
	}
	lastTxnNum = baseTxId + uint64(len(body.Transactions)) + 2
	if err = WriteRawTransactions(db, body.Transactions, baseTxId+1); err != nil {
		return false, 0, fmt.Errorf("WriteRawTransactions: %w", err)
	}
	return true, lastTxnNum, nil
}

// engineWithdrawalsKey stores the Ethereum withdrawals list alongside a body
// without changing the legacy 12-byte BodyForStorage encoding. The extra byte
// makes the key disjoint from ordinary number+hash body keys.
func engineWithdrawalsKey(number uint64, hash types.Hash) []byte {
	key := make([]byte, modules.NumberLength+types.HashLength+1)
	copy(key, modules.BlockBodyKey(number, hash))
	key[len(key)-1] = 0x77
	return key
}

// WriteEngineWithdrawalsRLP persists the canonical RLP withdrawals list used
// by eth devp2p body serving. A nil value removes the optional sidecar.
func WriteEngineWithdrawalsRLP(db kv.RwTx, hash types.Hash, number uint64, encoded []byte) error {
	key := engineWithdrawalsKey(number, hash)
	if encoded == nil {
		return db.Delete(modules.BlockBody, key)
	}
	return db.Put(modules.BlockBody, key, encoded)
}

// ReadEngineWithdrawalsRLP returns a copy of the persisted canonical RLP list.
func ReadEngineWithdrawalsRLP(db kv.Getter, hash types.Hash, number uint64) ([]byte, error) {
	encoded, err := db.GetOne(modules.BlockBody, engineWithdrawalsKey(number, hash))
	if err != nil || encoded == nil {
		return nil, err
	}
	return append([]byte(nil), encoded...), nil
}

// DeleteEngineWithdrawalsRLP removes the optional devp2p body sidecars:
// withdrawals and uncles.
func DeleteEngineWithdrawalsRLP(db kv.Deleter, hash types.Hash, number uint64) error {
	if err := db.Delete(modules.BlockBody, engineUnclesKey(number, hash)); err != nil {
		return err
	}
	return db.Delete(modules.BlockBody, engineWithdrawalsKey(number, hash))
}

// engineUnclesKey stores the uncles of an Ethereum proof-of-work block beside
// its body, like engineWithdrawalsKey.
func engineUnclesKey(number uint64, hash types.Hash) []byte {
	key := engineWithdrawalsKey(number, hash)
	key[len(key)-1] = 0x75
	return key
}

// WriteEngineUnclesRLP persists the RLP list of a block's uncles.
func WriteEngineUnclesRLP(db kv.RwTx, hash types.Hash, number uint64, encoded []byte) error {
	return db.Put(modules.BlockBody, engineUnclesKey(number, hash), encoded)
}

// ReadEngineUnclesRLP returns a copy of the stored RLP list of uncles, nil when
// the block has none stored.
func ReadEngineUnclesRLP(db kv.Getter, hash types.Hash, number uint64) ([]byte, error) {
	encoded, err := db.GetOne(modules.BlockBody, engineUnclesKey(number, hash))
	if err != nil || encoded == nil {
		return nil, err
	}
	return append([]byte(nil), encoded...), nil
}

func WriteBody(db kv.RwTx, hash types.Hash, number uint64, body *block.Body) error {
	// Pre-processing
	body.SendersFromTxs()
	baseTxId, err := db.IncrementSequence(modules.BlockTx, uint64(len(body.Txs))+2)
	if err != nil {
		return err
	}
	data := block.BodyForStorage{
		BaseTxId: baseTxId,
		TxAmount: uint32(len(body.Txs)) + 2,
	}
	if err := WriteBodyForStorage(db, hash, number, &data); err != nil {
		return fmt.Errorf("failed to write body: %w", err)
	}
	err = WriteTransactions(db, body.Transactions(), baseTxId+1)
	if err != nil {
		return fmt.Errorf("failed to WriteTransactions: %w", err)
	}

	if len(body.Verifiers) > 0 {
		if err := WriteVerifies(db, hash, number, body.Verifiers); err != nil {
			return err
		}
	}
	if len(body.Rewards) > 0 {
		if err := WriteRewards(db, hash, number, body.Rewards); err != nil {
			return err
		}
	}

	return nil
}

func ReadVerifies(db kv.Getter, hash types.Hash, number uint64) ([]*block.Verify, error) {
	data, err := db.GetOne(modules.BlockVerify, modules.BlockBodyKey(number, hash))
	if err != nil {
		return nil, fmt.Errorf("ReadVerifies failed: %w", err)
	}
	const recordSize = types.PublicKeyLength + types.AddressLength
	if len(data) > 0 && len(data)%recordSize != 0 {
		return nil, fmt.Errorf("ReadVerifies: %w: %d is not a multiple of %d", ErrRecordLength, len(data), recordSize)
	}
	verifies := make([]*block.Verify, len(data)/recordSize)
	for i := range verifies {
		offset := i * recordSize
		v := &block.Verify{}
		copy(v.PublicKey[:], data[offset:offset+types.PublicKeyLength])
		copy(v.Address[:], data[offset+types.PublicKeyLength:offset+recordSize])
		verifies[i] = v
	}
	return verifies, nil
}

func WriteVerifies(db kv.Putter, hash types.Hash, number uint64, verifies []*block.Verify) error {
	const recordSize = types.PublicKeyLength + types.AddressLength
	data := make([]byte, recordSize*len(verifies))
	for i, v := range verifies {
		offset := i * recordSize
		copy(data[offset:], v.PublicKey[:])
		copy(data[offset+types.PublicKeyLength:], v.Address[:])
	}
	if err := db.Put(modules.BlockVerify, modules.BlockBodyKey(number, hash), data); err != nil {
		return fmt.Errorf("failed to store block verifies: %w", err)
	}
	return nil
}

func ReadRewards(db kv.Getter, hash types.Hash, number uint64) ([]*block.Reward, error) {
	data, err := db.GetOne(modules.BlockRewards, modules.BlockBodyKey(number, hash))
	if err != nil {
		return nil, fmt.Errorf("ReadBlockRewards failed: %w", err)
	}
	const recordSize = types.AddressLength + 32
	if len(data) > 0 && len(data)%recordSize != 0 {
		return nil, fmt.Errorf("ReadRewards: %w: %d is not a multiple of %d", ErrRecordLength, len(data), recordSize)
	}
	rewards := make([]*block.Reward, len(data)/recordSize)
	for i := range rewards {
		offset := i * recordSize
		var addr types.Address
		copy(addr[:], data[offset:offset+types.AddressLength])
		rewards[i] = &block.Reward{
			Address: addr,
			Amount:  new(uint256.Int).SetBytes(data[offset+types.AddressLength : offset+recordSize]),
		}
	}
	return rewards, nil
}

func WriteRewards(db kv.Putter, hash types.Hash, number uint64, rewards []*block.Reward) error {
	const recordSize = types.AddressLength + 32
	data := make([]byte, recordSize*len(rewards))
	for i, reward := range rewards {
		offset := i * recordSize
		copy(data[offset:], reward.Address[:])
		amountBytes := reward.Amount.Bytes32()
		copy(data[offset+types.AddressLength:], amountBytes[:])
	}
	if err := db.Put(modules.BlockRewards, modules.BlockBodyKey(number, hash), data); err != nil {
		return fmt.Errorf("failed to store block rewards: %w", err)
	}
	return nil
}

// deleteBody removes all block body data associated with a hash.
func deleteBody(db kv.Deleter, hash types.Hash, number uint64) {
	if err := db.Delete(modules.BlockBody, modules.BlockBodyKey(number, hash)); err != nil {
		log.Crit("Failed to delete block body", "err", err)
	}
	if err := DeleteEngineWithdrawalsRLP(db, hash, number); err != nil {
		log.Crit("Failed to delete engine withdrawals", "err", err)
	}
}

// ReadTd retrieves a block's total difficulty corresponding to the hash.
// VirtualTd makes total-difficulty rows VIRTUAL on a PoS-from-genesis chain:
// every block's TD is identically 0, so the HeaderTD table carried zero
// information per row (a 40-byte key with an EMPTY value — uint256 zero
// serializes to no bytes; 619 MB of pure key/page overhead at 12.7M blocks).
// The one thing TD rows were still used for is ancestor existence:
// blockchain_write treats ReadTd==nil as ErrUnknownAncestor. With VirtualTd,
// ReadTd answers from the actual source of truth instead — the Headers table:
// header exists -> TD 0; header absent -> nil (semantics preserved verbatim).
// WriteTd becomes a no-op. Legacy rows (old chains, mixed tables) still decode.
//
// Enabled per database via the DatabaseInfo marker (replay-v2 --virtual-td
// writes it; node startup reads it via SetupVirtualTdFromDB).
var VirtualTd = false

// virtualTdKey marks a database whose TD is virtual (DatabaseInfo table).
var virtualTdKey = []byte("virtualTd")

// WriteVirtualTdMarker records in the database that TD is virtual.
func WriteVirtualTdMarker(db kv.Putter) error {
	return db.Put(modules.DatabaseInfo, virtualTdKey, []byte{1})
}

// HasVirtualTdMarker reports whether the database declares virtual TD.
func HasVirtualTdMarker(db kv.Getter) bool {
	v, err := db.GetOne(modules.DatabaseInfo, virtualTdKey)
	return err == nil && len(v) == 1 && v[0] == 1
}

// SetupVirtualTdFromDB sets the package-level VirtualTd flag from the database
// marker. Call once at node startup after opening the chain database.
func SetupVirtualTdFromDB(db kv.Getter) {
	if HasVirtualTdMarker(db) {
		VirtualTd = true
	}
}

func ReadTd(db kv.Getter, hash types.Hash, number uint64) (*uint256.Int, error) {
	data, err := db.GetOne(modules.HeaderTD, modules.HeaderKey(number, hash))
	if err != nil {
		return nil, fmt.Errorf("failed ReadTd: %w", err)
	}
	if data == nil {
		if VirtualTd {
			// Ancestor-existence check delegates to the Headers table (the real
			// source of truth); known blocks have TD 0 on a PoS-from-genesis chain.
			if HasHeader(db, hash, number) {
				return uint256.NewInt(0), nil
			}
		}
		return nil, nil
	}
	td := uint256.NewInt(0).SetBytes(data)
	log.Trace("readTD", "hash", hash, "number", number, "td", td.Uint64())
	return td, nil
}

func ReadTdByHash(db kv.Getter, hash types.Hash) (*uint256.Int, error) {
	headNumber := ReadHeaderNumber(db, hash)
	if headNumber == nil {
		return nil, nil
	}
	return ReadTd(db, hash, *headNumber)
}

// WriteTd stores the total difficulty of a block into the database.
// No-op on virtual-TD chains (ReadTd synthesizes 0 for known headers).
func WriteTd(db kv.Putter, hash types.Hash, number uint64, td *uint256.Int) error {
	if VirtualTd {
		return nil
	}
	data := td.Bytes()
	if err := db.Put(modules.HeaderTD, modules.HeaderKey(number, hash), data); err != nil {
		return fmt.Errorf("failed to store block total difficulty: %w", err)
	}
	return nil
}

// TruncateTd removes all block total difficulty from block number N
func TruncateTd(tx kv.RwTx, blockFrom uint64) error {
	if err := tx.ForEach(modules.HeaderTD, modules.EncodeBlockNumber(blockFrom), func(k, _ []byte) error {
		return tx.Delete(modules.HeaderTD, k)
	}); err != nil {
		return fmt.Errorf("TruncateTd: %w", err)
	}
	return nil
}

// LastKey - candidate on move to kv.Tx interface
func LastKey(tx kv.Tx, table string) ([]byte, error) {
	c, err := tx.Cursor(table)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	k, _, err := c.Last()
	if err != nil {
		return nil, err
	}
	return k, nil
}

// FirstKey - candidate on move to kv.Tx interface
func FirstKey(tx kv.Tx, table string) ([]byte, error) {
	c, err := tx.Cursor(table)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	k, _, err := c.First()
	if err != nil {
		return nil, err
	}
	return k, nil
}

// SecondKey - useful if table always has zero-key (for example genesis block)
func SecondKey(tx kv.Tx, table string) ([]byte, error) {
	c, err := tx.Cursor(table)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	_, _, err = c.First()
	if err != nil {
		return nil, err
	}
	k, _, err := c.Next()
	if err != nil {
		return nil, err
	}
	return k, nil
}

// TruncateBlocks - delete block >= blockFrom
// does decrement sequences of kv.EthTx and kv.NonCanonicalTxs
// doesn't delete Receipts, Senders, Canonical markers, TotalDifficulty
func TruncateBlocks(ctx context.Context, tx kv.RwTx, blockFrom uint64) error {
	logEvery := time.NewTicker(20 * time.Second)
	defer logEvery.Stop()

	c, err := tx.Cursor(modules.Headers)
	if err != nil {
		return err
	}
	defer c.Close()
	if blockFrom < 1 { //protect genesis
		blockFrom = 1
	}
	sequenceTo := map[string]uint64{}
	for k, _, err := c.Last(); k != nil; k, _, err = c.Prev() {
		if err != nil {
			return err
		}
		n := binary.BigEndian.Uint64(k)
		if n < blockFrom { // [from, to)
			break
		}

		b, err := ReadBodyForStorageByKey(tx, k)
		if err != nil {
			return err
		}
		if b != nil {
			if err := tx.ForEach(modules.BlockTx, modules.EncodeBlockNumber(b.BaseTxId), func(k, _ []byte) error {
				return tx.Delete(modules.BlockTx, k)
			}); err != nil {
				return err
			}
			sequenceTo[modules.BlockTx] = b.BaseTxId
		}
		// Copying k because otherwise the same memory will be reused
		// for the next key and Delete below will end up deleting 1 more record than required
		kCopy := types.CopyBytes(k)
		if err := tx.Delete(modules.Headers, kCopy); err != nil {
			return err
		}
		if err := tx.Delete(modules.BlockBody, kCopy); err != nil {
			return err
		}
		if err := DeleteEngineWithdrawalsRLP(tx, types.BytesToHash(kCopy[modules.NumberLength:]), n); err != nil {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-logEvery.C:
			log.Info("TruncateBlocks", "block", n)
		default:
		}
	}
	return nil
}

// PruneTable has `limit` parameter to avoid too large data deletes per one sync cycle - better delete by small portions to reduce db.FreeList size
func PruneTable(tx kv.RwTx, table string, pruneTo uint64, ctx context.Context, limit int) error {
	c, err := tx.RwCursor(table)
	if err != nil {
		return fmt.Errorf("failed to create cursor for pruning: %w", err)
	}
	defer c.Close()

	i := 0
	for k, _, err := c.First(); k != nil; k, _, err = c.Next() {
		if err != nil {
			return err
		}
		i++
		if i > limit {
			break
		}

		blockNum := binary.BigEndian.Uint64(k)
		if blockNum >= pruneTo {
			break
		}
		select {
		case <-ctx.Done():
			return common2.ErrStopped
		default:
		}
		if err = c.DeleteCurrent(); err != nil {
			return fmt.Errorf("failed to remove for block %d: %w", blockNum, err)
		}
	}
	return nil
}

// PruneTableDupSort prunes a DupSort table (key = 8-byte big-endian blockNum
// prefix) by deleting every duplicate group whose blockNum < pruneTo. It stops
// after `limit` block-key groups and returns done=false so the caller can commit
// the batch and resume in a fresh transaction. Without this row budget a first
// prune of a large backlog deletes every group below pruneTo in a single commit,
// which balloons the MDBX dirty-page list and OOMs under Windows WriteMap.
// Returns done=true when it reaches pruneTo (nothing older remains) or the cursor
// is exhausted.
func PruneTableDupSort(tx kv.RwTx, table string, logPrefix string, pruneTo uint64, limit int, logEvery *time.Ticker, ctx context.Context) (bool, error) {
	c, err := tx.RwCursorDupSort(table)
	if err != nil {
		return false, fmt.Errorf("failed to create cursor for pruning: %w", err)
	}
	defer c.Close()

	i := 0
	for k, _, err := c.First(); k != nil; k, _, err = c.NextNoDup() {
		if err != nil {
			return false, fmt.Errorf("failed to move %s cleanup cursor: %w", table, err)
		}
		blockNum := binary.BigEndian.Uint64(k)
		if blockNum >= pruneTo {
			return true, nil // reached retention boundary: nothing older remains
		}
		if i >= limit {
			return false, nil // row budget hit: more groups remain below pruneTo
		}
		i++
		select {
		case <-logEvery.C:
			log.Info(fmt.Sprintf("[%s]", logPrefix), "table", table, "block", blockNum)
		case <-ctx.Done():
			return false, common2.ErrStopped
		default:
		}
		if err = c.DeleteCurrentDuplicates(); err != nil {
			return false, fmt.Errorf("failed to remove for block %d: %w", blockNum, err)
		}
	}
	return true, nil // cursor exhausted
}
