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
// N42 block Header and BlockNonce. Fields 1-21 match Ethereum Pectra
// exactly (same RLP / JSON wire format); N42-specific extensions
// (LtHashRoot, tree roots, BLS signatures) live inside Extra. Also
// defines BlockNonce (8-byte nonce) with Encode/Decode and
// hexutil-backed MarshalText / UnmarshalText for JSON-RPC output.

package block

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/holiman/uint256"
	"google.golang.org/protobuf/proto"

	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/common/utils"
	"github.com/n42blockchain/N42/proto/types_pb"
)

type BlockNonce [8]byte

func EncodeNonce(i uint64) BlockNonce {
	var n BlockNonce
	binary.BigEndian.PutUint64(n[:], i)
	return n
}

func (n BlockNonce) Uint64() uint64 {
	return binary.BigEndian.Uint64(n[:])
}

func (n BlockNonce) MarshalText() ([]byte, error) {
	return hexutil.Bytes(n[:]).MarshalText()
}

func (n *BlockNonce) UnmarshalText(input []byte) error {
	return hexutil.UnmarshalFixedText("BlockNonce", input, n[:])
}

// Header represents a block header in the N42 blockchain.
// Fields 1-21 are 100% Ethereum Pectra compatible (same RLP/JSON wire format).
// N42 extensions (LtHashRoot, tree roots, BLS signatures) are encoded in Extra.
type Header struct {
	// --- Standard Ethereum fields (1-15, EL genesis) ---
	ParentHash  types.Hash    `json:"parentHash"       gencodec:"required"` // 1
	UncleHash   types.Hash    `json:"sha3Uncles"       gencodec:"required"` // 2  NEW: always emptyUncleHash post-merge
	Coinbase    types.Address `json:"miner"`                                // 3
	Root        types.Hash    `json:"stateRoot"        gencodec:"required"` // 4  MPT root (standard), BMT/JMT in Extra
	TxHash      types.Hash    `json:"transactionsRoot" gencodec:"required"` // 5
	ReceiptHash types.Hash    `json:"receiptsRoot"     gencodec:"required"` // 6
	Bloom       Bloom         `json:"logsBloom"        gencodec:"required"` // 7
	Difficulty  *uint256.Int  `json:"difficulty"       gencodec:"required"` // 8  always 0 post-merge
	Number      *uint256.Int  `json:"number"           gencodec:"required"` // 9
	GasLimit    uint64        `json:"gasLimit"         gencodec:"required"` // 10
	GasUsed     uint64        `json:"gasUsed"          gencodec:"required"` // 11
	Time        uint64        `json:"timestamp"        gencodec:"required"` // 12
	Extra       []byte        `json:"extraData"        gencodec:"required"` // 13 vanity (32B), ETH standard
	MixDigest   types.Hash    `json:"mixHash"`                              // 14 prevRandao post-merge
	Nonce       BlockNonce    `json:"nonce"`                                // 15 always 0 post-merge

	// --- EIP-1559 (London) ---
	BaseFee *uint256.Int `json:"baseFeePerGas" rlp:"optional,nilString"` // 16

	// --- EIP-4895 (Shanghai) ---
	WithdrawalsHash *types.Hash `json:"withdrawalsRoot,omitempty" rlp:"optional,nil"` // 17 NEW

	// --- EIP-4844 (Cancun) ---
	BlobGasUsed      *uint64     `json:"blobGasUsed,omitempty" rlp:"optional,nil"`           // 18 CHANGED: pointer
	ExcessBlobGas    *uint64     `json:"excessBlobGas,omitempty" rlp:"optional,nil"`         // 19 CHANGED: pointer
	ParentBeaconRoot *types.Hash `json:"parentBeaconBlockRoot,omitempty" rlp:"optional,nil"` // 20 NEW

	// --- EIP-7685 (Prague/Pectra) ---
	RequestsHash *types.Hash `json:"requestsRoot,omitempty" rlp:"optional,nil"` // 21 NEW

	// --- EIP-7928 (N42 BAL fork) ---
	// keccak256 of the canonical block access list RLP. Present only when the BAL
	// fork is active; nil otherwise, in which case the rlp:"optional,nil" tag omits
	// it entirely so pre-fork header hashes are byte-identical.
	BlockAccessListHash *types.Hash `json:"blockAccessListHash,omitempty" rlp:"optional,nil"` // 22 NEW

	// --- EIP-7843 (Amsterdam / Glamsterdam) ---
	// The beacon slot of the block, Ethereum's 23rd header field (geth
	// Header.SlotNumber). It owns this RLP position so Amsterdam headers
	// decode and hash exactly as on Ethereum.
	SlotNumber *uint64 `json:"slotNumber,omitempty" rlp:"optional,nil"` // 23 NEW

	// --- N42 native chain: mobile-attestation accumulator anchor (phase 6c) ---
	// The committed mobile-registry BMT root, stamped by the leader when the
	// MobileAnchor fork is active. Present only on the n42 native chain; nil on
	// eth-el (its chainspec never activates the fork), in which case the
	// rlp:"optional,nil" tag omits it so pre-fork / eth-el header hashes are
	// byte-identical.
	//
	// It sat at position 23 until 2026-10-29 and moved behind SlotNumber
	// (EIP-7843 took 23). A header that carries it but no SlotNumber now
	// encodes an empty placeholder at 23, so blocks stamped before the move
	// hash differently under this layout; bases are rebuilt by replay-v2,
	// which does not stamp the root.
	MobileRegistryRoot *types.Hash `json:"mobileRegistryRoot,omitempty" rlp:"optional,nil"` // 24 MOVED

	hash atomic.Value
}

func (h *Header) Number64() *uint256.Int {
	return h.Number
}

func (h *Header) StateRoot() types.Hash {
	return h.Root
}

func (h *Header) BaseFee64() *uint256.Int {
	return h.BaseFee
}

// Hash returns the Keccak256 hash of the RLP-encoded header.
// This matches the standard Ethereum header hash computation.
func (h *Header) Hash() types.Hash {
	if hash := h.hash.Load(); hash != nil {
		return hash.(types.Hash)
	}
	hash := h.rlpHash()
	h.hash.Store(hash)
	return hash
}

// ResetHashCache clears the cached Hash() result. Required after
// mutating any field that contributes to the canonical hash —
// notably ParentHash and Bloom on a header reconstructed from a
// columnar source.
func (h *Header) ResetHashCache() { h.hash = atomic.Value{} }

// SetHash forces Hash() to return v without recomputing. Used by
// columnar readers that store the canonical hash alongside the
// stripped fields (ParentHash, Bloom) — calling SetHash skips the
// reconstruction work entirely. Caller is responsible for ensuring
// v actually equals keccak256(rlp(header)) for the canonical form.
func (h *Header) SetHash(v types.Hash) { h.hash.Store(v) }

// rlpHash computes keccak256(rlp(header)) via the RLP struct codec (the
// rlp:"optional" tags on the post-London fields, in Ethereum Pectra order), so
// the consensus hash is byte-identical to the P2P/gossip wire form
// (Block.EncodeRLP) by construction.
//
// The previous hand-written []interface{} appended each present optional
// contiguously based on its own non-nil check; the struct codec instead emits
// every field up to the last non-zero one, writing an empty-string placeholder
// for any nil gap. The two diverged whenever an earlier optional was nil while a
// later one was set (same header -> two different hashes, plus a decode shift on
// the wire). Routing both the hash and the wire form through one codec
// eliminates that entire divergence class. Equality for the continuous tiers is
// verified in header_rlp_test.go (TestHeaderStructRLPMatchesManualHash); a
// discontinuous-optional guard covers the previously-divergent case.
func (h *Header) rlpHash() types.Hash {
	return hash.RlpHash(h)
}

// IsLegacyHeader returns true for pre-Shanghai headers (no post-Shanghai fields set).
func IsLegacyHeader(h *Header) bool {
	if h.WithdrawalsHash != nil || h.BlobGasUsed != nil || h.ExcessBlobGas != nil ||
		h.ParentBeaconRoot != nil || h.RequestsHash != nil || h.BlockAccessListHash != nil ||
		h.SlotNumber != nil || h.MobileRegistryRoot != nil {
		return false
	}
	return true
}

func (h *Header) ToProtoMessage() proto.Message {
	pbh := &types_pb.Header{
		ParentHash:       utils.ConvertHashToH256(h.ParentHash),
		Coinbase:         utils.ConvertAddressToH160(h.Coinbase),
		Root:             utils.ConvertHashToH256(h.Root),
		TxHash:           utils.ConvertHashToH256(h.TxHash),
		ReceiptHash:      utils.ConvertHashToH256(h.ReceiptHash),
		Difficulty:       utils.ConvertUint256IntToH256(h.Difficulty),
		Number:           utils.ConvertUint256IntToH256(h.Number),
		GasLimit:         h.GasLimit,
		GasUsed:          h.GasUsed,
		Time:             h.Time,
		Nonce:            h.Nonce.Uint64(),
		BaseFee:          utils.ConvertUint256IntToH256(h.BaseFee),
		Extra:            h.Extra,
		Bloom:            utils.ConvertBytesToH2048(h.Bloom.Bytes()),
		MixDigest:        utils.ConvertHashToH256(h.MixDigest),
		BlobGasUsed:      ptrToUint64(h.BlobGasUsed),
		ExcessBlobGas:    ptrToUint64(h.ExcessBlobGas),
		HasBlobGasUsed:   h.BlobGasUsed != nil,
		HasExcessBlobGas: h.ExcessBlobGas != nil,
		UncleHash:        utils.ConvertHashToH256(h.UncleHash),
	}
	if h.WithdrawalsHash != nil {
		pbh.WithdrawalsHash = utils.ConvertHashToH256(*h.WithdrawalsHash)
	}
	if h.ParentBeaconRoot != nil {
		pbh.ParentBeaconRoot = utils.ConvertHashToH256(*h.ParentBeaconRoot)
	}
	if h.RequestsHash != nil {
		pbh.RequestsHash = utils.ConvertHashToH256(*h.RequestsHash)
	}
	return pbh
}

func (h *Header) FromProtoMessage(message proto.Message) error {
	pbHeader, ok := message.(*types_pb.Header)
	if !ok {
		return fmt.Errorf("type conversion failure")
	}
	// Every writer sets the bloom, a zero one too.
	if b := pbHeader.GetBloom(); b.GetHi() == nil || b.GetLo() == nil {
		return errors.New("header without a bloom")
	}

	h.ParentHash = utils.ConvertH256ToHash(pbHeader.ParentHash)
	h.Coinbase = utils.ConvertH160toAddress(pbHeader.Coinbase)
	h.Root = utils.ConvertH256ToHash(pbHeader.Root)
	h.TxHash = utils.ConvertH256ToHash(pbHeader.TxHash)
	h.ReceiptHash = utils.ConvertH256ToHash(pbHeader.ReceiptHash)
	h.Difficulty = utils.ConvertH256ToUint256Int(pbHeader.Difficulty)
	h.Number = utils.ConvertH256ToUint256Int(pbHeader.Number)
	h.GasLimit = pbHeader.GasLimit
	h.GasUsed = pbHeader.GasUsed
	h.Time = pbHeader.Time
	h.Nonce = EncodeNonce(pbHeader.Nonce)
	// Only materialise BaseFee when the peer actually sent one. A pre-London
	// header has no base fee, and its RLP omits the field entirely; turning an
	// absent field into a present zero adds an element to the hash preimage and
	// changes the block hash. ConvertUint256IntToH256 already preserves nil on
	// the way out, so the distinction survives the wire -- it was only lost here.
	// The other optional pointers below are guarded the same way.
	if pbHeader.BaseFee != nil {
		h.BaseFee = utils.ConvertH256ToUint256Int(pbHeader.BaseFee)
	} else {
		h.BaseFee = nil
	}
	h.Extra = pbHeader.Extra
	// Signature removed from Header — consensus data now in ConsensusEvidence table.
	h.Bloom = utils.ConvertH2048ToBloom(pbHeader.Bloom)
	h.MixDigest = utils.ConvertH256ToHash(pbHeader.MixDigest)
	if pbHeader.HasBlobGasUsed || pbHeader.BlobGasUsed != 0 {
		bgu := pbHeader.BlobGasUsed
		h.BlobGasUsed = &bgu
	}
	if pbHeader.HasExcessBlobGas || pbHeader.ExcessBlobGas != 0 {
		ebg := pbHeader.ExcessBlobGas
		h.ExcessBlobGas = &ebg
	}
	if pbHeader.UncleHash != nil {
		h.UncleHash = utils.ConvertH256ToHash(pbHeader.UncleHash)
	} else {
		// Default for post-merge: rlpHash([]*Header(nil))
		h.UncleHash = types.HexToHash("0x1dcc4de8dec75d7aab85b567b6ccd41ad312451b948a7413f0a142fd40d49347")
	}
	if pbHeader.WithdrawalsHash != nil {
		wh := types.Hash(utils.ConvertH256ToHash(pbHeader.WithdrawalsHash))
		h.WithdrawalsHash = &wh
	}
	if pbHeader.ParentBeaconRoot != nil {
		pbr := types.Hash(utils.ConvertH256ToHash(pbHeader.ParentBeaconRoot))
		h.ParentBeaconRoot = &pbr
	}
	if pbHeader.RequestsHash != nil {
		rh := types.Hash(utils.ConvertH256ToHash(pbHeader.RequestsHash))
		h.RequestsHash = &rh
	}
	return nil
}

func ptrToUint64(p *uint64) uint64 {
	if p == nil {
		return 0
	}
	return *p
}

// headerTrailerMagic identifies the presence of extended fields after proto bytes.
var headerTrailerMagic = [4]byte{'N', '4', '2', 'H'}

func (h *Header) Marshal() ([]byte, error) {
	pbBytes, err := proto.Marshal(h.ToProtoMessage())
	if err != nil {
		return nil, err
	}
	// Append trailer with ETH Pectra fields not in proto.
	// Format: [proto bytes][magic:4B][flags:1B][UncleHash:32B][field data...]
	// flags: bit0=WithdrawalsHash, bit1=ParentBeaconRoot, bit2=RequestsHash,
	//        bit3=BlobGasUsed present, bit4=ExcessBlobGas present,
	//        bit5=BlockAccessListHash present, bit6=MobileRegistryRoot present,
	//        bit7=SlotNumber present (8 B LE, written last)
	var flags byte
	trailer := make([]byte, 0, 4+1+32+32*4+8*2)
	trailer = append(trailer, headerTrailerMagic[:]...)
	flagPos := len(trailer)
	trailer = append(trailer, 0) // placeholder for flags
	trailer = append(trailer, h.UncleHash[:]...)
	if h.WithdrawalsHash != nil {
		flags |= 0x01
		trailer = append(trailer, h.WithdrawalsHash[:]...)
	}
	if h.ParentBeaconRoot != nil {
		flags |= 0x02
		trailer = append(trailer, h.ParentBeaconRoot[:]...)
	}
	if h.RequestsHash != nil {
		flags |= 0x04
		trailer = append(trailer, h.RequestsHash[:]...)
	}
	if h.BlobGasUsed != nil {
		flags |= 0x08
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], *h.BlobGasUsed)
		trailer = append(trailer, buf[:]...)
	}
	if h.ExcessBlobGas != nil {
		flags |= 0x10
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], *h.ExcessBlobGas)
		trailer = append(trailer, buf[:]...)
	}
	if h.BlockAccessListHash != nil {
		flags |= 0x20
		trailer = append(trailer, h.BlockAccessListHash[:]...)
	}
	if h.MobileRegistryRoot != nil {
		flags |= 0x40
		trailer = append(trailer, h.MobileRegistryRoot[:]...)
	}
	// SlotNumber goes last so trailers written before it existed parse unchanged.
	if h.SlotNumber != nil {
		flags |= 0x80
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], *h.SlotNumber)
		trailer = append(trailer, buf[:]...)
	}
	trailer[flagPos] = flags

	// Append 4-byte proto length at end of trailer for precise split on read.
	var lenBuf [4]byte
	binary.LittleEndian.PutUint32(lenBuf[:], uint32(len(pbBytes)))
	trailer = append(trailer, lenBuf[:]...)

	result := make([]byte, len(pbBytes)+len(trailer))
	copy(result, pbBytes)
	copy(result[len(pbBytes):], trailer)
	return result, nil
}

func (h *Header) Unmarshal(data []byte) error {
	// Compact storage format (0xFF marker — never a valid proto first byte,
	// since 0xFF decodes as field 31 / wire type 7 which is illegal).
	if IsCompactHeader(data) {
		return h.unmarshalCompact(data)
	}
	// Split proto bytes from trailer using the 4-byte proto length at the end.
	// Format: [proto bytes][magic(4)+flags(1)+fields...+protoLen(4)]
	protoData := data
	if len(data) > 41 { // magic(4)+flags(1)+UncleHash(32)+protoLen(4) = 41 minimum
		protoLen := binary.LittleEndian.Uint32(data[len(data)-4:])
		if int(protoLen) < len(data) && protoLen > 0 {
			trailerStart := int(protoLen)
			if trailerStart+4 <= len(data) &&
				data[trailerStart] == 'N' && data[trailerStart+1] == '4' &&
				data[trailerStart+2] == '2' && data[trailerStart+3] == 'H' {
				protoData = data[:trailerStart]
				h.parseTrailer(data[trailerStart : len(data)-4]) // exclude trailing protoLen
			}
		}
	}

	var pbHeader types_pb.Header
	if err := proto.Unmarshal(protoData, &pbHeader); err != nil {
		return err
	}
	return h.FromProtoMessage(&pbHeader)
}

func (h *Header) parseTrailer(t []byte) {
	if len(t) < 37 {
		return
	} // magic(4)+flags(1)+UncleHash(32)
	pos := 4 // skip magic
	flags := t[pos]
	pos++
	copy(h.UncleHash[:], t[pos:])
	pos += 32
	if flags&0x01 != 0 && pos+32 <= len(t) {
		var wh types.Hash
		copy(wh[:], t[pos:])
		pos += 32
		h.WithdrawalsHash = &wh
	}
	if flags&0x02 != 0 && pos+32 <= len(t) {
		var pbr types.Hash
		copy(pbr[:], t[pos:])
		pos += 32
		h.ParentBeaconRoot = &pbr
	}
	if flags&0x04 != 0 && pos+32 <= len(t) {
		var rh types.Hash
		copy(rh[:], t[pos:])
		pos += 32
		h.RequestsHash = &rh
	}
	if flags&0x08 != 0 && pos+8 <= len(t) {
		v := binary.LittleEndian.Uint64(t[pos:])
		pos += 8
		h.BlobGasUsed = &v
	}
	if flags&0x10 != 0 && pos+8 <= len(t) {
		v := binary.LittleEndian.Uint64(t[pos:])
		pos += 8
		h.ExcessBlobGas = &v
	}
	if flags&0x20 != 0 && pos+32 <= len(t) {
		var blah types.Hash
		copy(blah[:], t[pos:])
		pos += 32
		h.BlockAccessListHash = &blah
	}
	if flags&0x40 != 0 && pos+32 <= len(t) {
		var mrr types.Hash
		copy(mrr[:], t[pos:])
		pos += 32
		h.MobileRegistryRoot = &mrr
	}
	if flags&0x80 != 0 && pos+8 <= len(t) {
		v := binary.LittleEndian.Uint64(t[pos:])
		pos += 8
		h.SlotNumber = &v
	}
	_ = pos
}

// CopyHeader returns a deep copy of h without its remembered hash. It names
// the fields one by one, because a copy of the whole struct would read that
// hash while another goroutine may be storing it. A new field belongs here too
// (TestCopyHeaderTakesEveryField).
func CopyHeader(h *Header) *Header {
	cpy := Header{
		ParentHash:  h.ParentHash,
		UncleHash:   h.UncleHash,
		Coinbase:    h.Coinbase,
		Root:        h.Root,
		TxHash:      h.TxHash,
		ReceiptHash: h.ReceiptHash,
		Bloom:       h.Bloom,
		GasLimit:    h.GasLimit,
		GasUsed:     h.GasUsed,
		Time:        h.Time,
		Extra:       h.Extra,
		MixDigest:   h.MixDigest,
		Nonce:       h.Nonce,
	}

	cpy.Difficulty = uint256.NewInt(0)
	if h.Difficulty != nil {
		cpy.Difficulty.Set(h.Difficulty)
	}

	cpy.Number = uint256.NewInt(0)
	if h.Number != nil {
		cpy.Number.Set(h.Number)
	}

	if h.BaseFee != nil {
		cpy.BaseFee = new(uint256.Int).Set(h.BaseFee)
	}

	if len(h.Extra) > 0 {
		cpy.Extra = make([]byte, len(h.Extra))
		copy(cpy.Extra, h.Extra)
	}
	cpy.WithdrawalsHash = cloneHashPtr(h.WithdrawalsHash)
	cpy.BlobGasUsed = cloneUint64Ptr(h.BlobGasUsed)
	cpy.ExcessBlobGas = cloneUint64Ptr(h.ExcessBlobGas)
	cpy.ParentBeaconRoot = cloneHashPtr(h.ParentBeaconRoot)
	cpy.RequestsHash = cloneHashPtr(h.RequestsHash)
	cpy.BlockAccessListHash = cloneHashPtr(h.BlockAccessListHash)
	cpy.SlotNumber = cloneUint64Ptr(h.SlotNumber)
	cpy.MobileRegistryRoot = cloneHashPtr(h.MobileRegistryRoot)
	return &cpy
}

func cloneHashPtr(src *types.Hash) *types.Hash {
	if src == nil {
		return nil
	}
	dst := new(types.Hash)
	*dst = *src
	return dst
}

func cloneUint64Ptr(src *uint64) *uint64 {
	if src == nil {
		return nil
	}
	dst := new(uint64)
	*dst = *src
	return dst
}

func CopyReward(rewards []*Reward) []*Reward {
	cpyReward := make([]*Reward, len(rewards))
	for i, reward := range rewards {
		cpyReward[i] = &Reward{
			Address: reward.Address,
			Amount:  new(uint256.Int).Set(reward.Amount),
		}
	}
	return cpyReward
}
