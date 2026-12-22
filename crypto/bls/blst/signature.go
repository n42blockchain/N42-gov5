//go:build (android || (linux && amd64) || (linux && arm64) || (darwin && amd64) || (darwin && arm64) || (windows && amd64)) && !blst_disabled

package blst

import (
	"bytes"
	"errors"
	"fmt"
	"sync"

	"github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/crypto/rand"

	pkgerrors "github.com/pkg/errors"
	blst "github.com/supranational/blst/bindings/go"
)

var dst = []byte("BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_")

const scalarBytes = 32
const randBitsEntropy = 64

const BLSSignatureLength = 96

// Signature used in the BLS signature scheme.
type Signature struct {
	s *blstSignature
}

// SignatureFromBytes creates a BLS signature from a LittleEndian byte slice.
func SignatureFromBytes(sig []byte) (common.Signature, error) {
	if len(sig) != BLSSignatureLength {
		return nil, fmt.Errorf("signature must be %d bytes", BLSSignatureLength)
	}
	signature := new(blstSignature).Uncompress(sig)
	if signature == nil {
		return nil, pkgerrors.New("could not unmarshal bytes into signature")
	}
	// Group check signature. Do not check for infinity since an aggregated signature
	// could be infinite.
	if !signature.SigValidate(false) {
		return nil, pkgerrors.New("signature not in group")
	}
	return &Signature{s: signature}, nil
}

// AggregateCompressedSignatures converts a list of compressed signatures into a single, aggregated sig.
func AggregateCompressedSignatures(multiSigs [][]byte) (common.Signature, error) {
	signature := new(blstAggregateSignature)
	valid := signature.AggregateCompressed(multiSigs, true)
	if !valid {
		return nil, pkgerrors.New("provided signatures fail the group check and cannot be compressed")
	}
	return &Signature{s: signature.ToAffine()}, nil
}

// MultipleSignaturesFromBytes creates a group of BLS signatures from a LittleEndian 2d-byte slice.
func MultipleSignaturesFromBytes(multiSigs [][]byte) ([]common.Signature, error) {
	if len(multiSigs) == 0 {
		return nil, fmt.Errorf("0 signatures provided to the method")
	}
	for _, s := range multiSigs {
		if len(s) != BLSSignatureLength {
			return nil, fmt.Errorf("signature must be %d bytes", BLSSignatureLength)
		}
	}
	multiSignatures := new(blstSignature).BatchUncompress(multiSigs)
	if len(multiSignatures) == 0 {
		return nil, pkgerrors.New("could not unmarshal bytes into signature")
	}
	if len(multiSignatures) != len(multiSigs) {
		return nil, pkgerrors.Errorf("wanted %d decompressed signatures but got %d", len(multiSigs), len(multiSignatures))
	}
	wrappedSigs := make([]common.Signature, len(multiSignatures))
	for i, signature := range multiSignatures {
		// Group check signature. Do not check for infinity since an aggregated signature
		// could be infinite.
		if !signature.SigValidate(false) {
			return nil, pkgerrors.New("signature not in group")
		}
		copiedSig := signature
		wrappedSigs[i] = &Signature{s: copiedSig}
	}
	return wrappedSigs, nil
}

// Verify a bls signature given a public key, a message.
//
// In IETF draft BLS specification:
// Verify(PK, message, signature) -> VALID or INVALID: a verification
//
//	algorithm that outputs VALID if signature is a valid signature of
//	message under public key PK, and INVALID otherwise.
//
// In the Ethereum proof of stake specification:
// def Verify(PK: BLSPubkey, message: Bytes, signature: BLSSignature) -> bool
func (s *Signature) Verify(pubKey common.PublicKey, msg []byte) bool {
	pk, ok := unwrapPublicKey(pubKey)
	if !ok {
		return false
	}
	// Signature and PKs are assumed to have been validated upon decompression!
	return s.s.Verify(false, pk.p, false, msg, dst)
}

// AggregateVerify verifies each public key against its respective message. This is vulnerable to
// rogue public-key misuse. Each user must provide a proof-of-knowledge of the public key.
//
// Note: The msgs must be distinct. For maximum performance, this method does not ensure distinct
// messages.
//
// In IETF draft BLS specification:
// AggregateVerify((PK_1, message_1), ..., (PK_n, message_n),
//
//	signature) -> VALID or INVALID: an aggregate verification
//	algorithm that outputs VALID if signature is a valid aggregated
//	signature for a collection of public keys and messages, and
//	outputs INVALID otherwise.
//
// In the Ethereum proof of stake specification:
// def AggregateVerify(pairs: Sequence[PK: BLSPubkey, message: Bytes], signature: BLSSignature) -> bool
//
// Deprecated: Use FastAggregateVerify or use this method in spectests only.
func (s *Signature) AggregateVerify(pubKeys []common.PublicKey, msgs [][32]byte) bool {
	size := len(pubKeys)
	if size == 0 {
		return false
	}
	if size != len(msgs) {
		return false
	}
	msgSlices := make([][]byte, len(msgs))
	rawKeys := make([]*blstPublicKey, len(msgs))
	for i := 0; i < size; i++ {
		pk, ok := unwrapPublicKey(pubKeys[i])
		if !ok {
			return false
		}
		msgSlices[i] = msgs[i][:]
		rawKeys[i] = pk.p
	}
	// Signature and PKs are assumed to have been validated upon decompression!
	return s.s.AggregateVerify(false, rawKeys, false, msgSlices, dst)
}

// FastAggregateVerify verifies all the provided public keys with their aggregated signature.
//
// In IETF draft BLS specification:
// FastAggregateVerify(PK_1, ..., PK_n, message, signature) -> VALID
//
//	or INVALID: a verification algorithm for the aggregate of multiple
//	signatures on the same message.  This function is faster than
//	AggregateVerify.
//
// In the Ethereum proof of stake specification:
// def FastAggregateVerify(PKs: Sequence[BLSPubkey], message: Bytes, signature: BLSSignature) -> bool
func (s *Signature) FastAggregateVerify(pubKeys []common.PublicKey, msg [32]byte) bool {
	if len(pubKeys) == 0 {
		return false
	}
	rawKeys := make([]*blstPublicKey, len(pubKeys))
	for i := 0; i < len(pubKeys); i++ {
		pk, ok := unwrapPublicKey(pubKeys[i])
		if !ok {
			return false
		}
		rawKeys[i] = pk.p
	}
	return s.s.FastAggregateVerify(true, rawKeys, msg[:], dst)
}

// Eth2FastAggregateVerify implements a wrapper on top of bls's FastAggregateVerify. It accepts G2_POINT_AT_INFINITY signature
// when pubkeys empty.
//
// Spec code:
// def eth2_fast_aggregate_verify(pubkeys: Sequence[BLSPubkey], message: Bytes32, signature: BLSSignature) -> bool:
//
//	"""
//	Wrapper to ``bls.FastAggregateVerify`` accepting the ``G2_POINT_AT_INFINITY`` signature when ``pubkeys`` is empty.
//	"""
//	if len(pubkeys) == 0 and signature == G2_POINT_AT_INFINITY:
//	    return True
//	return bls.FastAggregateVerify(pubkeys, message, signature)
func (s *Signature) Eth2FastAggregateVerify(pubKeys []common.PublicKey, msg [32]byte) bool {
	if len(pubKeys) == 0 && bytes.Equal(s.Marshal(), common.InfiniteSignature[:]) {
		return true
	}
	return s.FastAggregateVerify(pubKeys, msg)
}

// NewAggregateSignature creates a blank aggregate signature.
func NewAggregateSignature() common.Signature {
	sig := blst.HashToG2([]byte{'m', 'o', 'c', 'k'}, dst).ToAffine()
	return &Signature{s: sig}
}

// AggregateSignatures converts a list of signatures into a single, aggregated sig.
func AggregateSignatures(sigs []common.Signature) common.Signature {
	if len(sigs) == 0 {
		return nil
	}

	rawSigs := make([]*blstSignature, len(sigs))
	for i := 0; i < len(sigs); i++ {
		rawSigs[i] = sigs[i].(*Signature).s
	}

	// Signature and PKs are assumed to have been validated upon decompression!
	signature := new(blstAggregateSignature)
	signature.Aggregate(rawSigs, false)
	return &Signature{s: signature.ToAffine()}
}

// VerifyMultipleSignatures verifies a non-singular set of signatures and its respective pubkeys and messages.
// This method provides a safe way to verify multiple signatures at once. We pick a number randomly from 1 to max
// uint64 and then multiply the signature by it. We continue doing this for all signatures and its respective pubkeys.
// S* = S_1 * r_1 + S_2 * r_2 + ... + S_n * r_n
// P'_{i,j} = P_{i,j} * r_i
// e(S*, G) = \prod_{i=1}^n \prod_{j=1}^{m_i} e(P'_{i,j}, M_{i,j})
// Using this we can verify multiple signatures safely.
func VerifyMultipleSignatures(sigs [][]byte, msgs [][32]byte, pubKeys []common.PublicKey) (bool, error) {
	if len(sigs) == 0 || len(pubKeys) == 0 {
		return false, nil
	}
	length := len(sigs)
	if length != len(pubKeys) || length != len(msgs) {
		return false, pkgerrors.Errorf("provided signatures, pubkeys and messages have differing lengths. S: %d, P: %d,M %d",
			length, len(pubKeys), len(msgs))
	}
	rawSigs := new(blstSignature).BatchUncompress(sigs)
	if len(rawSigs) == 0 {
		return false, pkgerrors.New("could not unmarshal bytes into signature")
	}
	if len(rawSigs) != length {
		return false, pkgerrors.Errorf("wanted %d decompressed signatures but got %d", length, len(rawSigs))
	}
	mulP1Aff := make([]*blstPublicKey, length)
	rawMsgs := make([]blst.Message, length)

	for i := 0; i < length; i++ {
		pk, ok := unwrapPublicKey(pubKeys[i])
		if !ok {
			return false, errUninitializedPublicKey
		}
		mulP1Aff[i] = pk.p
		rawMsgs[i] = msgs[i][:]
	}
	// Secure source of RNG
	randGen := rand.NewGenerator()
	randLock := new(sync.Mutex)

	var randErr error
	randFunc := func(scalar *blst.Scalar) {
		var rbytes [scalarBytes]byte
		randLock.Lock()
		n, err := randGen.Read(rbytes[:])
		randLock.Unlock()
		if err != nil || n != scalarBytes {
			randErr = errors.New("failed to read random bytes for multi-signature verification")
			return
		}
		// Protect against the generator returning 0. Since the scalar value is
		// derived from a big endian byte slice, we take the last byte.
		rbytes[len(rbytes)-1] |= 0x01
		scalar.FromBEndian(rbytes[:])
	}
	dummySig := new(blstSignature)

	// Validate signatures since we uncompress them here. Public keys should already be validated.
	result := dummySig.MultipleAggregateVerify(rawSigs, true, mulP1Aff, false, rawMsgs, dst, randFunc, randBitsEntropy)
	if randErr != nil {
		return false, randErr
	}
	return result, nil
}

// VerifyMultipleSignaturesVarMsg is like VerifyMultipleSignatures but accepts
// variable-length messages (not restricted to [32]byte). Used for consensus
// vote batch verification where messages are 40 or 46 bytes.
func VerifyMultipleSignaturesVarMsg(sigs [][]byte, msgs [][]byte, pubKeys []common.PublicKey) (bool, error) {
	if len(sigs) == 0 || len(pubKeys) == 0 {
		return false, nil
	}
	length := len(sigs)
	if length != len(pubKeys) || length != len(msgs) {
		return false, pkgerrors.Errorf("provided signatures, pubkeys and messages have differing lengths. S: %d, P: %d, M: %d",
			length, len(pubKeys), len(msgs))
	}
	rawSigs := new(blstSignature).BatchUncompress(sigs)
	if len(rawSigs) == 0 {
		return false, pkgerrors.New("could not unmarshal bytes into signature")
	}
	if len(rawSigs) != length {
		return false, pkgerrors.Errorf("wanted %d decompressed signatures but got %d", length, len(rawSigs))
	}
	mulP1Aff := make([]*blstPublicKey, length)
	rawMsgs := make([]blst.Message, length)

	for i := 0; i < length; i++ {
		pk, ok := unwrapPublicKey(pubKeys[i])
		if !ok {
			return false, errUninitializedPublicKey
		}
		mulP1Aff[i] = pk.p
		rawMsgs[i] = msgs[i]
	}
	randGen := rand.NewGenerator()
	randLock := new(sync.Mutex)

	var randErr error
	randFunc := func(scalar *blst.Scalar) {
		var rbytes [scalarBytes]byte
		randLock.Lock()
		n, err := randGen.Read(rbytes[:])
		randLock.Unlock()
		if err != nil || n != scalarBytes {
			randErr = errors.New("failed to read random bytes for multi-signature verification")
			return
		}
		rbytes[len(rbytes)-1] |= 0x01
		scalar.FromBEndian(rbytes[:])
	}
	dummySig := new(blstSignature)
	result := dummySig.MultipleAggregateVerify(rawSigs, true, mulP1Aff, false, rawMsgs, dst, randFunc, randBitsEntropy)
	if randErr != nil {
		return false, randErr
	}
	return result, nil
}

// VerifySameMessageBatch verifies n signatures by n public keys over ONE
// message with a single pairing check (small-exponent batch verification):
// with random non-zero 64-bit coefficients r_i it checks
// e(sum r_i*pk_i, H(msg)) == e(g1, sum r_i*sig_i). A batch that contains an
// invalid signature passes with probability at most 2^-63, so, unlike a
// plain aggregate check, invalid signatures that cancel each other out are
// caught. Signatures and public keys must come from SignatureFromBytes /
// PublicKeyFromBytes (or Sign), which perform the subgroup checks.
func VerifySameMessageBatch(sigs []common.Signature, pubKeys []common.PublicKey, msg []byte) (bool, error) {
	n := len(sigs)
	if n == 0 || n != len(pubKeys) {
		return false, pkgerrors.Errorf("signatures and public keys: %d vs %d", n, len(pubKeys))
	}
	rawSigs := make([]*blstSignature, n)
	rawPks := make([]*blstPublicKey, n)
	for i := 0; i < n; i++ {
		s, ok := sigs[i].(*Signature)
		if !ok || s == nil || s.s == nil {
			return false, pkgerrors.New("uninitialized signature")
		}
		pk, ok := unwrapPublicKey(pubKeys[i])
		if !ok {
			return false, errUninitializedPublicKey
		}
		rawSigs[i], rawPks[i] = s.s, pk.p
	}
	if n == 1 {
		return rawSigs[0].Verify(false, rawPks[0], false, msg, dst), nil
	}
	const coeffBytes = randBitsEntropy / 8
	scalars := make([]byte, n*coeffBytes)
	randGen := rand.NewGenerator()
	if r, err := randGen.Read(scalars); err != nil || r != len(scalars) {
		return false, errors.New("failed to read random bytes for batch verification")
	}
	for i := 0; i < n; i++ {
		scalars[i*coeffBytes] |= 0x01 // non-zero coefficient
	}
	aggSig := blst.P2AffinesMult(rawSigs, scalars, randBitsEntropy)
	aggPk := blst.P1AffinesMult(rawPks, scalars, randBitsEntropy)
	if aggSig == nil || aggPk == nil {
		return false, errors.New("batch verification: multi-scalar multiplication failed")
	}
	return aggSig.ToAffine().Verify(false, aggPk.ToAffine(), false, msg, dst), nil
}

// Marshal a signature into a LittleEndian byte slice.
func (s *Signature) Marshal() []byte {
	return s.s.Compress()
}

// Copy returns a full deep copy of a signature.
func (s *Signature) Copy() common.Signature {
	sign := *s.s
	return &Signature{s: &sign}
}

// VerifyCompressed verifies that the compressed signature and pubkey
// are valid from the message provided.
func VerifyCompressed(signature, pub, msg []byte) bool {
	// Validate signature and PKs since we will uncompress them here
	return new(blstSignature).VerifyCompressed(signature, true, pub, true, msg, dst)
}

// AggregateVerifyMessages is AggregateVerify over messages of any length:
// sig is checked against the pairs (pubKeys[i], msgs[i]). The messages must
// be pairwise distinct (a repeated message is refused, so a caller sums the
// keys that share a message first); every key is a proof-of-possession key
// (POP ciphersuite), which makes the scheme sound. One multi-pairing in all.
func AggregateVerifyMessages(sig common.Signature, pubKeys []common.PublicKey, msgs [][]byte) bool {
	s, ok := sig.(*Signature)
	if !ok || s == nil || s.s == nil || len(pubKeys) == 0 || len(pubKeys) != len(msgs) {
		return false
	}
	seen := make(map[string]struct{}, len(msgs))
	rawKeys := make([]*blstPublicKey, len(pubKeys))
	rawMsgs := make([]blst.Message, len(msgs))
	for i := range pubKeys {
		pk, ok := unwrapPublicKey(pubKeys[i])
		if !ok {
			return false
		}
		if _, dup := seen[string(msgs[i])]; dup {
			return false
		}
		seen[string(msgs[i])] = struct{}{}
		rawKeys[i] = pk.p
		rawMsgs[i] = msgs[i]
	}
	return s.s.AggregateVerify(false, rawKeys, false, rawMsgs, dst)
}
