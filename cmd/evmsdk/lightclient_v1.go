// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package evmsdk

// Light client proof v1 for the phone SDK. A thin, gomobile-friendly wrapper
// over internal/lcproof (n42-rs docs/spec/LIGHT_CLIENT_PROOF_V1.md).
//
// Under scheme 1 the post-state root is NOT checked; only finality of H+1 and
// the receipts root carried by header(H+1) are.
//
// A packet without a proof: sign nothing. PreparePhoneSigningV1 refuses an empty
// or undecodable proof, and the caller must not release a signature on any
// error.
//
// Error tags are the spec section 6 tags, stable strings: "format", "rule_a",
// "link", "quorum", "bitmap", "bad_signature", "prepare_domain", "state". A
// proof whose votes were signed in the Vote domain is refused with the distinct
// tag "prepare_domain". Phone-rule refusals that are not proof refusals carry
// the tag "phone".

import (
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/lcproof"
	"github.com/n42blockchain/N42/lib/rlp"
)

// LightClientTagPhone tags a phone signing-rule refusal (spec section 5).
const LightClientTagPhone = "phone"

const lightClientKeyLen = 48

// LightClientPins is what the app trusts from its own build.
type LightClientPins struct{ p *lcproof.Pins }

// NewLightClientPins pins the chain id, the 32-byte genesis hash and the
// genesis validator keys: n concatenated 48-byte compressed BLS public keys in
// genesis order.
func NewLightClientPins(chainID int64, genesisHash []byte, validatorPublicKeys []byte) (*LightClientPins, error) {
	if chainID < 0 {
		return nil, errors.New("lightclient: negative chain id")
	}
	if len(genesisHash) != types.HashLength {
		return nil, fmt.Errorf("lightclient: genesis hash is %d bytes, want 32", len(genesisHash))
	}
	if len(validatorPublicKeys) == 0 || len(validatorPublicKeys)%lightClientKeyLen != 0 {
		return nil, fmt.Errorf("lightclient: validator keys are %d bytes, want a multiple of 48", len(validatorPublicKeys))
	}
	keys := make([][]byte, 0, len(validatorPublicKeys)/lightClientKeyLen)
	for i := 0; i < len(validatorPublicKeys); i += lightClientKeyLen {
		keys = append(keys, validatorPublicKeys[i:i+lightClientKeyLen])
	}
	p, err := lcproof.NewPins(uint64(chainID), types.BytesToHash(genesisHash), keys)
	if err != nil {
		return nil, err
	}
	return &LightClientPins{p: p}, nil
}

// LightClientError is a refusal with its stable tag.
type LightClientError struct {
	tag, msg string
}

func (e *LightClientError) Error() string { return e.tag + ": " + e.msg }

// Tag returns the stable spec section 6 tag (or "phone").
func (e *LightClientError) Tag() string { return e.tag }

// Message returns the human-readable reason.
func (e *LightClientError) Message() string { return e.msg }

// LightClientResult is a verified proof's final target.
type LightClientResult struct {
	// TargetNumber and TargetHash identify the final header the proof proves.
	TargetNumber int64
	TargetHash   []byte
	// QCView is the view of the commit QC.
	QCView int64
}

func wrapLCError(err error) error {
	var le *lcproof.Error
	if errors.As(err, &le) {
		return &LightClientError{tag: string(le.Tag), msg: le.Reason}
	}
	return &LightClientError{tag: LightClientTagPhone, msg: err.Error()}
}

// VerifyLightClientProofV1 verifies a LIGHT_CLIENT_PROOF_V1 container. On
// refusal the error is a *LightClientError carrying the tag. State entries are
// not exposed here.
func VerifyLightClientProofV1(pins *LightClientPins, proof []byte) (*LightClientResult, error) {
	if pins == nil || pins.p == nil {
		return nil, errors.New("lightclient: nil pins")
	}
	v, err := lcproof.Verify(proof, pins.p)
	if err != nil {
		return nil, wrapLCError(err)
	}
	t := v.Headers[len(v.Headers)-1]
	return &LightClientResult{
		TargetNumber: int64(t.Number),
		TargetHash:   t.Hash[:],
		QCView:       int64(v.QCView),
	}, nil
}

// SigningRecord is the phone's durable per-(chain_id, genesis) record of
// signed heights (spec 5.3). The app persists it; Record is called only after
// FinishSigning succeeded and before the signature is released.
type SigningRecord struct{ r lcproof.SigningRecord }

// NewSigningRecord creates a record with the given signed floor.
func NewSigningRecord(signedFloor int64) *SigningRecord {
	return &SigningRecord{r: lcproof.SigningRecord{SignedFloor: uint64(signedFloor), Signed: map[uint64]types.Hash{}}}
}

// SignedFloor returns the floor at or below which the phone refuses to sign.
func (s *SigningRecord) SignedFloor() int64 { return int64(s.r.SignedFloor) }

// Record notes that blockHash (32 bytes) was signed at height.
func (s *SigningRecord) Record(height int64, blockHash []byte) error {
	if height < 0 || len(blockHash) != types.HashLength {
		return errors.New("lightclient: bad height or hash")
	}
	if s.r.Signed == nil {
		s.r.Signed = map[uint64]types.Hash{}
	}
	s.r.Signed[uint64(height)] = types.BytesToHash(blockHash)
	return nil
}

// LightClientVerifiedBlock is the handle PreparePhoneSigningV1 returns: block H
// is final and its transactions are bound to header(H).transactionsRoot.
type LightClientVerifiedBlock struct{ v *lcproof.VerifiedBlock }

// Number is header H's number.
func (b *LightClientVerifiedBlock) Number() int64 { return int64(b.v.Number()) }

// Hash is keccak256(RLP(header H)), 32 bytes.
func (b *LightClientVerifiedBlock) Hash() []byte {
	h := b.v.Hash()
	return h[:]
}

// TransactionCount is the number of transactions of H.
func (b *LightClientVerifiedBlock) TransactionCount() int64 { return int64(len(b.v.RawTransactions())) }

// RawTransaction returns the i-th transaction's canonical EIP-2718 bytes: the
// exact bytes the app must execute, in order.
func (b *LightClientVerifiedBlock) RawTransaction(i int64) ([]byte, error) {
	raw := b.v.RawTransactions()
	if i < 0 || i >= int64(len(raw)) {
		return nil, fmt.Errorf("lightclient: transaction index %d out of range [0, %d)", i, len(raw))
	}
	return raw[i], nil
}

// FinishSigning compares the receipts root the app computed (32 bytes) with
// header(H+1).receiptsRoot and records (height, hash) in rec. It is the last
// step before the signature leaves the app: on error the app signs nothing,
// and nothing is recorded. After success the app makes rec durable before
// releasing the signature.
func (b *LightClientVerifiedBlock) FinishSigning(computedReceiptsRoot []byte, rec *SigningRecord) error {
	if rec == nil {
		return &LightClientError{tag: LightClientTagPhone, msg: "nil signing record"}
	}
	if len(computedReceiptsRoot) != types.HashLength {
		return &LightClientError{tag: LightClientTagPhone, msg: "receipts root must be 32 bytes"}
	}
	if err := b.v.FinishSigning(types.BytesToHash(computedReceiptsRoot), &rec.r); err != nil {
		return wrapLCError(err)
	}
	return nil
}

// PreparePhoneSigningV1 applies spec section 5 up to re-execution: finality of
// H+1 and linkage, the transactions root recomputed from the canonical
// EIP-2718 bytes, per-transaction decoding, and an early signed-floor and
// equivocation refusal. A nil or empty proof is refused: a packet without a
// proof signs nothing. Nothing is recorded here.
//
// headerHRLP is the RLP of header H; blockHash is the packet's block hash.
// txsRLP is block H's transactions as an RLP list of byte strings, each string
// being one transaction's canonical EIP-2718 bytes (legacy RLP or typed
// envelope) in block order; an empty block is the empty list 0xc0.
//
// The app MUST execute exactly the transactions the returned handle exposes
// (RawTransaction(0..TransactionCount-1), in order) and nothing else, then call
// FinishSigning with the receipts root it computed. FinishSigning is the last
// step before the signature leaves the app.
func PreparePhoneSigningV1(pins *LightClientPins, headerHRLP []byte, blockHash []byte, proof []byte, txsRLP []byte, rec *SigningRecord) (*LightClientVerifiedBlock, error) {
	if pins == nil || pins.p == nil {
		return nil, &LightClientError{tag: "format", msg: "nil pins"}
	}
	if rec == nil {
		return nil, &LightClientError{tag: LightClientTagPhone, msg: "nil signing record"}
	}
	if len(proof) == 0 {
		return nil, &LightClientError{tag: LightClientTagPhone, msg: "no proof: sign nothing"}
	}
	if len(blockHash) != types.HashLength {
		return nil, &LightClientError{tag: LightClientTagPhone, msg: "block hash must be 32 bytes"}
	}
	var txs [][]byte
	if err := rlp.DecodeBytes(txsRLP, &txs); err != nil {
		return nil, &LightClientError{tag: LightClientTagPhone, msg: "transactions are not an RLP list of byte strings: " + err.Error()}
	}
	v, err := lcproof.PreparePhoneSigning(pins.p, lcproof.Packet{
		HeaderH:      headerHRLP,
		BlockHash:    types.BytesToHash(blockHash),
		Proof:        proof,
		Transactions: txs,
	}, &rec.r)
	if err != nil {
		return nil, wrapLCError(err)
	}
	return &LightClientVerifiedBlock{v: v}, nil
}
