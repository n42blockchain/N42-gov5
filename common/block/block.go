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
// N42 Block type and the auxiliary Verify consensus record. Block
// pairs a Header with a Body and caches hash + rlp size via
// sync/atomic.Value, alongside ReceiveAt/ReceivedFrom metadata used
// by the sync layer. Verify holds a validator's Address + PublicKey
// and its ToProtoMessage / FromProtoMessage convert between the
// in-memory form and proto/types_pb.Verifier for P2P gossip.

package block

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/holiman/uint256"
	"google.golang.org/protobuf/proto"

	"github.com/n42blockchain/N42/lib/rlp"

	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/common/utils"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/proto/types_pb"
)

type Block struct {
	header *Header
	body   *Body

	hash atomic.Value
	size atomic.Value

	ReceiveAt    time.Time
	ReceivedFrom interface{}

	// decodeReused/decodeDecoded (S32): how many of this block's own
	// transactions were reused from the pool vs freshly decoded by
	// DecodeRLPReusePool. Zero value (both 0) for a block decoded any other
	// way -- callers should not treat "0, 0" as "every tx was reused".
	// Written once, before the block is ever shared, by the decoder alone.
	decodeReused, decodeDecoded int

	// Import-timing stamps (S39, docs/QS_BLOCK_TIME_BUDGET.md 6dr): unix-ms
	// stamps for named hand-off points on a follower's block-push receive
	// path. See block_import_stamps.go for the setters/getter and which
	// package writes each one. Zero value for a block that never passes
	// through a given hand-off, or when the writer's own N42_CONTENTION_DIAG
	// is off.
	rxEndTMs, decStartTMs, decEndTMs, chkStartTMs, chkEndTMs, qTMs, insDispatchTMs, insStartTMs int64
}

// DecodeReuseStats reports how many of this block's transactions were
// reused from the pool vs freshly decoded, when it was decoded via
// DecodeRLPReusePool (S32, N42_BLOCK_DECODE_REUSE_POOL). Both zero for a
// block decoded any other way.
func (b *Block) DecodeReuseStats() (reused, decoded int) {
	return b.decodeReused, b.decodeDecoded
}

type Verify struct {
	Address   types.Address
	PublicKey types.PublicKey
}

func (v *Verify) ToProtoMessage() proto.Message {
	return &types_pb.Verifier{
		Address:   utils.ConvertAddressToH160(v.Address),
		PublicKey: utils.ConvertPublicKeyToH384(v.PublicKey),
	}
}

func (v *Verify) FromProtoMessage(pbVerifier *types_pb.Verifier) *Verify {
	v.Address = utils.ConvertH160toAddress(pbVerifier.Address)
	v.PublicKey = utils.ConvertH384ToPublicKey(pbVerifier.PublicKey)
	return v
}

type Reward struct {
	Address types.Address
	Amount  *uint256.Int
}

type Rewards []*Reward

func (r Rewards) Len() int {
	return len(r)
}

func (r Rewards) Less(i, j int) bool {
	return strings.Compare(r[i].Address.String(), r[j].Address.String()) > 0
}

func (r Rewards) Swap(i, j int) {
	r[i], r[j] = r[j], r[i]
}

// EncodeIndex implements DerivableList for computing withdrawalsRoot via DeriveSha.
// Encoding: RLP([address(20B), amount(big.Int)])
func (r Rewards) EncodeIndex(i int, w *bytes.Buffer) {
	rlp.Encode(w, []interface{}{r[i].Address, r[i].Amount.ToBig()})
}

func (r *Reward) ToProtoMessage() proto.Message {
	return &types_pb.Reward{
		Address: utils.ConvertAddressToH160(r.Address),
		Amount:  utils.ConvertUint256IntToH256(r.Amount),
	}
}

func (r *Reward) FromProtoMessage(pbReward *types_pb.Reward) *Reward {
	r.Address = utils.ConvertH160toAddress(pbReward.Address)
	r.Amount = utils.ConvertH256ToUint256Int(pbReward.Amount)
	return r
}

func (b *Block) Transactions() []*transaction.Transaction {
	if b.body != nil {
		return b.body.Transactions()
	}
	return nil
}

func (b *Block) StateRoot() types.Hash {
	return b.header.Root
}

func (b *Block) Hash() types.Hash {
	return b.header.Hash()
}

// Marshal encodes the block as ETH-standard RLP (the same wire form as
// EncodeRLP / the consensus block hash), NOT protobuf. This keeps proto-external
// header fields — including the EIP-7928 BlockAccessListHash — intact and drops a
// proto dependency; the schema-limited types_pb.Block form is only retained via
// ToProtoMessage for the legacy direct-push / download paths.
func (b *Block) Marshal() ([]byte, error) {
	return rlp.EncodeToBytes(b)
}

// Unmarshal decodes an ETH-standard RLP block produced by Marshal / EncodeRLP.
func (b *Block) Unmarshal(data []byte) error {
	return rlp.DecodeBytes(data, b)
}

// blockRLP is the ETH-standard RLP wire form of a Block: the header, each
// transaction as EIP-2718 raw bytes (legacy RLP or typed envelope), and N42's
// verifiers/rewards/zkproof. This replaces the proto transport encoding. The
// block hash is unaffected — it is keccak(rlp(header)) and the header
// round-trips byte-identically (see header RLP optional tags).
type blockRLP struct {
	Header    *Header
	TxData    [][]byte
	Verifiers []*Verify
	Rewards   []*Reward
	ZkProof   []byte `rlp:"optional"`
	// FrameHashes is set only for a frame-referenced body (P1b); TxData is
	// then empty. Being optional and last, it is absent from every ordinary
	// block's encoding, which therefore stays byte-identical.
	FrameHashes []types.Hash `rlp:"optional"`
}

// EncodeRLP implements rlp.Encoder, emitting the ETH-standard wire form.
func (b *Block) EncodeRLP(w io.Writer) error {
	body := b.body
	if body == nil {
		body = &Body{}
	}
	if body.IsFrameBody() {
		// The transactions travel as frames, resolved by hash on arrival.
		return rlp.Encode(w, &blockRLP{
			Header:      b.header,
			TxData:      [][]byte{},
			Verifiers:   body.Verifiers,
			Rewards:     body.Rewards,
			ZkProof:     body.ZkProof,
			FrameHashes: body.FrameHashes,
		})
	}
	txData := make([][]byte, len(body.Txs))
	for i, tx := range body.Txs {
		// The cached consensus encoding (filled at pool admission, at decode,
		// or by the transactions root): the same bytes, without re-encoding
		// 163k transactions for every push of a sealed block.
		enc, err := tx.EthEncoded()
		if err != nil {
			return err
		}
		txData[i] = enc
	}
	return rlp.Encode(w, &blockRLP{
		Header:    b.header,
		TxData:    txData,
		Verifiers: body.Verifiers,
		Rewards:   body.Rewards,
		ZkProof:   body.ZkProof,
	})
}

// DecodeRLP implements rlp.Decoder.
func (b *Block) DecodeRLP(s *rlp.Stream) error {
	var dec blockRLP
	if err := s.Decode(&dec); err != nil {
		return err
	}
	if len(dec.FrameHashes) > 0 && len(dec.TxData) > 0 {
		return errors.New("block: frame body must not carry transactions")
	}
	txs, err := decodeBlockTxs(dec.TxData)
	if err != nil {
		return err
	}
	if len(dec.FrameHashes) > 0 {
		// Unresolved until the importer fills Txs from its frames.
		txs = nil
	}
	b.header = dec.Header
	b.body = &Body{Txs: txs, Verifiers: dec.Verifiers, Rewards: dec.Rewards, ZkProof: dec.ZkProof, FrameHashes: dec.FrameHashes}
	b.hash = atomic.Value{}
	b.size = atomic.Value{}
	return nil
}

func NewBlock(h IHeader, txs []*transaction.Transaction) IBlock {
	return &Block{
		header:    CopyHeader(h.(*Header)),
		body:      &Body{Txs: txs},
		ReceiveAt: time.Now(),
	}
}

func NewBlockFromReceipt(h IHeader, txs []*transaction.Transaction, _ []IHeader, receipts []*Receipt, reward []*Reward) IBlock {
	block := &Block{
		header:    CopyHeader(h.(*Header)),
		body:      &Body{Txs: txs, Rewards: CopyReward(reward)},
		ReceiveAt: time.Now(),
	}

	// Under deferred execution the bloom and the receipts root in this header
	// are the parent's, stamped by the builder; this block's own are stored
	// with its execution result and appear in the next header.
	if !DeferredAt(block.header.Time) {
		block.header.Bloom = CreateBloom(receipts)
		block.header.ReceiptHash = hash.DeriveSha(Receipts(receipts))
	}
	if r := block.header.frameTxRoot; r != nil {
		block.header.TxHash = *r
	} else {
		block.header.TxHash = TxRootAt(txs, block.header.Time)
	}

	return block
}

// NewFrameBlockFromReceipt is NewBlockFromReceipt for a frame-referenced
// body: txs are the transactions decoded from the frames named by
// frameHashes, in order, and the header's TxHash is FrameTxRoot(frameHashes)
// instead of a root over the transactions.
func NewFrameBlockFromReceipt(h IHeader, frameHashes []types.Hash, txs []*transaction.Transaction, receipts []*Receipt, reward []*Reward) IBlock {
	blk := &Block{
		header: CopyHeader(h.(*Header)),
		body: &Body{
			Txs:         txs,
			Rewards:     CopyReward(reward),
			FrameHashes: append([]types.Hash(nil), frameHashes...),
		},
		ReceiveAt: time.Now(),
	}
	if !DeferredAt(blk.header.Time) {
		blk.header.Bloom = CreateBloom(receipts)
		blk.header.ReceiptHash = hash.DeriveSha(Receipts(receipts))
	}
	blk.header.TxHash = FrameTxRoot(frameHashes)
	return blk
}

// NewLaggedBlock assembles a block a leader proposes without executing it
// (deferred depth k > 1): the header already carries its lagged execution
// fields. With frames it is a frame block (TxHash = FrameTxRoot, the
// transactions resolved from the frames when it executes); with none it is
// an ordinary empty block (TxHash = TxRootAt of no transactions), exactly as
// the executing build assembles an empty block and as every verifier reads
// it: a body without frame hashes is not a frame body (Body.IsFrameBody,
// BodyTxRoot). S92: the lag build stamped FrameTxRoot of zero frames
// (keccak of nothing) and every follower rejected the empty block.
func NewLaggedBlock(h *Header, frameHashes []types.Hash, frameData [][]byte) *Block {
	if len(frameHashes) == 0 {
		hc := CopyHeader(h)
		hc.frameTxRoot = nil
		return NewBlockFromReceipt(hc, nil, nil, nil, nil).(*Block)
	}
	b := NewFrameBlockFromReceipt(h, frameHashes, nil, nil, nil).(*Block)
	b.body.FrameData = frameData
	return b
}

// FrameTxRoot is the transactions root of a frame-referenced body:
// keccak256 over the concatenated 32-byte frame hashes, in body order. A
// frame hash commits to every byte of its frame (header and payload), so
// this binds the block to exactly the transactions the frames hold.
func FrameTxRoot(frameHashes []types.Hash) types.Hash {
	buf := make([]byte, 0, len(frameHashes)*types.HashLength)
	for _, h := range frameHashes {
		buf = append(buf, h[:]...)
	}
	return crypto.Keccak256Hash(buf)
}

// BodyTxRoot is the transactions root a header must carry for body at
// blockTime: FrameTxRoot for a frame body, TxRootAt otherwise.
func BodyTxRoot(body *Body, blockTime uint64) types.Hash {
	if body.IsFrameBody() {
		return FrameTxRoot(body.FrameHashes)
	}
	return TxRootAt(body.Txs, blockTime)
}

// UseEthereumTxRoot, when true, computes the block transactions root with the
// Ethereum-standard MPT trie root over EIP-2718 raw transactions
// (DeriveShaErigon + EthTransactions) instead of N42's native keccak-concat over
// proto bytes (DeriveSha + Transactions). Set once at startup from the chain
// config: mainnet_qmdb uses ETH RLP; legacy native chains (e.g. n42 mainnet)
// keep the proto encoding so their historical block hashes stay continuous.
// Changing it changes TxHash and therefore the block hash, so it must be paired
// with a chain reset.
//
// INVARIANT: process-global, set by plain assignment with no synchronization. It
// is safe only because there is exactly one chain (one setter) per process — the
// node sets it in NewBlockChain, the replay CLI in NewEngineV2. Running two
// chains with different schemes in one process (or a test exercising both) would
// race and corrupt this flag; that setup must instead carry the decision on the
// chain/engine and thread it into TxRoot.
var UseEthereumTxRoot bool

// TxRoot computes a block's transactions root, honoring UseEthereumTxRoot. It is
// the single definition shared by block production, replay and validation so
// they always agree on the canonical TxHash.
func TxRoot(txs []*transaction.Transaction) types.Hash {
	if UseEthereumTxRoot {
		return hash.DeriveShaErigon(transaction.EthTransactions(txs))
	}
	return hash.DeriveSha(transaction.Transactions(txs))
}

// DeferredExecutionTime is the chain's deferredExecutionTime, set at startup
// like UseEthereumTxRoot (same process-global invariant). Zero = never.
// From it, a header's Root, ReceiptHash, Bloom and GasUsed are the parent's
// executed values and the assembly must leave what the builder stamped.
var DeferredExecutionTime uint64

// DeferredAt reports whether a block at blockTime is under deferred
// execution.
func DeferredAt(blockTime uint64) bool {
	return DeferredExecutionTime != 0 && blockTime >= DeferredExecutionTime
}

// TxRootBlake3Time is the chain's txRootBlake3Time, set at startup like
// UseEthereumTxRoot (same process-global invariant). Zero = never.
var TxRootBlake3Time uint64

// TxRootAt computes the transactions root for a block at blockTime: the
// BLAKE3 binary root (hash.Blake3BinaryRoot over the consensus encodings)
// from TxRootBlake3Time on, TxRoot's rule before it. Block production and
// validation must both use it so the fork is applied on both sides.
func TxRootAt(txs []*transaction.Transaction, blockTime uint64) types.Hash {
	if TxRootBlake3Time != 0 && blockTime >= TxRootBlake3Time {
		if UseEthereumTxRoot {
			return hash.Blake3BinaryRoot(transaction.EthTransactions(txs))
		}
		return hash.Blake3BinaryRoot(transaction.Transactions(txs))
	}
	return TxRoot(txs)
}

func (b *Block) Header() IHeader {
	return CopyHeader(b.header)
}

func (b *Block) Body() IBody {
	return b.body
}

func (b *Block) Number64() *uint256.Int {
	return b.header.Number
}

func (b *Block) BaseFee64() *uint256.Int {
	return b.header.BaseFee
}

func (b *Block) Difficulty() *uint256.Int {
	return b.header.Difficulty
}

func (b *Block) Time() uint64 {
	return b.header.Time
}

func (b *Block) GasLimit() uint64 {
	return b.header.GasLimit
}

func (b *Block) GasUsed() uint64 {
	return b.header.GasUsed
}

func (b *Block) Nonce() uint64 {
	return b.header.Nonce.Uint64()
}

func (b *Block) Coinbase() types.Address {
	return b.header.Coinbase
}

func (b *Block) ParentHash() types.Hash {
	return b.header.ParentHash
}

func (b *Block) TxHash() types.Hash {
	return b.header.TxHash
}

func (b *Block) WithSeal(header IHeader) *Block {
	b.header = CopyHeader(header.(*Header))
	b.size = atomic.Value{}
	return b
}

// EncodedSize returns the length of the block's RLP encoding (EncodeRLP),
// computed once and cached like geth's Block.Size: eth_getBlockBy* reports it
// on every call and re-encoding a 1k-transaction block each time is waste.
func (b *Block) EncodedSize() (uint64, error) {
	if size, ok := b.size.Load().(uint64); ok {
		return size, nil
	}
	enc, err := rlp.EncodeToBytes(b)
	if err != nil {
		return 0, err
	}
	size := uint64(len(enc))
	b.size.Store(size)
	return size, nil
}

func (b *Block) Transaction(hash types.Hash) *transaction.Transaction {
	return nil
}

func (b *Block) ToProtoMessage() proto.Message {
	return &types_pb.Block{
		Header: b.header.ToProtoMessage().(*types_pb.Header),
		Body:   b.body.ToProtoMessage().(*types_pb.Body),
	}
}

func (b *Block) FromProtoMessage(message proto.Message) error {
	pBlock, ok := message.(*types_pb.Block)
	if !ok {
		return fmt.Errorf("type conversion failure")
	}

	var header Header
	if err := header.FromProtoMessage(pBlock.Header); err != nil {
		return err
	}

	var body Body
	if err := body.FromProtoMessage(pBlock.Body); err != nil {
		return err
	}

	b.header = &header
	b.body = &body
	b.size = atomic.Value{}
	b.ReceiveAt = time.Now()
	return nil
}

func (b *Block) SendersToTxs(senders []types.Address) {
	// Sender assignment is handled during transaction deserialization,
	// this method is kept for interface compatibility.
}

func (b *Block) Uncles() []*Header {
	return nil
}

// parallelTxDecodeMin is the transaction count from which a block's
// transactions are decoded across goroutines.
const parallelTxDecodeMin = 2048

// decodeBlockTxs decodes a block's transaction encodings, across goroutines
// for a large block (a follower decoded 163k transactions on the stream
// goroutine before its import could start: ~110 ms a block). The error, if
// any, is the one of the lowest failing index, as the serial loop reported.
func decodeBlockTxs(data [][]byte) ([]*transaction.Transaction, error) {
	txs := make([]*transaction.Transaction, len(data))
	workers := runtime.GOMAXPROCS(0)
	if workers > 16 {
		workers = 16
	}
	if len(data) < parallelTxDecodeMin || workers < 2 {
		for i, enc := range data {
			tx, err := transaction.DecodeEthereumTransaction(enc)
			if err != nil {
				return nil, err
			}
			txs[i] = tx
		}
		return txs, nil
	}
	chunk := (len(data) + workers - 1) / workers
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		errAt = -1
		first error
	)
	for w := 0; w < workers; w++ {
		lo, hi := w*chunk, (w+1)*chunk
		if hi > len(data) {
			hi = len(data)
		}
		if lo >= hi {
			break
		}
		wg.Add(1)
		go func(lo, hi int) {
			defer wg.Done()
			for i := lo; i < hi; i++ {
				tx, err := transaction.DecodeEthereumTransaction(data[i])
				if err != nil {
					mu.Lock()
					if errAt < 0 || i < errAt {
						errAt, first = i, err
					}
					mu.Unlock()
					return
				}
				txs[i] = tx
			}
		}(lo, hi)
	}
	wg.Wait()
	if first != nil {
		return nil, first
	}
	return txs, nil
}
