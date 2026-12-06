// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package lcproof

import (
	"bytes"
	"fmt"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/rlp"
)

// SigningRecord is the phone's durable per-(chain_id, G) record (spec 5.3):
// the hash signed at each height above SignedFloor.
type SigningRecord struct {
	SignedFloor uint64
	Signed      map[uint64]types.Hash
}

// Packet is what a phone receives for block H. The receipts root is not part
// of it: the phone computes that itself by re-executing the transactions the
// VerifiedBlock hands back, and passes it to FinishSigning.
type Packet struct {
	HeaderH   []byte     // RLP of header H
	BlockHash types.Hash // the packet's block hash
	Proof     []byte     // LightClientProofV1 whose target must be H+1
	// Transactions are block H's transactions, each as its canonical
	// EIP-2718 bytes (legacy RLP or typed envelope), in block order.
	Transactions [][]byte
}

// rawTxList is a DerivableList over canonical EIP-2718 transaction bytes.
type rawTxList [][]byte

func (l rawTxList) Len() int                             { return len(l) }
func (l rawTxList) EncodeIndex(i int, buf *bytes.Buffer) { buf.Write(l[i]) }

// minTxBytes: DeriveShaErigon is not the standard ordered trie for an element
// that is empty or a single byte >= 0x80 (it hashes those as the bare byte, so
// [0x80], [0xc0] and [0xff] collide). A real transaction is never shorter than
// two bytes; anything shorter is refused before hashing.
const minTxBytes = 2

// TransactionsRoot is the Ethereum ordered-trie root of txs (canonical
// EIP-2718 bytes), the value header.transactionsRoot commits to; an empty
// list has the empty-trie root. The caller must have refused elements shorter
// than two bytes (see PreparePhoneSigning); TransactionsRoot does not.
func TransactionsRoot(txs [][]byte) types.Hash {
	return hash.DeriveShaErigon(rawTxList(txs))
}

func phoneFail(format string, args ...any) *Error {
	return &Error{Tag: TagPhone, Reason: fmt.Sprintf(format, args...)}
}

// VerifiedBlock is the outcome of PreparePhoneSigning: block H is final
// (spec 5.1) and Transactions() is the only list the phone may execute, every
// entry bound to header(H).transactionsRoot (5.2). It is opaque; the phone
// re-executes Transactions() in order, then calls FinishSigning with the
// receipts root it computed.
type VerifiedBlock struct {
	header       *block.Header
	hash         types.Hash
	number       uint64
	receiptsRoot types.Hash // header(H+1).receiptsRoot
	txs          []*transaction.Transaction
	raw          [][]byte
}

// Number is header H's number.
func (v *VerifiedBlock) Number() uint64 { return v.number }

// Hash is keccak256(RLP(header H)).
func (v *VerifiedBlock) Hash() types.Hash { return v.hash }

// Header returns a copy of header H.
func (v *VerifiedBlock) Header() *block.Header { return block.CopyHeader(v.header) }

// Transactions are the decoded transactions of H, in block order: the only
// list the phone may execute. The slice is a copy; the transactions are shared.
func (v *VerifiedBlock) Transactions() []*transaction.Transaction {
	return append([]*transaction.Transaction(nil), v.txs...)
}

// RawTransactions are the canonical EIP-2718 bytes of Transactions(), copied.
func (v *VerifiedBlock) RawTransactions() [][]byte {
	out := make([][]byte, len(v.raw))
	for i, r := range v.raw {
		out[i] = append([]byte(nil), r...)
	}
	return out
}

func checkEquivocation(rec *SigningRecord, h uint64, hashH types.Hash) *Error {
	if h <= rec.SignedFloor {
		return phoneFail("height %d is at or below signed_floor %d", h, rec.SignedFloor)
	}
	if prev, ok := rec.Signed[h]; ok && prev != hashH {
		return phoneFail("height %d was signed with another hash", h)
	}
	return nil
}

// PreparePhoneSigning applies spec section 5 up to, and not including,
// re-execution: finality of H+1 and linkage (5.1), the transactions root and
// per-transaction decoding (5.2), and an early refusal against the signing
// record (5.3, nothing is recorded here). On success the phone executes
// exactly VerifiedBlock.Transactions() and calls FinishSigning.
func PreparePhoneSigning(pins *Pins, pkt Packet, rec *SigningRecord) (*VerifiedBlock, error) {
	if pins == nil || pins.set == nil {
		return nil, fail(TagFormat, "nil pins")
	}
	if rec == nil {
		return nil, phoneFail("nil signing record")
	}
	// 5.1 finality first: the target is H+1, number taken from header H.
	hdrH := new(block.Header)
	if err := rlp.DecodeBytes(pkt.HeaderH, hdrH); err != nil || hdrH.Number == nil {
		return nil, phoneFail("header H does not decode: %v", err)
	}
	h := hdrH.Number.Uint64()
	v, err := Verify(pkt.Proof, pins)
	if err != nil {
		return nil, fmt.Errorf("phone: proof refused: %w", err)
	}
	target := v.Headers[len(v.Headers)-1]
	if target.Number != h+1 {
		return nil, phoneFail("the proof's target is block %d, not H+1 = %d", target.Number, h+1)
	}
	hashH := crypto.Keccak256Hash(pkt.HeaderH)
	if target.Header.ParentHash != hashH || target.Header.ParentHash != pkt.BlockHash {
		return nil, phoneFail("header(H+1).parentHash is not the packet's block hash and keccak256(RLP(header H))")
	}
	// 5.2 before re-execution: the packet's transactions, as canonical
	// EIP-2718 bytes, must reproduce header(H).transactionsRoot, and each
	// must decode from those bytes.
	for i, raw := range pkt.Transactions {
		if len(raw) < minTxBytes {
			return nil, phoneFail("tx_root: transaction %d is %d bytes, shorter than any EIP-2718 transaction", i, len(raw))
		}
	}
	if TransactionsRoot(pkt.Transactions) != hdrH.TxHash {
		return nil, phoneFail("tx_root: the recomputed transactions root is not header(H).transactionsRoot")
	}
	raws := make([][]byte, len(pkt.Transactions))
	txs := make([]*transaction.Transaction, len(pkt.Transactions))
	for i, raw := range pkt.Transactions {
		tx, err := transaction.DecodeEthereumTransaction(raw)
		if err != nil {
			return nil, phoneFail("tx_root: transaction %d does not decode from its EIP-2718 bytes: %v", i, err)
		}
		txs[i] = tx
		raws[i] = append([]byte(nil), raw...)
	}
	// 5.3 early refusal; FinishSigning checks again before recording.
	if e := checkEquivocation(rec, h, hashH); e != nil {
		return nil, e
	}
	return &VerifiedBlock{
		header: hdrH, hash: hashH, number: h,
		receiptsRoot: target.Header.ReceiptHash, txs: txs, raw: raws,
	}, nil
}

// FinishSigning is the last step before the signature leaves the device: the
// root the phone computed by re-executing Transactions() must equal
// header(H+1).receiptsRoot (5.2), and (height, hash) must not equivocate
// (5.3). On success it records (height, hash) in rec; the caller makes rec
// durable before releasing the signature. On any error nothing is recorded.
func (v *VerifiedBlock) FinishSigning(computedReceiptsRoot types.Hash, rec *SigningRecord) error {
	if rec == nil {
		return phoneFail("nil signing record")
	}
	if computedReceiptsRoot != v.receiptsRoot {
		return phoneFail("receipts_root: the computed receipts root is not header(H+1).receiptsRoot")
	}
	if e := checkEquivocation(rec, v.number, v.hash); e != nil {
		return e
	}
	if rec.Signed == nil {
		rec.Signed = map[uint64]types.Hash{}
	}
	rec.Signed[v.number] = v.hash
	return nil
}
