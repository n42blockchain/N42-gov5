// Copyright 2021-2026 The N42 Authors
// This file is part of the N42 library.
//
// Generic Transaction wrapper and TxData interface. Enumerates
// LegacyTxType / AccessListTxType / DynamicFeeTxType alongside
// reserved slots for SetCodeTxType (EIP-7702) and PostQuantumTxType.
// TxData is the per-type behavioural contract (chainID, gas, value,
// nonce, to, signature values, encode / decode) implemented by
// each txdata struct in this package, while Transaction itself
// caches hash / size via sync/atomic for hot-path reuse.

package transaction

import (
	"bytes"
	"fmt"
	"github.com/n42blockchain/N42/crypto"
	"math/big"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/common/utils"
	"github.com/n42blockchain/N42/proto/types_pb"
	"google.golang.org/protobuf/proto"
)

var (
	ErrGasFeeCapTooLow = fmt.Errorf("max fee per gas less than block base fee")
	ErrUnmarshalHash   = fmt.Errorf("transaction hash verification failed")
)

// Transaction types.
const (
	LegacyTxType = iota
	AccessListTxType
	DynamicFeeTxType
	_ // Reserved for SetCodeTxType (EIP-7702) = 0x04
	_ // PostQuantumTxType is defined in pq_transaction.go = 0x05
)

type TxData interface {
	txType() byte
	copy() TxData

	chainID() *uint256.Int
	accessList() AccessList
	authList() AuthorizationList
	data() []byte
	gas() uint64
	gasPrice() *uint256.Int
	gasTipCap() *uint256.Int
	gasFeeCap() *uint256.Int
	value() *uint256.Int
	nonce() uint64
	to() *types.Address
	from() *types.Address
	sign() []byte
	hash() types.Hash

	rawSignatureValues() (v, r, s *uint256.Int)
	setSignatureValues(chainID, v, r, s *uint256.Int)
}

// Transactions implements DerivableList for transactions.
type Transactions []*Transaction

func (s Transactions) Len() int { return len(s) }

// EncodeIndex emits the N42 native protobuf encoding (used by
// hash.DeriveSha for N42 native transaction roots). NOT compatible with
// Ethereum's standard transaction trie root — use EthTransactions for that.
func (s Transactions) EncodeIndex(i int, w *bytes.Buffer) {
	b, _ := s[i].Marshal()
	w.Write(b)
}

// TransactionsV2 is the Shanghai+ N42 native variant of Transactions; same
// "not ETH-compatible" caveat applies.
type TransactionsV2 Transactions

func (s TransactionsV2) Len() int { return len(s) }
func (s TransactionsV2) EncodeIndex(i int, w *bytes.Buffer) {
	b, _ := s[i].MarshalV2()
	w.Write(b)
}

type Transaction struct {
	inner TxData
	time  time.Time

	// caches
	//
	// The hash lives in the transaction itself: hashState goes 0 -> 1 (one
	// goroutine claimed the computation) -> 2 (hashVal published). A
	// heap-boxed hash behind an atomic pointer cost one allocation per
	// transaction on every import (P14). See Hash for the claim.
	hashState atomic.Uint32
	// fromSlotUsed claims fromSlot (below). It sits in hashState's padding:
	// a decoded transfer is a 480-byte slab entry, a follower decodes one
	// per imported transaction, and 8 of its bytes were padding here.
	fromSlotUsed atomic.Bool
	hashVal      types.Hash
	size         atomic.Value
	from         atomic.Pointer[sigCache]
	// fromSlot is the first sender memo's storage, claimed once through
	// fromSlotUsed (later memos under another signer allocate).
	fromSlot sigCache
	enc      atomic.Pointer[[]byte] // canonical Ethereum wire encoding
	// encSlot holds the encoding a decoder attached before the transaction
	// was published (cacheEncodedOwned), so it needs no separate header.
	encSlot []byte
}

func NewTx(inner TxData) *Transaction {
	tx := new(Transaction)
	tx.setDecoded(inner.copy(), 0)
	return tx
}

// NewTxOwned is the constructor for decoders that just built `inner`
// from a transient buffer (RLP, protobuf, columnar) and own the only
// reference. Skips the defensive inner.copy() that NewTx does — under
// witness replay every block re-decodes its txs and the copy is pure
// waste (5× new(uint256.Int) + Data byte copy per tx).
func NewTxOwned(inner TxData) *Transaction {
	tx := new(Transaction)
	tx.setDecoded(inner, 0)
	return tx
}

// convertProtoToAddress converts an optional H160 proto field to *types.Address.
func convertProtoToAddress(h160 *types_pb.H160) *types.Address {
	if h160 == nil {
		return nil
	}
	addr := utils.ConvertH160ToPAddress(h160)
	return addr
}

// convertProtoVRS extracts optional V, R, S signature values from proto.
func convertProtoVRS(pbTx *types_pb.Transaction) (v, r, s *uint256.Int) {
	if pbTx.V != nil {
		v = utils.ConvertH256ToUint256Int(pbTx.V)
	}
	if pbTx.R != nil {
		r = utils.ConvertH256ToUint256Int(pbTx.R)
	}
	if pbTx.S != nil {
		s = utils.ConvertH256ToUint256Int(pbTx.S)
	}
	return v, r, s
}

func convertUint256IntToH256IfSet(i *uint256.Int) *types_pb.H256 {
	if i == nil {
		return nil
	}
	return utils.ConvertUint256IntToH256(i)
}

func convertProtoAccessList(pbAccessList []*types_pb.AccessTuple) AccessList {
	if len(pbAccessList) == 0 {
		return nil
	}
	accessList := make(AccessList, len(pbAccessList))
	for i, tuple := range pbAccessList {
		if tuple == nil {
			continue
		}
		var addr types.Address
		if converted := utils.ConvertH160ToPAddress(tuple.Address); converted != nil {
			addr = *converted
		}
		accessList[i] = AccessTuple{
			Address:     addr,
			StorageKeys: utils.H256sToHashes(tuple.StorageKeys),
		}
	}
	return accessList
}

func convertAccessListToProto(accessList AccessList) []*types_pb.AccessTuple {
	if len(accessList) == 0 {
		return nil
	}
	pbAccessList := make([]*types_pb.AccessTuple, 0, len(accessList))
	for _, tuple := range accessList {
		pbAccessList = append(pbAccessList, &types_pb.AccessTuple{
			Address:     utils.ConvertAddressToH160(tuple.Address),
			StorageKeys: utils.ConvertHashesToH256(tuple.StorageKeys),
		})
	}
	return pbAccessList
}

func txDataFromProtoMessage(message proto.Message) (TxData, error) {
	pbTx, ok := message.(*types_pb.Transaction)
	if !ok {
		return nil, fmt.Errorf("invalid proto message type for transaction")
	}

	v, r, s := convertProtoVRS(pbTx)
	var inner TxData

	switch pbTx.Type {
	case LegacyTxType:
		inner = &LegacyTx{
			Nonce:    pbTx.Nonce,
			Gas:      pbTx.Gas,
			GasPrice: utils.ConvertH256ToUint256Int(pbTx.GasPrice),
			Value:    utils.ConvertH256ToUint256Int(pbTx.Value),
			Data:     pbTx.Data,
			To:       convertProtoToAddress(pbTx.To),
			From:     convertProtoToAddress(pbTx.From),
			Sign:     pbTx.Sign,
			V:        v, R: r, S: s,
		}

	case AccessListTxType:
		inner = &AccessListTx{
			ChainID:    uint256.NewInt(pbTx.ChainID),
			Nonce:      pbTx.Nonce,
			Gas:        pbTx.Gas,
			GasPrice:   utils.ConvertH256ToUint256Int(pbTx.GasPrice),
			Value:      utils.ConvertH256ToUint256Int(pbTx.Value),
			Data:       pbTx.Data,
			To:         convertProtoToAddress(pbTx.To),
			From:       convertProtoToAddress(pbTx.From),
			AccessList: convertProtoAccessList(pbTx.AccessList),
			Sign:       pbTx.Sign,
			V:          v, R: r, S: s,
		}

	case DynamicFeeTxType:
		inner = &DynamicFeeTx{
			ChainID:    uint256.NewInt(pbTx.ChainID),
			Nonce:      pbTx.Nonce,
			Gas:        pbTx.Gas,
			GasFeeCap:  utils.ConvertH256ToUint256Int(pbTx.FeePerGas),
			GasTipCap:  utils.ConvertH256ToUint256Int(pbTx.PriorityFeePerGas),
			Value:      utils.ConvertH256ToUint256Int(pbTx.Value),
			Data:       pbTx.Data,
			To:         convertProtoToAddress(pbTx.To),
			From:       convertProtoToAddress(pbTx.From),
			AccessList: convertProtoAccessList(pbTx.AccessList),
			Sign:       pbTx.Sign,
			V:          v, R: r, S: s,
		}

	case BlobTxType:
		var to types.Address
		if addr := convertProtoToAddress(pbTx.To); addr != nil {
			to = *addr
		}
		inner = &BlobTx{
			ChainID:    uint256.NewInt(pbTx.ChainID),
			Nonce:      pbTx.Nonce,
			Gas:        pbTx.Gas,
			GasFeeCap:  utils.ConvertH256ToUint256Int(pbTx.FeePerGas),
			GasTipCap:  utils.ConvertH256ToUint256Int(pbTx.PriorityFeePerGas),
			Value:      utils.ConvertH256ToUint256Int(pbTx.Value),
			Data:       pbTx.Data,
			To:         to,
			AccessList: convertProtoAccessList(pbTx.AccessList),
			BlobFeeCap: utils.ConvertH256ToUint256Int(pbTx.BlobFeeCap),
			BlobHashes: utils.H256sToHashes(pbTx.BlobHashes),
			V:          v, R: r, S: s,
		}

	case PostQuantumTxType:
		inner = &PostQuantumTx{
			ChainID:     uint256.NewInt(pbTx.ChainID),
			Nonce:       pbTx.Nonce,
			Gas:         pbTx.Gas,
			GasFeeCap:   utils.ConvertH256ToUint256Int(pbTx.FeePerGas),
			GasTipCap:   utils.ConvertH256ToUint256Int(pbTx.PriorityFeePerGas),
			Value:       utils.ConvertH256ToUint256Int(pbTx.Value),
			Data:        pbTx.Data,
			To:          convertProtoToAddress(pbTx.To),
			AccessList:  convertProtoAccessList(pbTx.AccessList),
			SigAlgo:     uint8(pbTx.PqSigAlgo),
			PubKeyMode:  uint8(pbTx.PqPubKeyMode),
			PubKeyData:  pbTx.PqPubKeyData,
			PQSignature: pbTx.PqSignature,
			V:           v, R: r, S: s,
		}

	case SetCodeTxType:
		// The proto message has no authorization-list field, so a SetCode tx
		// carries its canonical EIP-2718 encoding in the (otherwise unused)
		// sign field; see toProtoFields. The other fields are informational.
		if len(pbTx.Sign) == 0 {
			return nil, fmt.Errorf("set-code transaction without canonical encoding")
		}
		dec, err := decodeEthereumTransaction(pbTx.Sign)
		if err != nil {
			return nil, fmt.Errorf("set-code transaction: %w", err)
		}
		scTx, ok := dec.inner.(*SetCodeTx)
		if !ok {
			return nil, fmt.Errorf("set-code transaction: embedded encoding has type %d", dec.Type())
		}
		inner = scTx

	default:
		return nil, fmt.Errorf("unsupported transaction type: %d", pbTx.Type)
	}

	// Hash verification is disabled for P2P compatibility.
	_ = utils.ConvertH256ToHash(pbTx.Hash)
	_ = inner.hash()

	return inner, nil
}

func FromProtoMessage(message proto.Message) (*Transaction, error) {
	inner, err := txDataFromProtoMessage(message)
	if err != nil {
		return nil, err
	}
	return NewTx(inner), nil
}

// encodeSetCodeForProto is a seam so tests can force the encode failure; RLP
// encoding of a SetCode transaction cannot fail on any value the type can hold.
var encodeSetCodeForProto = EncodeEthereumTransaction

// toProtoFields populates a types_pb.Transaction with all fields except Hash.
//
// It returns an error when a SetCode transaction cannot be canonically
// encoded: its authorization list only survives inside the sign field, so
// writing an empty one would produce a record decode refuses.
func (tx *Transaction) toProtoFields() (*types_pb.Transaction, error) {
	var pbTx types_pb.Transaction
	pbTx.Type = uint64(tx.inner.txType())

	switch t := tx.inner.(type) {
	case *LegacyTx:
		pbTx.Nonce = tx.Nonce()
		pbTx.Gas = tx.Gas()
		pbTx.GasPrice = convertUint256IntToH256IfSet(tx.GasPrice())
		pbTx.Value = convertUint256IntToH256IfSet(tx.Value())
		pbTx.Data = tx.Data()
		if from := tx.From(); from != nil {
			pbTx.From = utils.ConvertAddressToH160(*from)
		}
		pbTx.Sign = t.Sign

	case *AccessListTx:
		if t.ChainID != nil {
			pbTx.ChainID = t.ChainID.Uint64()
		}
		pbTx.Nonce = tx.Nonce()
		pbTx.Gas = tx.Gas()
		pbTx.GasPrice = convertUint256IntToH256IfSet(tx.GasPrice())
		pbTx.Value = convertUint256IntToH256IfSet(tx.Value())
		pbTx.Data = tx.Data()
		if from := tx.From(); from != nil {
			pbTx.From = utils.ConvertAddressToH160(*from)
		}
		pbTx.Sign = t.Sign

	case *DynamicFeeTx:
		if t.ChainID != nil {
			pbTx.ChainID = t.ChainID.Uint64()
		}
		pbTx.Nonce = tx.Nonce()
		pbTx.Gas = tx.Gas()
		pbTx.GasPrice = convertUint256IntToH256IfSet(tx.GasPrice())
		pbTx.Value = convertUint256IntToH256IfSet(tx.Value())
		pbTx.Data = tx.Data()
		if from := tx.From(); from != nil {
			pbTx.From = utils.ConvertAddressToH160(*from)
		}
		pbTx.Sign = t.Sign
		pbTx.FeePerGas = convertUint256IntToH256IfSet(t.GasFeeCap)
		pbTx.PriorityFeePerGas = convertUint256IntToH256IfSet(t.GasTipCap)

	case *PostQuantumTx:
		if t.ChainID != nil {
			pbTx.ChainID = t.ChainID.Uint64()
		}
		pbTx.Nonce = tx.Nonce()
		pbTx.Gas = tx.Gas()
		pbTx.GasPrice = convertUint256IntToH256IfSet(tx.GasPrice())
		pbTx.Value = convertUint256IntToH256IfSet(tx.Value())
		pbTx.Data = tx.Data()
		pbTx.FeePerGas = convertUint256IntToH256IfSet(t.GasFeeCap)
		pbTx.PriorityFeePerGas = convertUint256IntToH256IfSet(t.GasTipCap)
		pbTx.PqSigAlgo = uint32(t.SigAlgo)
		pbTx.PqPubKeyMode = uint32(t.PubKeyMode)
		pbTx.PqPubKeyData = t.PubKeyData
		pbTx.PqSignature = t.PQSignature

	case *SetCodeTx:
		if t.ChainID != nil {
			pbTx.ChainID = t.ChainID.Uint64()
		}
		pbTx.Nonce = tx.Nonce()
		pbTx.Gas = tx.Gas()
		pbTx.GasPrice = convertUint256IntToH256IfSet(tx.GasPrice())
		pbTx.Value = convertUint256IntToH256IfSet(tx.Value())
		pbTx.Data = tx.Data()
		pbTx.FeePerGas = convertUint256IntToH256IfSet(t.GasFeeCap)
		pbTx.PriorityFeePerGas = convertUint256IntToH256IfSet(t.GasTipCap)
		// types_pb.Transaction has no authorization-list field, and the
		// generated code cannot be regenerated cheaply. A SetCode tx has no
		// legacy Sign bytes (sign() is nil), so that field carries the
		// canonical EIP-2718 encoding, which includes the authorization list
		// and signature. Decoding reads only this field.
		enc, err := encodeSetCodeForProto(tx)
		if err != nil {
			return nil, fmt.Errorf("set-code transaction: canonical encoding: %w", err)
		}
		pbTx.Sign = enc

	case *BlobTx:
		if t.ChainID != nil {
			pbTx.ChainID = t.ChainID.Uint64()
		}
		pbTx.Nonce = tx.Nonce()
		pbTx.Gas = tx.Gas()
		pbTx.GasPrice = convertUint256IntToH256IfSet(tx.GasPrice())
		pbTx.Value = convertUint256IntToH256IfSet(tx.Value())
		pbTx.Data = tx.Data()
		pbTx.FeePerGas = convertUint256IntToH256IfSet(t.GasFeeCap)
		pbTx.PriorityFeePerGas = convertUint256IntToH256IfSet(t.GasTipCap)
		pbTx.BlobFeeCap = convertUint256IntToH256IfSet(t.BlobFeeCap)
		pbTx.BlobHashes = utils.ConvertHashesToH256(t.BlobHashes)
	}

	if tx.To() != nil {
		pbTx.To = utils.ConvertAddressToH160(*tx.To())
	}
	if accessList := tx.AccessList(); len(accessList) > 0 {
		pbTx.AccessList = convertAccessListToProto(accessList)
	}

	// NOTE: V, R, S are intentionally NOT set here. The legacy mainnet chain
	// data was encoded without these fields (signatures are in the Sign field).
	// Adding V/R/S would change proto.Marshal output and break DeriveSha hashes.
	// They are added in ToProtoMessage() for RPC/storage use only.

	return &pbTx, nil
}

// ToProtoMessage cannot report an error (the interface is fixed by the wire
// types). A SetCode transaction that fails to encode yields an empty sign
// field here, which decode refuses; storage and RPC paths use Marshal, which
// returns the error instead.
func (tx *Transaction) ToProtoMessage() proto.Message {
	pbTx, _ := tx.toProtoFields()
	if pbTx == nil {
		return &types_pb.Transaction{Type: uint64(tx.inner.txType())}
	}
	pbTx.Hash = utils.ConvertHashToH256(tx.Hash())

	// Include V, R, S for RPC consumers (not used in DeriveSha hash).
	v, r, s := tx.RawSignatureValues()
	if v != nil {
		pbTx.V = convertUint256IntToH256IfSet(v)
	}
	if r != nil {
		pbTx.R = convertUint256IntToH256IfSet(r)
	}
	if s != nil {
		pbTx.S = convertUint256IntToH256IfSet(s)
	}

	return pbTx
}

func (tx *Transaction) setDecoded(inner TxData, size int) {
	tx.inner = inner
	tx.time = time.Now()
}

// EncodedSize returns the length of the transaction's canonical Ethereum wire
// encoding (EncodeEthereumTransaction), memoized on first use.
//
// The block builder budgets every candidate transaction against the wire size
// cap, and it used to pay for a full RLP encoding per candidate per build --
// ~23k throwaway encodings per full block, and the same transaction re-encoded
// again on every later build it was still pending for. The length is immutable
// once the transaction exists, so it is computed once and cached.
func (tx *Transaction) EncodedSize() (int, error) {
	if s := tx.size.Load(); s != nil {
		return s.(int), nil
	}
	enc, err := tx.EthEncoded()
	if err != nil {
		return 0, err
	}
	return len(enc), nil
}

// EthEncoded returns the transaction's canonical Ethereum wire encoding,
// computing it at most once.
//
// The bytes were already thrown away twice. EncodedSize built the whole
// encoding to keep its length; and a transaction that arrived over the wire was
// DECODED from exactly these bytes, which the decoder then discarded -- so the
// transactions root re-derived them for every leaf of every imported block
// (0.203 of the root's 0.734 us/tx at 22,857 leaves). Keeping them turns that
// into a load, which unlike encoding them on a worker pool costs less CPU
// rather than more.
//
// The returned slice is shared and MUST NOT be modified by the caller.
func (tx *Transaction) EthEncoded() ([]byte, error) {
	if p := tx.enc.Load(); p != nil {
		return *p, nil
	}
	enc, err := EncodeEthereumTransaction(tx)
	if err != nil {
		return nil, err
	}
	tx.cacheEncoded(enc)
	return enc, nil
}

// cacheEncoded publishes an encoding the caller guarantees is canonical and
// will not mutate.
func (tx *Transaction) cacheEncoded(enc []byte) {
	tx.enc.Store(&enc)
	tx.size.Store(len(enc))
}

// cacheEncodedOwned is cacheEncoded for a decoder that has not published tx
// yet (no other goroutine can see it): the encoding goes into the
// transaction's own slot instead of a separately allocated header.
func (tx *Transaction) cacheEncodedOwned(enc []byte) {
	tx.encSlot = enc
	tx.enc.Store(&tx.encSlot)
	tx.size.Store(len(enc))
}

func (tx *Transaction) RawSignatureValues() (v, r, s *uint256.Int) {
	return tx.inner.rawSignatureValues()
}

// WithSignatureValues sets the signature values using the transaction's existing chainID.
func (tx *Transaction) WithSignatureValues(v, r, s *uint256.Int) (*Transaction, error) {
	tx.inner.setSignatureValues(tx.inner.chainID(), v, r, s)
	return tx, nil
}

// Marshal encodes the transaction to N42 native protobuf bytes (wire
// protocol, KV storage, N42 native DeriveSha). Changing the encoding
// breaks N42 native chain compatibility. NOT the standard Ethereum raw
// transaction encoding — use EncodeEthereumTransaction for ETH-compatible
// serialization.
func (tx *Transaction) Marshal() ([]byte, error) {
	pbTx, err := tx.toProtoFields()
	if err != nil {
		return nil, err
	}
	v, r, s := tx.RawSignatureValues()
	if v != nil {
		pbTx.V = convertUint256IntToH256IfSet(v)
	}
	if r != nil {
		pbTx.R = convertUint256IntToH256IfSet(r)
	}
	if s != nil {
		pbTx.S = convertUint256IntToH256IfSet(s)
	}
	return proto.Marshal(pbTx)
}

// MarshalV2 encodes the transaction using the new format (Shanghai+).
// Includes AccessList, uses nil-safe conversions, and excludes V/R/S from
// the hash-relevant encoding (they're in the Sign field).
func (tx *Transaction) MarshalV2() ([]byte, error) {
	pbTx, err := tx.toProtoFields()
	if err != nil {
		return nil, err
	}
	return proto.Marshal(pbTx)
}

func (tx *Transaction) MarshalTo(data []byte) (n int, err error) {
	b, err := tx.Marshal()
	if err != nil {
		return 0, err
	}
	copy(data, b)
	return len(b), nil
}

func (tx *Transaction) Unmarshal(data []byte) error {
	// Compact storage format (0xFF marker — never a valid proto first byte,
	// since 0xFF decodes as field 31 / wire type 7 which is illegal).
	if IsCompactTx(data) {
		return tx.unmarshalCompactStorage(data)
	}
	var pbTx types_pb.Transaction
	if err := proto.Unmarshal(data, &pbTx); err != nil {
		return err
	}
	inner, err := txDataFromProtoMessage(&pbTx)
	if err != nil {
		return err
	}
	tx.setDecoded(inner, 0)
	return nil
}

func (tx *Transaction) Type() uint8             { return tx.inner.txType() }
func (tx *Transaction) ChainId() *uint256.Int   { return tx.inner.chainID() }
func (tx *Transaction) Data() []byte            { return tx.inner.data() }
func (tx *Transaction) Gas() uint64             { return tx.inner.gas() }
func (tx *Transaction) GasPrice() *uint256.Int  { return tx.inner.gasPrice() }
func (tx *Transaction) GasTipCap() *uint256.Int { return tx.inner.gasTipCap() }
func (tx *Transaction) GasFeeCap() *uint256.Int { return tx.inner.gasFeeCap() }
func (tx *Transaction) Value() *uint256.Int     { return tx.inner.value() }
func (tx *Transaction) Nonce() uint64           { return tx.inner.nonce() }
func (tx *Transaction) To() *types.Address      { return copyAddressPtr(tx.inner.to()) }
func (tx *Transaction) From() *types.Address    { return tx.inner.from() }
func (tx *Transaction) Sign() []byte            { return tx.inner.sign() }

func (tx *Transaction) AccessList() AccessList      { return tx.inner.accessList() }
func (tx *Transaction) AuthList() AuthorizationList { return tx.inner.authList() }

func (tx *Transaction) SetFrom(addr types.Address) {
	a := addr
	switch t := tx.inner.(type) {
	case *LegacyTx:
		t.From = &a
	case *AccessListTx:
		t.From = &a
	case *DynamicFeeTx:
		t.From = &a
	case *BlobTx:
		t.fromCache = &a
	case *SetCodeTx:
		t.fromCache = &a
	}
}

func (tx *Transaction) SetNonce(nonce uint64) {
	switch t := tx.inner.(type) {
	case *AccessListTx:
		t.Nonce = nonce
	case *LegacyTx:
		t.Nonce = nonce
	case *DynamicFeeTx:
		t.Nonce = nonce
	case *PostQuantumTx:
		t.Nonce = nonce
	}
}

func (tx *Transaction) Cost() *uint256.Int {
	total := new(uint256.Int).Mul(tx.inner.gasPrice(), uint256.NewInt(tx.inner.gas()))
	return total.Add(total, tx.Value())
}

func (tx *Transaction) Hash() types.Hash {
	if tx.hashState.Load() == hashReady {
		return tx.hashVal
	}
	// Claim the computation before doing it. Computing first and publishing
	// whichever result landed first let every goroutine that reached the
	// transaction before the first one finished hash it again: the hash
	// prewarm, the sender job and the run's preparation walk a block's
	// transactions concurrently from the same end, and a frame block's
	// import computed 1.0-1.8 hashes per transaction, ~1.3 on average (P14,
	// counted over a resolved 4,000-transaction frame block). A goroutine
	// that finds the computation claimed waits the ~0.2 us it takes.
	if !tx.hashState.CompareAndSwap(hashNone, hashWriting) {
		if h, ok := tx.awaitHash(); ok {
			return h
		}
		// The claimant did not publish in time (descheduled, or it
		// panicked): compute without publishing.
		return tx.computeHash()
	}
	h := tx.computeHash()
	tx.hashVal = h
	tx.hashState.Store(hashReady)
	return h
}

// hashAwaitSpins bounds awaitHash: the first spins only re-load the state,
// the rest also yield the processor.
const (
	hashAwaitSpins     = 256
	hashAwaitBusySpins = 64
)

// awaitHash waits, bounded, for another goroutine's claimed hash
// computation to publish.
func (tx *Transaction) awaitHash() (types.Hash, bool) {
	for i := 0; i < hashAwaitSpins; i++ {
		if tx.hashState.Load() == hashReady {
			return tx.hashVal, true
		}
		if i >= hashAwaitBusySpins {
			runtime.Gosched()
		}
	}
	return types.Hash{}, false
}

func (tx *Transaction) computeHash() types.Hash {
	if p := tx.enc.Load(); p != nil && len(*p) > 0 && hashFromEncoding(tx.Type()) {
		// The cached consensus encoding (kept by the wire decoder, or filled by
		// the first encode) IS what the field hash re-derives: keccak of the
		// legacy RLP list, or of type || RLP payload. The decoder rejects
		// non-canonical RLP, so the bytes equal a fresh encode. Re-encoding
		// was half of every transaction-hash computation on a follower
		// (appendLegacyTxRLP 4.0 s of 7.9 s in a 25 s profile).
		// A transfer's encoding (~105-110 bytes) fits one Keccak rate
		// block: one permutation, no pooled sponge (N42_KECCAK_ONEBLOCK).
		return crypto.Keccak256HashOne(*p)
	}
	return tx.inner.hash()
}

// States of Transaction.hashState.
const (
	hashNone uint32 = iota
	hashWriting
	hashReady
)

// hashFromEncoding lists the transaction types whose hash is exactly keccak
// of their cached consensus encoding. Blob transactions are excluded: their
// network encoding can carry the sidecar, which the hash does not cover.
func hashFromEncoding(txType uint8) bool {
	switch txType {
	case LegacyTxType, AccessListTxType, DynamicFeeTxType:
		return true
	}
	return false
}

// BlobHashes returns the blob hashes for EIP-4844 blob transactions.
func (tx *Transaction) BlobHashes() []types.Hash {
	if blobTx, ok := tx.inner.(*BlobTx); ok {
		return blobTx.BlobHashes
	}
	return nil
}

// WithBlobTxSidecar returns a copy of a blob transaction that carries
// sidecar in place of its own, with the same hash, sender and arrival time.
// The receiver is not modified, so readers holding it are unaffected. Any
// other transaction is returned as is.
func (tx *Transaction) WithBlobTxSidecar(sidecar *BlobTxSidecar) *Transaction {
	blobTx, ok := tx.inner.(*BlobTx)
	if !ok {
		return tx
	}
	inner := *blobTx
	inner.Sidecar = sidecar
	cpy := &Transaction{inner: &inner, time: tx.time}
	if tx.hashState.Load() == hashReady {
		cpy.hashVal = tx.hashVal
		cpy.hashState.Store(hashReady)
	}
	if f := tx.from.Load(); f != nil {
		cpy.from.Store(f)
	}
	return cpy
}

// BlobTxSidecar returns the propagation sidecar attached to a blob transaction.
func (tx *Transaction) BlobTxSidecar() *BlobTxSidecar {
	if blobTx, ok := tx.inner.(*BlobTx); ok {
		return blobTx.Sidecar
	}
	return nil
}

// BlobFeeCap returns the blob fee cap for EIP-4844 blob transactions.
func (tx *Transaction) BlobFeeCap() *uint256.Int {
	if blobTx, ok := tx.inner.(*BlobTx); ok {
		return blobTx.BlobFeeCap
	}
	return nil
}

// BlobGas returns the blob gas used by this transaction.
func (tx *Transaction) BlobGas() uint64 {
	if blobTx, ok := tx.inner.(*BlobTx); ok {
		return blobTx.BlobGas()
	}
	return 0
}

func (tx *Transaction) GasFeeCapCmp(other *Transaction) int {
	return tx.inner.gasFeeCap().Cmp(other.inner.gasFeeCap())
}

func (tx *Transaction) GasTipCapCmp(other *Transaction) int {
	return tx.inner.gasTipCap().Cmp(other.inner.gasTipCap())
}

func (tx *Transaction) GasFeeCapIntCmp(other *uint256.Int) int {
	return tx.inner.gasFeeCap().Cmp(other)
}

func (tx *Transaction) GasTipCapIntCmp(other *uint256.Int) int {
	return tx.inner.gasTipCap().Cmp(other)
}

// EffectiveGasTip returns the effective miner gasTipCap for the given base fee.
// Returns both the value and ErrGasFeeCapTooLow if the fee cap is below base fee.
func (tx *Transaction) EffectiveGasTip(baseFee *uint256.Int) (*uint256.Int, error) {
	if baseFee == nil {
		return tx.GasTipCap(), nil
	}
	var err error
	gasFeeCap := tx.GasFeeCap()
	if gasFeeCap.Cmp(baseFee) == -1 {
		err = ErrGasFeeCapTooLow
	}
	return uint256Min(tx.GasTipCap(), new(uint256.Int).Sub(gasFeeCap, baseFee)), err
}

func (tx *Transaction) EffectiveGasTipValue(baseFee *uint256.Int) *uint256.Int {
	effectiveTip, _ := tx.EffectiveGasTip(baseFee)
	return effectiveTip
}

// effectiveGasTipInto writes the effective tip into dst instead of returning a
// fresh uint256, so the comparison paths below can keep it on the stack.
//
// Same arithmetic as EffectiveGasTip, wrap included: when gasFeeCap < baseFee
// the subtraction underflows to a huge value and the min then selects
// gasTipCap, which is the branch ErrGasFeeCapTooLow flags. Callers that need
// the error keep using EffectiveGasTip.
func (tx *Transaction) effectiveGasTipInto(dst *uint256.Int, baseFee *uint256.Int) {
	gasFeeCap := tx.GasFeeCap()
	dst.Sub(gasFeeCap, baseFee)
	if tipCap := tx.GasTipCap(); tipCap.Cmp(dst) < 0 {
		dst.Set(tipCap)
	}
}

// EffectiveGasTipCmp orders two transactions by effective tip.
//
// This is the txpool's priced-heap comparator, so it runs O(n log n) times per
// eviction on a pool holding hundreds of thousands of transactions. Returning
// the tips through EffectiveGasTipValue allocated two uint256 per comparison:
// on the 480M rig that was 162 million allocations, 8.5% of every object the
// node allocated, all of it from here. The two locals below do not escape.
func (tx *Transaction) EffectiveGasTipCmp(other *Transaction, baseFee *uint256.Int) int {
	if baseFee == nil {
		return tx.GasTipCapCmp(other)
	}
	var a, b uint256.Int
	tx.effectiveGasTipInto(&a, baseFee)
	other.effectiveGasTipInto(&b, baseFee)
	return a.Cmp(&b)
}

func (tx *Transaction) EffectiveGasTipIntCmp(other *uint256.Int, baseFee *uint256.Int) int {
	if baseFee == nil {
		return tx.GasTipCapIntCmp(other)
	}
	var a uint256.Int
	tx.effectiveGasTipInto(&a, baseFee)
	return a.Cmp(other)
}

func uint256Min(x, y *uint256.Int) *uint256.Int {
	if x.Cmp(y) == 1 {
		return y
	}
	return x
}

func isProtectedV(V *big.Int) bool {
	if V.BitLen() <= 8 {
		v := V.Uint64()
		return v != 27 && v != 28 && v != 1 && v != 0
	}
	return true
}

// Protected reports whether the transaction is replay-protected.
func (tx *Transaction) Protected() bool {
	switch inner := tx.inner.(type) {
	case *LegacyTx:
		v := inner.V.ToBig()
		return v != nil && isProtectedV(v)
	default:
		return true
	}
}

// WithSignature returns a new transaction with the given signature.
// The signature must be in [R || S || V] format where V is 0 or 1.
func (tx *Transaction) WithSignature(signer Signer, sig []byte) (*Transaction, error) {
	r, s, v, err := signer.SignatureValues(tx, sig)
	if err != nil {
		return nil, err
	}
	cpy := tx.inner.copy()

	var chainID *uint256.Int
	if signer.ChainID() != nil {
		chainID, _ = uint256.FromBig(signer.ChainID())
	}

	v1, _ := uint256.FromBig(v)
	r1, _ := uint256.FromBig(r)
	s1, _ := uint256.FromBig(s)
	cpy.setSignatureValues(chainID, v1, r1, s1)
	return &Transaction{inner: cpy, time: tx.time}, nil
}

func copyAddressPtr(a *types.Address) *types.Address {
	if a == nil {
		return nil
	}
	cpy := *a
	return &cpy
}
