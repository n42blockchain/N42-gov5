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

// Package frame implements the gateway-signed transaction frame: the unit in
// which transactions enter a node on the order-first ingest path
// (docs/QS_MULTI_MILLION_DESIGN.md section 4.1). A node admits a frame on
// the gateway signature alone; per-transaction signatures are checked later,
// in bulk, off the network path.
//
// Wire layout (all integers little endian):
//
//	header  (36 B) version u8 | tx type u8 | gateway address [20]B |
//	               seq u64 | tx count u16 | payload length u32
//	payload        tx count x (tx length u16 | tx bytes)
//	               [tx count x sender [20]B]   only with TxTypeSendersFlag
//	sig     (65 B) secp256k1 [R || S || V] over FrameHash
//
// FrameHash = keccak256(header || payload). The signature covers the hash,
// which commits to every header field and every payload byte, so one keccak
// pass serves as both identity and signed digest.
//
// perf/g5-s2 (RULE-BREAKING, perf branches only): a frame whose tx type
// byte has TxTypeSendersFlag set ends its payload with one 20-byte sender
// per entry, in entry order. The list is inside the payload, so FrameHash
// and the gateway signature cover it. Nothing reads it unless the node runs
// with N42_PERF_S2_TRUST_SENDERS=1 (see perf_s2.go). A frame without the
// flag is laid out and decoded exactly as before.
package frame

import (
	"crypto/ecdsa"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
)

const (
	// Version is the only frame version this package produces and accepts.
	Version = 1
	// HeaderSize is the fixed header length in bytes.
	HeaderSize = 1 + 1 + types.AddressLength + 8 + 2 + 4
	// SigSize is the secp256k1 recoverable signature length.
	SigSize = 65
	// MaxPayload bounds the payload of one frame (1 MiB).
	MaxPayload = 1 << 20
	// MaxFrameSize is the largest encoded frame.
	MaxFrameSize = HeaderSize + MaxPayload + SigSize
	// txLenSize is the per-transaction length prefix.
	txLenSize = 2
)

// Transaction type tags carried in the header. The gateway types a frame so
// the executor can route it without looking inside (design 4.3).
const (
	// TxTypeEthereum: each entry is an Ethereum-encoded signed transaction
	// (legacy RLP or EIP-2718 typed envelope), what eth_sendRawTransaction takes.
	TxTypeEthereum uint8 = 0
	// TxTypeNative: each entry is the node's native transaction codec.
	TxTypeNative uint8 = 1
	// TxTypeSendersFlag (perf/g5-s2) marks a frame whose payload ends with
	// a claimed sender list (20 bytes per entry). Header.TxType holds the
	// type without the flag; Header.HasSenders holds the flag.
	TxTypeSendersFlag uint8 = 0x80
	// senderSize is one claimed sender's length.
	senderSize = types.AddressLength
)

// MaxTxs bounds the transaction count of one frame. perf/g5-l1-ingest: the
// bench reads N42_FRAME_MAX_TXS (default 500, the wire value) so the frame
// size can be swept; every node and the generator of one run must agree.
var MaxTxs = frameMaxTxs()

func frameMaxTxs() int {
	if v, err := strconv.Atoi(os.Getenv("N42_FRAME_MAX_TXS")); err == nil && v >= 1 && v <= 4000 {
		return v
	}
	return 500
}

var (
	ErrShort         = errors.New("frame: truncated")
	ErrVersion       = errors.New("frame: unsupported version")
	ErrTooManyTxs    = errors.New("frame: too many transactions")
	ErrPayloadTooBig = errors.New("frame: payload too large")
	ErrPayloadLayout = errors.New("frame: payload does not match tx count")
	ErrTrailingBytes = errors.New("frame: trailing bytes")
	ErrBadSignature  = errors.New("frame: bad gateway signature")
	ErrWrongGateway  = errors.New("frame: signature does not match gateway")
	ErrEmptyTx       = errors.New("frame: empty transaction")
	ErrTxTooBig      = errors.New("frame: transaction too large")
)

// Header is the fixed-size frame header.
type Header struct {
	Version    uint8
	TxType     uint8 // without TxTypeSendersFlag
	HasSenders bool  // TxTypeSendersFlag: the payload ends with the sender list
	Gateway    types.Address
	Seq        uint64
	TxCount    uint16
	PayloadLen uint32
}

// Put writes h into b, which must hold HeaderSize bytes.
func (h *Header) Put(b []byte) {
	_ = b[HeaderSize-1]
	b[0] = h.Version
	b[1] = h.TxType
	if h.HasSenders {
		b[1] |= TxTypeSendersFlag
	}
	copy(b[2:22], h.Gateway[:])
	binary.LittleEndian.PutUint64(b[22:30], h.Seq)
	binary.LittleEndian.PutUint16(b[30:32], h.TxCount)
	binary.LittleEndian.PutUint32(b[32:36], h.PayloadLen)
}

// ParseHeader reads and bounds-checks a header. It does not look at the
// payload; a reader uses PayloadLen to size the rest of the frame.
func ParseHeader(b []byte) (Header, error) {
	var h Header
	if len(b) < HeaderSize {
		return h, ErrShort
	}
	h.Version = b[0]
	h.TxType = b[1] &^ TxTypeSendersFlag
	h.HasSenders = b[1]&TxTypeSendersFlag != 0
	copy(h.Gateway[:], b[2:22])
	h.Seq = binary.LittleEndian.Uint64(b[22:30])
	h.TxCount = binary.LittleEndian.Uint16(b[30:32])
	h.PayloadLen = binary.LittleEndian.Uint32(b[32:36])
	if h.Version != Version {
		return h, ErrVersion
	}
	if int(h.TxCount) > MaxTxs {
		return h, ErrTooManyTxs
	}
	if h.PayloadLen > MaxPayload {
		return h, ErrPayloadTooBig
	}
	// Every transaction costs at least its prefix and one byte, plus its
	// sender with the flag.
	if uint64(h.TxCount)*(txLenSize+1)+uint64(h.sendersLen()) > uint64(h.PayloadLen) {
		return h, ErrPayloadLayout
	}
	return h, nil
}

// sendersLen is the length of the claimed sender list at the payload's end
// (zero without TxTypeSendersFlag).
func (h *Header) sendersLen() int {
	if !h.HasSenders {
		return 0
	}
	return int(h.TxCount) * senderSize
}

// Size is the encoded length of a frame with this header.
func (h *Header) Size() int { return HeaderSize + int(h.PayloadLen) + SigSize }

// GatewayOf returns the gateway address in an encoded frame's header
// without decoding the rest. It does not verify anything.
func GatewayOf(raw []byte) (types.Address, bool) {
	var a types.Address
	if len(raw) < HeaderSize {
		return a, false
	}
	copy(a[:], raw[2:22])
	return a, true
}

// Frame is a decoded view over one encoded frame. Raw holds the whole
// encoding (header || payload || sig); Payload and Sig alias into it, so a
// frame costs one allocation however many transactions it carries.
//
// Payload holds the transaction entries only: with TxTypeSendersFlag the
// sender list at the payload's end is in SendersRaw instead (both alias
// Raw; PayloadLen still counts both, so FrameHash covers both).
type Frame struct {
	Header
	Raw        []byte
	Payload    []byte
	SendersRaw []byte
	Sig        []byte
}

// ClaimedSenders returns the sender list a TxTypeSendersFlag frame carries
// (one per entry, entry order), or nil without the flag. The gateway
// signature covers it; nothing checks it against the transactions.
func (f *Frame) ClaimedSenders() []types.Address {
	if !f.HasSenders {
		return nil
	}
	out := make([]types.Address, f.TxCount)
	for i := range out {
		copy(out[i][:], f.SendersRaw[i*senderSize:])
	}
	return out
}

// Decode parses an encoded frame, checks every bound and walks the payload
// once to confirm it holds exactly TxCount well-formed entries. It never
// panics on malformed input and does not verify the signature (see Verify).
func Decode(raw []byte) (*Frame, error) {
	var f Frame
	if err := decodeEnvelope(raw, &f); err != nil {
		return nil, err
	}
	if err := walkPayload(f.Payload, int(f.TxCount), nil); err != nil {
		return nil, err
	}
	return &f, nil
}

// decodeEnvelope is Decode without the payload walk: the header, its
// bounds and the total length. Every caller walks the payload after it.
func decodeEnvelope(raw []byte, f *Frame) error {
	h, err := ParseHeader(raw)
	if err != nil {
		return err
	}
	n := h.Size()
	if len(raw) < n {
		return ErrShort
	}
	if len(raw) > n {
		return ErrTrailingBytes
	}
	end := HeaderSize + int(h.PayloadLen)
	txEnd := end - h.sendersLen()
	*f = Frame{
		Header:  h,
		Raw:     raw,
		Payload: raw[HeaderSize:txEnd],
		Sig:     raw[end:],
	}
	if h.HasSenders {
		f.SendersRaw = raw[txEnd:end]
	}
	return nil
}

// walkPayload checks the payload layout and, when fn is non-nil, hands it
// each transaction's bytes (aliasing the payload).
func walkPayload(p []byte, count int, fn func(i int, tx []byte)) error {
	off := 0
	for i := 0; i < count; i++ {
		if len(p)-off < txLenSize {
			return ErrPayloadLayout
		}
		l := int(binary.LittleEndian.Uint16(p[off:]))
		off += txLenSize
		if l == 0 {
			return ErrEmptyTx
		}
		if len(p)-off < l {
			return ErrPayloadLayout
		}
		if fn != nil {
			fn(i, p[off:off+l])
		}
		off += l
	}
	if off != len(p) {
		return ErrPayloadLayout
	}
	return nil
}

// Hash returns the FrameHash, keccak256(header || payload).
func (f *Frame) Hash() types.Hash {
	return crypto.Keccak256Hash(f.Raw[:HeaderSize+int(f.PayloadLen)])
}

// Txs returns the transaction encodings, aliasing the frame's buffer.
func (f *Frame) Txs() [][]byte {
	out := make([][]byte, 0, f.TxCount)
	// Decode already validated the layout; the error cannot occur.
	_ = walkPayload(f.Payload, int(f.TxCount), func(_ int, tx []byte) { out = append(out, tx) })
	return out
}

// Verify checks the gateway signature: one ecrecover over the FrameHash,
// compared with the header's gateway address. It returns the FrameHash so
// the caller pays for the keccak once.
func (f *Frame) Verify() (types.Hash, error) {
	h := f.Hash()
	pub, err := crypto.SigToPub(h[:], f.Sig)
	if err != nil {
		return h, fmt.Errorf("%w: %v", ErrBadSignature, err)
	}
	if crypto.PubkeyToAddress(*pub) != f.Gateway {
		return h, ErrWrongGateway
	}
	return h, nil
}

// Encode packs txs into a frame signed by key. The gateway address in the
// header is the key's address. It returns the encoding and the FrameHash.
func Encode(key *ecdsa.PrivateKey, seq uint64, txType uint8, txs [][]byte) ([]byte, types.Hash, error) {
	return EncodeWith(KeySigner(key), seq, txType, txs)
}

// Signer signs frames: Address goes into the header's gateway field and
// SignHash returns the 65-byte recoverable secp256k1 signature of a 32-byte
// FrameHash under Address's key.
type Signer struct {
	Address  types.Address
	SignHash func(hash []byte) ([]byte, error)
}

// KeySigner returns a Signer over a private key.
func KeySigner(key *ecdsa.PrivateKey) *Signer {
	return &Signer{
		Address:  crypto.PubkeyToAddress(key.PublicKey),
		SignHash: func(hash []byte) ([]byte, error) { return crypto.Sign(hash, key) },
	}
}

// EncodeWith is Encode with the signature produced by s.
func EncodeWith(s *Signer, seq uint64, txType uint8, txs [][]byte) ([]byte, types.Hash, error) {
	return encode(s, seq, txType, txs, nil, false)
}

// EncodeWithSenders is EncodeWith for a TxTypeSendersFlag frame (perf/g5-s2):
// senders[i] is txs[i]'s sender and is appended to the payload, under the
// gateway signature. len(senders) must equal len(txs).
func EncodeWithSenders(s *Signer, seq uint64, txType uint8, txs [][]byte, senders []types.Address) ([]byte, types.Hash, error) {
	if len(senders) != len(txs) {
		return nil, types.Hash{}, fmt.Errorf("frame: %d senders for %d transactions", len(senders), len(txs))
	}
	return encode(s, seq, txType, txs, senders, true)
}

func encode(s *Signer, seq uint64, txType uint8, txs [][]byte, senders []types.Address, withSenders bool) ([]byte, types.Hash, error) {
	if txType&TxTypeSendersFlag != 0 {
		return nil, types.Hash{}, fmt.Errorf("frame: tx type %#x uses the senders flag bit", txType)
	}
	if len(txs) > MaxTxs {
		return nil, types.Hash{}, ErrTooManyTxs
	}
	payload := 0
	for _, tx := range txs {
		if len(tx) == 0 {
			return nil, types.Hash{}, ErrEmptyTx
		}
		if len(tx) > 0xFFFF {
			return nil, types.Hash{}, ErrTxTooBig
		}
		payload += txLenSize + len(tx)
	}
	if withSenders {
		payload += len(senders) * senderSize
	}
	if payload > MaxPayload {
		return nil, types.Hash{}, ErrPayloadTooBig
	}
	h := Header{
		Version:    Version,
		TxType:     txType,
		HasSenders: withSenders,
		Gateway:    s.Address,
		Seq:        seq,
		TxCount:    uint16(len(txs)), // #nosec G115 -- bounded by MaxTxs
		PayloadLen: uint32(payload),  // #nosec G115 -- bounded by MaxPayload
	}
	raw := make([]byte, h.Size())
	h.Put(raw)
	off := HeaderSize
	for _, tx := range txs {
		binary.LittleEndian.PutUint16(raw[off:], uint16(len(tx))) // #nosec G115 -- checked above
		off += txLenSize
		off += copy(raw[off:], tx)
	}
	for _, a := range senders {
		off += copy(raw[off:], a[:])
	}
	hash := crypto.Keccak256Hash(raw[:off])
	sig, err := s.SignHash(hash[:])
	if err != nil {
		return nil, types.Hash{}, err
	}
	if len(sig) != SigSize {
		return nil, types.Hash{}, fmt.Errorf("%w: signature of %d bytes", ErrBadSignature, len(sig))
	}
	copy(raw[off:], sig)
	return raw, hash, nil
}
