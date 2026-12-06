// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package lcproof

import (
	"bytes"
	"errors"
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

// Packet is what a phone receives for block H.
type Packet struct {
	HeaderH      []byte     // RLP of header H
	BlockHash    types.Hash // the packet's block hash
	Proof        []byte     // LightClientProofV1 whose target must be H+1
	ReceiptsRoot types.Hash // the receipts root the phone computed by re-executing H
	// Transactions are block H's transactions, each as its canonical
	// EIP-2718 bytes (legacy RLP or typed envelope), in block order.
	Transactions [][]byte
}

// rawTxList is a DerivableList over canonical EIP-2718 transaction bytes.
type rawTxList [][]byte

func (l rawTxList) Len() int                             { return len(l) }
func (l rawTxList) EncodeIndex(i int, buf *bytes.Buffer) { buf.Write(l[i]) }

// TransactionsRoot is the Ethereum ordered-trie root of txs (canonical
// EIP-2718 bytes), the value header.transactionsRoot commits to; an empty
// list has the empty-trie root.
func TransactionsRoot(txs [][]byte) types.Hash {
	return hash.DeriveShaErigon(rawTxList(txs))
}

// CheckPhoneSigning applies spec section 5, rules 1 to 3, in order, and
// returns nil when the phone may sign. It is a pure function: re-execution of
// H is the caller's, its result arrives as Packet.ReceiptsRoot. On success the
// caller records the height and hash durably before releasing the signature.
func CheckPhoneSigning(pins *Pins, pkt Packet, rec *SigningRecord) error {
	// 5.1 finality first: the target is H+1, number taken from header H.
	hdrH := new(block.Header)
	if err := rlp.DecodeBytes(pkt.HeaderH, hdrH); err != nil || hdrH.Number == nil {
		return fmt.Errorf("phone: header H does not decode: %v", err)
	}
	h := hdrH.Number.Uint64()
	v, err := Verify(pkt.Proof, pins)
	if err != nil {
		return fmt.Errorf("phone: proof refused: %w", err)
	}
	target := v.Headers[len(v.Headers)-1]
	if target.Number != h+1 {
		return fmt.Errorf("phone: the proof's target is block %d, not H+1 = %d", target.Number, h+1)
	}
	hashH := crypto.Keccak256Hash(pkt.HeaderH)
	if target.Header.ParentHash != hashH || target.Header.ParentHash != pkt.BlockHash {
		return errors.New("phone: header(H+1).parentHash is not the packet's block hash and keccak256(RLP(header H))")
	}
	// 5.2 before re-execution: the packet's transactions, as canonical
	// EIP-2718 bytes, must reproduce header(H).transactionsRoot, and each
	// must decode from those bytes.
	if TransactionsRoot(pkt.Transactions) != hdrH.TxHash {
		return errors.New("phone: tx_root: the recomputed transactions root is not header(H).transactionsRoot")
	}
	for i, raw := range pkt.Transactions {
		if _, err := transaction.DecodeEthereumTransaction(raw); err != nil {
			return fmt.Errorf("phone: tx_root: transaction %d does not decode from its EIP-2718 bytes: %w", i, err)
		}
	}
	// 5.2 the computed receipts root must equal header(H+1).receiptsRoot.
	if pkt.ReceiptsRoot != target.Header.ReceiptHash {
		return errors.New("phone: the computed receipts root is not header(H+1).receiptsRoot")
	}
	// 5.3 no equivocation.
	if h <= rec.SignedFloor {
		return fmt.Errorf("phone: height %d is at or below signed_floor %d", h, rec.SignedFloor)
	}
	if prev, ok := rec.Signed[h]; ok && prev != hashH {
		return fmt.Errorf("phone: height %d was signed with another hash", h)
	}
	return nil
}
