// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

// Package lcproof verifies light client proof v1 (n42-rs
// docs/spec/LIGHT_CLIENT_PROOF_V1.md): a proof that a header is final on a
// Profile-1 chain, and optionally that account or storage values are in the
// state that header commits to.
//
// Consensus primitives are reused from internal/consensus/hotstuff (the H2-v4
// identity and signing messages, ValidatorSet, VerifyH2V4CommitQC, the QC
// codec) and the QMDB v2 proof codec from lib/qmdb. What the spec requires and
// those packages do not provide (container framing, Rule A ordering, strict
// decode, the Vote-domain refusal, the header view bound, state entries) is
// written here.
package lcproof

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/proto/sync_pb"
)

// Tag is a spec section 6 error tag.
type Tag string

const (
	TagFormat        Tag = "format"
	TagRuleA         Tag = "rule_a"
	TagLink          Tag = "link"
	TagQuorum        Tag = "quorum"
	TagBitmap        Tag = "bitmap"
	TagBadSignature  Tag = "bad_signature"
	TagPrepareDomain Tag = "prepare_domain"
	TagState         Tag = "state"
	// TagPhone is a spec section 5 phone-rule refusal (not a proof refusal).
	TagPhone Tag = "phone"
)

// Error is a refusal with its section 6 tag.
type Error struct {
	Tag    Tag
	Reason string
}

func (e *Error) Error() string { return string(e.Tag) + ": " + e.Reason }

func fail(tag Tag, format string, args ...any) *Error {
	return &Error{Tag: tag, Reason: fmt.Sprintf(format, args...)}
}

const (
	// SchemeV1 is BLS12-381 min-pk, the H2-v4 POP ciphersuite, fixed genesis set.
	SchemeV1 = 1
	// MaxHeaders is the commit_qc/1 wire cap.
	MaxHeaders = 256
	maxQCBytes = 2048
	// maxHeaderBytes is the commit_qc/1 per-header cap (64 KiB).
	maxHeaderBytes = 64 << 10
	fixedLen       = 4 + 1 + 8 + 32 + 32
	// profile1HeaderElements is the RLP list length of a Profile-1 N42Header.
	profile1HeaderElements = 24
)

var magic = [4]byte{'N', '4', '2', 'L'}

// Pins are what a client trusts from its own build.
type Pins struct {
	ChainID     uint64
	GenesisHash types.Hash
	set         *hotstuff.ValidatorSet
}

// NewPins pins the chain id, genesis hash and genesis keys (48-byte compressed
// G1, genesis order). f = floor((n-1)/3).
func NewPins(chainID uint64, genesis types.Hash, keys [][]byte) (*Pins, error) {
	if len(keys) == 0 {
		return nil, errors.New("lcproof: no genesis keys")
	}
	infos := make([]hotstuff.ValidatorInfo, len(keys))
	for i, k := range keys {
		pk, err := bls.PublicKeyFromBytes(k)
		if err != nil {
			return nil, fmt.Errorf("lcproof: genesis key %d: %w", i, err)
		}
		infos[i] = hotstuff.ValidatorInfo{PublicKey: pk}
	}
	n := uint32(len(keys))
	return &Pins{ChainID: chainID, GenesisHash: genesis, set: hotstuff.NewValidatorSet(infos, (n-1)/3)}, nil
}

func (p *Pins) identity() hotstuff.H2V4ChainIdentity {
	return hotstuff.H2V4ChainIdentity{ChainID: p.ChainID, GenesisHash: p.GenesisHash}
}

// Header is a decoded chain header with its hash.
type Header struct {
	Hash   types.Hash
	Number uint64
	Header *block.Header
}

// ProvenState is a state value proven against a final header.
type ProvenState struct {
	Anchor       uint16
	AnchorNumber uint64
	Address      types.Address
	Slot         *types.Hash // nil for an account
	Account      *account.StateAccount
	Value        types.Hash // storage slot value
	Raw          []byte
}

// Verified is a verified proof.
type Verified struct {
	QCView  uint64
	Headers []Header // the QC's block first; the last is the target
	State   []ProvenState
}

type stateEntry struct {
	anchor  uint16
	storage bool
	addr    types.Address
	slot    types.Hash
	proof   []byte
}

type reader struct{ b []byte }

func (r *reader) take(n int, what string) ([]byte, *Error) {
	if n < 0 || len(r.b) < n {
		return nil, fail(TagFormat, "truncated at %s", what)
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out, nil
}

// Verify runs spec section 4, every step in order.
func Verify(proof []byte, pins *Pins) (*Verified, error) {
	v, err := verify(proof, pins)
	if err != nil {
		return nil, err
	}
	return v, nil
}

func verify(proof []byte, pins *Pins) (*Verified, *Error) {
	if pins == nil || pins.set == nil || pins.set.Len() == 0 {
		return nil, fail(TagFormat, "nil pins or empty validator set")
	}
	// 1. Container and pins.
	if len(proof) < fixedLen {
		return nil, fail(TagFormat, "%d bytes, shorter than the fixed fields", len(proof))
	}
	if !bytes.Equal(proof[:4], magic[:]) {
		return nil, fail(TagFormat, "magic is not N42L")
	}
	if proof[4] != SchemeV1 {
		return nil, fail(TagFormat, "unknown scheme %#02x", proof[4])
	}
	if cid := binary.LittleEndian.Uint64(proof[5:13]); cid != pins.ChainID {
		return nil, fail(TagFormat, "chain id %d is not the pinned %d", cid, pins.ChainID)
	}
	var genesis, changes types.Hash
	copy(genesis[:], proof[13:45])
	copy(changes[:], proof[45:77])
	if genesis != pins.GenesisHash {
		return nil, fail(TagFormat, "genesis %x is not the pinned one", genesis)
	}
	// 2. Rule A, before any decoding or pairing.
	if err := hotstuff.CheckH2V4CarriedChanges(changes); err != nil {
		return nil, fail(TagRuleA, "changes_hash is not zero")
	}
	// 3. Strict decode.
	d, e := decodeBody(proof[fixedLen:], pins)
	if e != nil {
		return nil, e
	}
	// 4. Header chain with the view bound.
	if e := checkLinks(d); e != nil {
		return nil, e
	}
	// 5. Quorum.
	signers := 0
	for _, s := range d.qc.Signers {
		if s {
			signers++
		}
	}
	if signers < pins.set.QuorumSize() {
		return nil, fail(TagQuorum, "%d signers, quorum is %d", signers, pins.set.QuorumSize())
	}
	// 6, 7. Commit-domain aggregate (reused); a Vote-domain one is a PrepareQC.
	if err := hotstuff.VerifyH2V4CommitQC(pins.identity(), d.qc, pins.set); err != nil {
		if votesInVoteDomain(pins, d.qc) {
			return nil, fail(TagPrepareDomain, "the QC is signed in the Vote domain")
		}
		return nil, fail(TagBadSignature, "%v", err)
	}
	// 9. State.
	state, e := verifyEntries(d.entries, d.headers)
	if e != nil {
		return nil, e
	}
	return &Verified{QCView: d.qc.View, Headers: d.headers, State: state}, nil
}

type decoded struct {
	qc      *hotstuff.QuorumCertificate
	headers []Header
	entries []stateEntry
}

func decodeBody(body []byte, pins *Pins) (*decoded, *Error) {
	r := &reader{b: body}
	b, e := r.take(4, "qc_len")
	if e != nil {
		return nil, e
	}
	qcLen := int(binary.LittleEndian.Uint32(b))
	if qcLen == 0 || qcLen > maxQCBytes {
		return nil, fail(TagFormat, "QC length %d", qcLen)
	}
	qcWire, e := r.take(qcLen, "qc")
	if e != nil {
		return nil, e
	}
	b, e = r.take(2, "header_count")
	if e != nil {
		return nil, e
	}
	count := int(binary.LittleEndian.Uint16(b))
	if count > MaxHeaders {
		return nil, fail(TagFormat, "%d headers > %d", count, MaxHeaders)
	}
	raws := make([][]byte, count)
	for i := range raws {
		if b, e = r.take(4, "header len"); e != nil {
			return nil, e
		}
		l := int(binary.LittleEndian.Uint32(b))
		if l == 0 || l > maxHeaderBytes {
			return nil, fail(TagFormat, "header %d length %d", i, l)
		}
		if raws[i], e = r.take(l, "header"); e != nil {
			return nil, e
		}
	}
	if count == 0 {
		return nil, fail(TagFormat, "no headers: a bare QC proves nothing about a target")
	}
	qc, e := decodeQC(qcWire, pins)
	if e != nil {
		return nil, e
	}
	d := &decoded{qc: qc, headers: make([]Header, count)}
	for i, raw := range raws {
		hd, e := decodeHeader(raw)
		if e != nil {
			return nil, fail(TagFormat, "header %d: %s", i, e.Reason)
		}
		d.headers[i] = *hd
	}
	if d.entries, e = decodeEntries(r); e != nil {
		return nil, e
	}
	if len(r.b) != 0 {
		return nil, fail(TagFormat, "%d trailing bytes", len(r.b))
	}
	return d, nil
}

// decodeQC reads the H2 wire QC through hotstuff.DecodeQC (canonical bitmap)
// and adds the spec's rules on top: count == n, a signer, view and hash range,
// and a 96-byte valid non-identity subgroup signature.
func decodeQC(wire []byte, pins *Pins) (*hotstuff.QuorumCertificate, *Error) {
	// DecodeQC wraps ErrNonCanonicalCert for a block hash that is not 32 bytes
	// as well as for a bad bitmap; check the hash length first so only the
	// bitmap case is tagged bitmap.
	var raw sync_pb.HotStuffQC
	if err := raw.UnmarshalSSZ(wire); err == nil && len(raw.BlockHash) != types.HashLength {
		return nil, fail(TagFormat, "QC block hash is %d bytes", len(raw.BlockHash))
	}
	qc, err := hotstuff.DecodeQC(wire)
	if err != nil {
		if errors.Is(err, hotstuff.ErrNonCanonicalCert) {
			return nil, fail(TagBitmap, "%v", err)
		}
		return nil, fail(TagFormat, "QC: %v", err)
	}
	if n := int(pins.set.Len()); len(qc.Signers) != n {
		return nil, fail(TagBitmap, "bitmap count %d is not the pinned n = %d", len(qc.Signers), n)
	}
	if qc.View == 0 || qc.View == math.MaxUint64 {
		return nil, fail(TagFormat, "QC view %d", qc.View)
	}
	if qc.BlockHash == (types.Hash{}) {
		return nil, fail(TagFormat, "QC names the zero block hash")
	}
	any := false
	for _, s := range qc.Signers {
		any = any || s
	}
	if !any {
		return nil, fail(TagQuorum, "bitmap has no signer")
	}
	sig := qc.AggregateSignature
	if len(sig) != 96 {
		return nil, fail(TagFormat, "signature of %d bytes", len(sig))
	}
	if _, err := bls.SignatureFromBytes(sig); err != nil {
		return nil, fail(TagFormat, "signature: %v", err)
	}
	// SignatureFromBytes accepts the point at infinity (aggregates may be
	// infinite there); a QC signature must not be the identity.
	if sig[0] == 0xc0 && bytes.Equal(sig[1:], make([]byte, 95)) {
		return nil, fail(TagFormat, "signature is the identity")
	}
	return qc, nil
}

func decodeHeader(raw []byte) (*Header, *Error) {
	content, _, err := rlp.SplitList(raw)
	if err != nil {
		return nil, fail(TagFormat, "%v", err)
	}
	n, err := rlp.CountValues(content)
	if err != nil {
		return nil, fail(TagFormat, "%v", err)
	}
	if n != profile1HeaderElements {
		return nil, fail(TagFormat, "%d RLP elements, a Profile-1 header has %d", n, profile1HeaderElements)
	}
	h := new(block.Header)
	if err := rlp.DecodeBytes(raw, h); err != nil { // rejects trailing bytes
		return nil, fail(TagFormat, "%v", err)
	}
	if h.MobileRegistryRoot == nil || h.Number == nil {
		return nil, fail(TagFormat, "not a 24-element Profile-1 header")
	}
	return &Header{Hash: crypto.Keccak256Hash(raw), Number: h.Number.Uint64(), Header: h}, nil
}

func checkLinks(d *decoded) *Error {
	first := d.headers[0]
	if first.Hash != d.qc.BlockHash {
		return fail(TagLink, "first header %x is not the QC's block %x", first.Hash, d.qc.BlockHash)
	}
	view, err := hotstuff.ExtractViewFromExtra(first.Header.Extra)
	if err != nil {
		return fail(TagLink, "first header carries no view: %v", err)
	}
	if view > d.qc.View {
		return fail(TagLink, "first header's view %d is above the QC's view %d", view, d.qc.View)
	}
	for i := 1; i < len(d.headers); i++ {
		above, h := d.headers[i-1], d.headers[i]
		if h.Number+1 != above.Number || above.Header.ParentHash != h.Hash {
			return fail(TagLink, "header %d does not link", i)
		}
	}
	return nil
}

// votesInVoteDomain reports whether the QC's aggregate verifies over the
// H2-v4 Vote-domain preimage (phase 0x02): a PrepareQC, never finality.
func votesInVoteDomain(pins *Pins, qc *hotstuff.QuorumCertificate) bool {
	var keys []common.PublicKey
	for i, s := range qc.Signers {
		if !s {
			continue
		}
		pk, err := pins.set.GetPublicKey(hotstuff.ValidatorIndex(i))
		if err != nil {
			return false
		}
		keys = append(keys, pk)
	}
	sig, err := bls.SignatureFromBytes(qc.AggregateSignature)
	if err != nil {
		return false
	}
	msg := hotstuff.H2V4VoteSigningMessage(pins.identity(), qc.View, qc.BlockHash)
	return sig.Verify(bls.AggregateMultiplePubkeys(keys), msg)
}

// decodeEntries reads state_count u16 and the entries (framing only).
func decodeEntries(r *reader) ([]stateEntry, *Error) {
	b, e := r.take(2, "state_count")
	if e != nil {
		return nil, e
	}
	count := int(binary.LittleEndian.Uint16(b))
	entries := make([]stateEntry, 0, min(count, 64))
	for i := 0; i < count; i++ {
		var en stateEntry
		if b, e = r.take(3, "anchor/kind"); e != nil {
			return nil, e
		}
		en.anchor = binary.LittleEndian.Uint16(b[:2])
		switch kind := b[2]; kind {
		case 1:
		case 2:
			en.storage = true
		default:
			return nil, fail(TagFormat, "state entry %d: kind %d", i, kind)
		}
		if b, e = r.take(20, "address"); e != nil {
			return nil, e
		}
		copy(en.addr[:], b)
		if en.storage {
			if b, e = r.take(32, "slot"); e != nil {
				return nil, e
			}
			copy(en.slot[:], b)
		}
		if b, e = r.take(4, "proof_len"); e != nil {
			return nil, e
		}
		if en.proof, e = r.take(int(binary.LittleEndian.Uint32(b)), "proof"); e != nil {
			return nil, e
		}
		entries = append(entries, en)
	}
	return entries, nil
}

func verifyEntries(entries []stateEntry, headers []Header) ([]ProvenState, *Error) {
	out := make([]ProvenState, 0, len(entries))
	for i, en := range entries {
		ps, e := verifyEntry(i, en, headers)
		if e != nil {
			return nil, e
		}
		out = append(out, *ps)
	}
	return out, nil
}

func verifyEntry(i int, en stateEntry, headers []Header) (*ProvenState, *Error) {
	if int(en.anchor) >= len(headers) {
		return nil, fail(TagState, "entry %d: anchor %d is not below %d headers", i, en.anchor, len(headers))
	}
	anchor := headers[en.anchor]
	p, err := qmdb.UnmarshalProof(en.proof)
	if err != nil {
		return nil, fail(TagState, "entry %d: %v", i, err)
	}
	var key qmdb.Hash
	if en.storage {
		key = qmdb.Hash(commitment.StorageKeyHash(en.addr, en.slot))
	} else {
		key = qmdb.Hash(commitment.AccountKeyHash(en.addr))
	}
	// VerifyProof checks the leaf's active bit, the twig path and the upper path.
	if p.KeyHash != key || !qmdb.VerifyProof(qmdb.Hash(anchor.Header.Root), p) {
		return nil, fail(TagState, "entry %d: the proof does not verify for its key under header %d's state root", i, en.anchor)
	}
	ps := &ProvenState{Anchor: en.anchor, AnchorNumber: anchor.Number, Address: en.addr, Raw: p.Value}
	if en.storage {
		if len(p.Value) != 32 {
			return nil, fail(TagState, "entry %d: a slot value of %d bytes", i, len(p.Value))
		}
		slot := en.slot
		ps.Slot = &slot
		copy(ps.Value[:], p.Value)
		return ps, nil
	}
	acc := new(account.StateAccount)
	if err := acc.DecodeForStorageV2(p.Value); err != nil || len(p.Value) == 0 {
		return nil, fail(TagState, "entry %d: not a MarshalV2 account", i)
	}
	// Minimal encoding only: the decoder tolerates trailing bytes, a legacy
	// incarnation field and over-long balances; MarshalV2 produces none.
	if !bytes.Equal(acc.MarshalV2(), p.Value) {
		return nil, fail(TagState, "entry %d: the account leaf is not the minimal MarshalV2 encoding", i)
	}
	ps.Account = acc
	return ps, nil
}
