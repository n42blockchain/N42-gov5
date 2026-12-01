// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Cross-client review of the v1.4 DRAFT (n42-rs docs/V14_SPEC_DRAFT.md,
// rs commit 504b3eb96): every vector of testdata/v14_draft_vectors.json is
// decoded with gov5's own codec, re-encoded byte for byte, its preimages are
// rebuilt from gov5's H2-v4 domain (h2V4Base) and its signatures are checked
// with gov5's blst wrapper against the file's public keys.
//
// gov5 implements none of V14-1/2/3. Where the draft defines a new message
// (the view-report response body, the ProposalV2 preimage, the failed-check
// cache key) this file carries a minimal test-local implementation written
// from the draft's text only; nothing here is production code.

package hotstuff

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/crypto/bls/common"
)

// ---------------------------------------------------------------------------
// Vector file
// ---------------------------------------------------------------------------

type v14QCVector struct {
	View               uint64 `json:"view"`
	BlockHash          string `json:"block_hash"`
	AggregateSignature string `json:"aggregate_signature"`
	SignersBitmap      string `json:"signers_bitmap"`
	SSZ                string `json:"ssz"`
	AggregateOK        bool   `json:"aggregate_ok"`
	CacheKey           string `json:"cache_key"`
}

type v14Vectors struct {
	Schema        string   `json:"schema"`
	Generator     string   `json:"generator"`
	KeyDerivation string   `json:"key_derivation"`
	ChainID       uint64   `json:"chain_id"`
	GenesisHash   string   `json:"genesis_hash"`
	Pubkeys       []string `json:"pubkeys"`
	SetID         string   `json:"set_id"`

	Item1 struct {
		Nonce                 string `json:"nonce"`
		Member                uint32 `json:"member"`
		VM                    uint64 `json:"v_m"`
		CertKind              uint8  `json:"cert_kind"`
		CertSSZ               string `json:"cert_ssz"`
		Preimage              string `json:"preimage"`
		Signature             string `json:"signature"`
		ResponseBody          string `json:"response_body"`
		Accept                bool   `json:"accept"`
		RefuseWrongNonce      bool   `json:"refuse_wrong_nonce"`
		RefuseOtherMemberSig  bool   `json:"refuse_other_members_signature"`
		RefuseSwappedCert     bool   `json:"refuse_swapped_certificate"`
		LowCertView           uint64 `json:"low_cert_view"`
		LowCertSigOKViewBelow bool   `json:"low_cert_signature_verifies_but_view_below_v_m_minus_1"`
		TC                    struct {
			Member             uint32 `json:"member"`
			VM                 uint64 `json:"v_m"`
			CertKind           uint8  `json:"cert_kind"`
			TCView             uint64 `json:"tc_view"`
			TCSignersBitmap    string `json:"tc_signers_bitmap"`
			TCAggregateOK      bool   `json:"tc_aggregate_ok"`
			HighQCView         uint64 `json:"high_qc_view"`
			HighQCAggregateOK  bool   `json:"high_qc_aggregate_ok"`
			Cert               string `json:"cert"`
			Preimage           string `json:"preimage"`
			Signature          string `json:"signature"`
			ResponseBody       string `json:"response_body"`
			Accept             bool   `json:"accept"`
			RefuseKindRelabel  bool   `json:"refuse_kind_relabelled_as_qc"`
			LowTCView          uint64 `json:"low_tc_view"`
			LowTCVerifiesBelow bool   `json:"low_tc_verifies_but_view_below_v_m_minus_1"`
		} `json:"tc"`
	} `json:"item1_view_report"`

	Item2 struct {
		View              uint64      `json:"view"`
		BlockHash         string      `json:"block_hash"`
		Leader            uint32      `json:"leader"`
		Epoch             uint64      `json:"epoch"`
		ChangesHash       string      `json:"changes_hash"`
		JustifyA          v14QCVector `json:"justify_a"`
		JustifyB          v14QCVector `json:"justify_b"`
		V13Preimage       string      `json:"v13_preimage"`
		V2Preimage        string      `json:"v2_preimage"`
		V2Signature       string      `json:"v2_signature"`
		ProposalWireKind1 string      `json:"proposal_wire_kind1"`
		SwappedV2Preimage string      `json:"swapped_v2_preimage"`
		BothJustifyValid  bool        `json:"both_justify_qcs_valid"`
		V2Accept          bool        `json:"v2_accept"`
		V2RefuseSwapped   bool        `json:"v2_refuse_swapped_justify"`
		V13SurvivesSwap   bool        `json:"v13_signature_survives_swap"`
		V13RefusedUnderV2 bool        `json:"v13_signature_refused_under_v2"`
	} `json:"item2_proposal_v2"`

	Item3 struct {
		Bad             v14QCVector `json:"bad"`
		GoodOtherBitmap v14QCVector `json:"good_other_bitmap"`
		GoodSameBitmap  v14QCVector `json:"good_same_bitmap"`
	} `json:"item3_failed_aggregate_cache"`
}

// v14Fixture is the decoded file plus what gov5 derives from the common
// inputs: the chain identity, the four secret keys (regenerated from the
// draft's KeyGen rule so the refusal cases the JSON only flags can be built
// here) and the validator set.
type v14Fixture struct {
	v   v14Vectors
	id  H2V4ChainIdentity
	sks []common.SecretKey
	pks []common.PublicKey
	vs  *ValidatorSet
}

func v14Hex(t *testing.T, field, s string) []byte {
	t.Helper()
	if !strings.HasPrefix(s, "0x") {
		t.Fatalf("%s: %q has no 0x prefix", field, s)
	}
	b, err := hex.DecodeString(s[2:])
	if err != nil {
		t.Fatalf("%s: %v", field, err)
	}
	return b
}

func v14Hash(t *testing.T, field, s string) types.Hash {
	t.Helper()
	b := v14Hex(t, field, s)
	if len(b) != 32 {
		t.Fatalf("%s: %d bytes, want 32", field, len(b))
	}
	return types.BytesToHash(b)
}

func v14Keccak(s string) types.Hash { return crypto.Keccak256Hash([]byte(s)) }

func v14Bytes(t *testing.T, field string, got, want []byte) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Errorf("%s mismatch:\n  expected 0x%x\n  got      0x%x", field, want, got)
	}
}

func loadV14Fixture(t *testing.T) *v14Fixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/v14_draft_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	f := &v14Fixture{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f.v); err != nil {
		t.Fatalf("decode vectors: %v", err)
	}
	if f.v.Schema != "n42-v14-draft-vectors-0" {
		t.Fatalf("schema %q", f.v.Schema)
	}
	f.id = H2V4ChainIdentity{ChainID: f.v.ChainID, GenesisHash: v14Hash(t, "genesis_hash", f.v.GenesisHash)}
	if len(f.v.Pubkeys) != 4 {
		t.Fatalf("%d pubkeys, want 4", len(f.v.Pubkeys))
	}
	infos := make([]ValidatorInfo, 0, 4)
	for i := 0; i < 4; i++ {
		ikm := crypto.Keccak256Hash([]byte("n42-v14-vector-key"), []byte{byte(i)})
		sk, err := bls.SecretKeyFromRandom32Byte([32]byte(ikm))
		if err != nil {
			t.Fatalf("KeyGen %d: %v", i, err)
		}
		pk, err := bls.PublicKeyFromBytes(v14Hex(t, "pubkeys", f.v.Pubkeys[i]))
		if err != nil {
			t.Fatalf("pk_%d does not decode: %v", i, err)
		}
		f.sks = append(f.sks, sk)
		f.pks = append(f.pks, pk)
		infos = append(infos, ValidatorInfo{Address: types.Address{byte(i + 1)}, PublicKey: pk})
	}
	f.vs = NewValidatorSet(infos, 1)
	return f
}

// v14SignedQC builds a vote-domain QC on (view, hash) whose aggregate is over
// signedHash (differs from hash only for a forged QC).
func (f *v14Fixture) signedQC(view uint64, hash, signedHash types.Hash, signers ...int) QuorumCertificate {
	msg := H2V4VoteSigningMessage(f.id, view, signedHash)
	return QuorumCertificate{
		View: view, BlockHash: hash,
		AggregateSignature: f.aggregate(msg, signers...),
		Signers:            v14Signers(signers...),
	}
}

func (f *v14Fixture) signedTC(view uint64, high QuorumCertificate, signers ...int) TimeoutCertificate {
	return TimeoutCertificate{
		View:               view,
		AggregateSignature: f.aggregate(H2V4TimeoutSigningMessage(f.id, view), signers...),
		Signers:            v14Signers(signers...),
		HighQC:             high,
	}
}

func (f *v14Fixture) aggregate(msg []byte, signers ...int) []byte {
	sigs := make([]common.Signature, 0, len(signers))
	for _, i := range signers {
		sigs = append(sigs, f.sks[i].Sign(msg))
	}
	return bls.AggregateSignatures(sigs).Marshal()
}

func v14Signers(idx ...int) []bool {
	out := make([]bool, 4)
	for _, i := range idx {
		out[i] = true
	}
	return out
}

// ---------------------------------------------------------------------------
// Common inputs
// ---------------------------------------------------------------------------

func TestV14DraftCommonInputs(t *testing.T) {
	f := loadV14Fixture(t)
	if f.v.ChainID != 1143 {
		t.Errorf("chain_id: expected 1143, got %d", f.v.ChainID)
	}
	if want := v14Keccak("n42-v14-vector-genesis"); f.id.GenesisHash != want {
		t.Errorf("genesis_hash: expected %s, got %s", want.Hex(), f.id.GenesisHash.Hex())
	}
	var set []byte
	for i := range f.sks {
		v14Bytes(t, fmt.Sprintf("pk_%d (gov5 KeyGen vs file)", i), f.sks[i].PublicKey().Marshal(), f.pks[i].Marshal())
		set = append(set, f.pks[i].Marshal()...)
	}
	v14Bytes(t, "set_id", crypto.Keccak256(set), v14Hex(t, "set_id", f.v.SetID))
}

// ---------------------------------------------------------------------------
// V14-1: signed view report (test-local codec and acceptance rule)
// ---------------------------------------------------------------------------

const (
	v14PhaseProposalV2 byte = 6
	v14PhaseViewReport byte = 7
	v14MaxCertLen           = 4096
)

type v14ViewReport struct {
	Version byte
	Member  uint32
	VM      uint64
	Kind    byte
	Cert    []byte
	Sig     []byte
}

// decodeV14ViewReport follows the draft's response table: fixed 18-byte
// head, cert_len <= 4096, a 96-byte signature, exactly that length.
func decodeV14ViewReport(b []byte) (*v14ViewReport, error) {
	if len(b) < 18 {
		return nil, errors.New("view report: truncated head")
	}
	r := &v14ViewReport{
		Version: b[0],
		Member:  binary.LittleEndian.Uint32(b[1:5]),
		VM:      binary.LittleEndian.Uint64(b[5:13]),
		Kind:    b[13],
	}
	if r.Version != 1 {
		return nil, fmt.Errorf("view report: version %d", r.Version)
	}
	n := binary.LittleEndian.Uint32(b[14:18])
	if n > v14MaxCertLen {
		return nil, fmt.Errorf("view report: cert_len %d > %d", n, v14MaxCertLen)
	}
	if uint64(len(b)) != 18+uint64(n)+96 {
		return nil, fmt.Errorf("view report: length %d, want %d", len(b), 18+int(n)+96)
	}
	r.Cert = append([]byte(nil), b[18:18+n]...)
	r.Sig = append([]byte(nil), b[18+n:]...)
	return r, nil
}

func (r *v14ViewReport) encode() []byte {
	out := make([]byte, 18, 18+len(r.Cert)+96)
	out[0] = r.Version
	binary.LittleEndian.PutUint32(out[1:5], r.Member)
	binary.LittleEndian.PutUint64(out[5:13], r.VM)
	out[13] = r.Kind
	binary.LittleEndian.PutUint32(out[14:18], uint32(len(r.Cert)))
	out = append(out, r.Cert...)
	return append(out, r.Sig...)
}

// v14ViewReportPreimage: base(7, v_m) || "N42P1VIEW" || nonce ||
// keccak256(cert_kind || cert), 129 bytes.
func v14ViewReportPreimage(id H2V4ChainIdentity, nonce types.Hash, vm uint64, kind byte, cert []byte) []byte {
	msg := h2V4Base(id, v14PhaseViewReport, vm, 9+32+32)
	msg = append(msg, "N42P1VIEW"...)
	msg = append(msg, nonce[:]...)
	d := crypto.Keccak256([]byte{kind}, cert)
	return append(msg, d...)
}

var (
	errV14NotMember   = errors.New("view report: member not in set or is this node")
	errV14BadSig      = errors.New("view report: signature does not verify")
	errV14BadCert     = errors.New("view report: certificate does not verify")
	errV14CertTooLow  = errors.New("view report: certificate view below v_m - 1")
	errV14UnknownKind = errors.New("view report: unknown cert_kind")
)

// v14CheckViewReport applies the requester rules 1-3 of V14-1 and returns the
// certificate view the reply contributes to W0.
func (f *v14Fixture) checkViewReport(body []byte, nonce types.Hash, self uint32) (uint64, error) {
	r, err := decodeV14ViewReport(body)
	if err != nil {
		return 0, err
	}
	if r.Member >= f.vs.Len() || r.Member == self {
		return 0, errV14NotMember
	}
	pk, err := f.vs.GetPublicKey(ValidatorIndex(r.Member))
	if err != nil {
		return 0, errV14NotMember
	}
	if !VerifyBLSSignature(r.Sig, pk, v14ViewReportPreimage(f.id, nonce, r.VM, r.Kind, r.Cert)) {
		return 0, errV14BadSig
	}
	var certView uint64
	switch r.Kind {
	case 1, 2:
		qc, err := DecodeQC(r.Cert)
		if err != nil {
			return 0, fmt.Errorf("%w: %v", errV14BadCert, err)
		}
		if enc, _ := EncodeQC(qc); !bytes.Equal(enc, r.Cert) {
			return 0, fmt.Errorf("%w: non-canonical QC bytes", errV14BadCert)
		}
		msg := H2V4VoteSigningMessage(f.id, qc.View, qc.BlockHash)
		if r.Kind == 2 {
			msg = H2V4CommitSigningMessage(f.id, qc.View, qc.BlockHash, types.Hash{})
		}
		if err := verifyAggregateSignature(qc, f.vs, msg, "ViewReportQC"); err != nil {
			return 0, fmt.Errorf("%w: %v", errV14BadCert, err)
		}
		certView = qc.View
	case 3:
		tc, err := decodeTC(r.Cert)
		if err != nil {
			return 0, fmt.Errorf("%w: %v", errV14BadCert, err)
		}
		if enc, _ := encodeTC(tc); !bytes.Equal(enc, r.Cert) {
			return 0, fmt.Errorf("%w: non-canonical TC bytes", errV14BadCert)
		}
		if err := verifyTCAgainstMessage(tc, f.vs, H2V4TimeoutSigningMessage(f.id, tc.View)); err != nil {
			return 0, fmt.Errorf("%w: TC: %v", errV14BadCert, err)
		}
		// The draft says only "its HighQC verifies"; the domain is not
		// named. gov5 accepts a HighQC of either domain (verifyQCAnyDomain).
		hq := tc.HighQC
		if err := verifyAggregateSignature(&hq, f.vs, H2V4VoteSigningMessage(f.id, hq.View, hq.BlockHash), "HighQC"); err != nil {
			if err2 := verifyAggregateSignature(&hq, f.vs, H2V4CommitSigningMessage(f.id, hq.View, hq.BlockHash, types.Hash{}), "HighQC"); err2 != nil {
				return 0, fmt.Errorf("%w: HighQC: %v", errV14BadCert, err)
			}
		}
		if hq.View >= tc.View {
			return 0, fmt.Errorf("%w: high_qc.view %d >= tc.view %d", errV14BadCert, hq.View, tc.View)
		}
		certView = tc.View
	default:
		return 0, errV14UnknownKind
	}
	// cert.view >= v_m - 1, written without the u64 underflow at v_m = 0.
	if certView+1 < r.VM {
		return 0, errV14CertTooLow
	}
	return certView, nil
}

func TestV14DraftViewReportQC(t *testing.T) {
	f := loadV14Fixture(t)
	it := f.v.Item1
	nonce := v14Hash(t, "nonce", it.Nonce)
	if want := v14Keccak("n42-v14-vector-nonce"); nonce != want {
		t.Errorf("nonce: expected %s, got %s", want.Hex(), nonce.Hex())
	}
	certBytes := v14Hex(t, "cert_ssz", it.CertSSZ)
	if len(certBytes) != 151 {
		t.Errorf("cert_ssz length: expected 151, got %d", len(certBytes))
	}

	// The certificate: gov5 QC codec, round trip, fields, aggregate.
	qc, err := DecodeQC(certBytes)
	if err != nil {
		t.Fatalf("gov5 DecodeQC(cert_ssz): %v", err)
	}
	enc, _ := EncodeQC(qc)
	v14Bytes(t, "cert_ssz re-encoded by gov5", enc, certBytes)
	if qc.View != 40 || qc.BlockHash != v14Keccak("n42-v14-vector-block-40") {
		t.Errorf("cert: view %d hash %s", qc.View, qc.BlockHash.Hex())
	}
	if fmt.Sprint(qc.Signers) != fmt.Sprint(v14Signers(0, 1, 2)) {
		t.Errorf("cert signers: expected {0,1,2}, got %v", qc.Signers)
	}
	if err := verifyAggregateSignature(qc, f.vs, H2V4VoteSigningMessage(f.id, qc.View, qc.BlockHash), "QC"); err != nil {
		t.Errorf("cert aggregate (Vote domain): %v", err)
	}
	// gov5 regenerates the same deterministic aggregate.
	regen := f.signedQC(40, qc.BlockHash, qc.BlockHash, 0, 1, 2)
	regenBytes, _ := EncodeQC(&regen)
	v14Bytes(t, "cert_ssz regenerated by gov5 blst", regenBytes, certBytes)

	// Preimage.
	pre := v14ViewReportPreimage(f.id, nonce, it.VM, it.CertKind, certBytes)
	if len(pre) != 129 {
		t.Errorf("preimage length: expected 129, got %d", len(pre))
	}
	v14Bytes(t, "item1 preimage", pre, v14Hex(t, "preimage", it.Preimage))

	// Signature: verifies for pk_2 and gov5 produces the same bytes.
	sig := v14Hex(t, "signature", it.Signature)
	if got := VerifyBLSSignature(sig, f.pks[it.Member], pre); got != it.Accept {
		t.Errorf("signature verify for pk_%d: expected %v, got %v", it.Member, it.Accept, got)
	}
	v14Bytes(t, "signature regenerated by gov5 (sk_2)", f.sks[it.Member].Sign(pre).Marshal(), sig)

	// Response body: test-local codec round trip and field check.
	body := v14Hex(t, "response_body", it.ResponseBody)
	if len(body) != 265 {
		t.Errorf("response body length: expected 265, got %d", len(body))
	}
	v14Bytes(t, "response body head", body[:18], v14Hex(t, "head", "0x0102000000290000000000000001"+"97000000"))
	r, err := decodeV14ViewReport(body)
	if err != nil {
		t.Fatalf("decode response body: %v", err)
	}
	if r.Member != it.Member || r.VM != it.VM || r.Kind != it.CertKind {
		t.Errorf("response fields: member %d v_m %d kind %d", r.Member, r.VM, r.Kind)
	}
	v14Bytes(t, "response cert", r.Cert, certBytes)
	v14Bytes(t, "response signature", r.Sig, sig)
	v14Bytes(t, "response body re-encoded", r.encode(), body)
	if _, err := decodeV14ViewReport(append(append([]byte(nil), body...), 0)); err == nil {
		t.Error("response body with a trailing byte decoded")
	}

	const self = 3 // the requester; neither member 1 nor member 2
	// accept
	view, err := f.checkViewReport(body, nonce, self)
	if (err == nil) != it.Accept || view != 40 {
		t.Errorf("accept: expected %v (W0 40), got view %d err %v", it.Accept, view, err)
	}
	// the reply never counts for the member itself
	if _, err := f.checkViewReport(body, nonce, it.Member); !errors.Is(err, errV14NotMember) {
		t.Errorf("own reply: expected errV14NotMember, got %v", err)
	}
	// refuse, wrong nonce
	_, err = f.checkViewReport(body, v14Keccak("n42-v14-vector-other-nonce"), self)
	if errors.Is(err, errV14BadSig) != it.RefuseWrongNonce {
		t.Errorf("wrong nonce: expected refusal %v, got %v", it.RefuseWrongNonce, err)
	}
	// refuse, another member's signature (sk_1 signs, presented as m = 2)
	other := *r
	other.Sig = f.sks[1].Sign(pre).Marshal()
	_, err = f.checkViewReport(other.encode(), nonce, self)
	if errors.Is(err, errV14BadSig) != it.RefuseOtherMemberSig {
		t.Errorf("other member's signature: expected refusal %v, got %v", it.RefuseOtherMemberSig, err)
	}
	// refuse, swapped certificate: genuine view-39 QC {0,1,3} under m's signature
	low := f.signedQC(39, v14Keccak("n42-v14-vector-block-39"), v14Keccak("n42-v14-vector-block-39"), 0, 1, 3)
	if err := verifyAggregateSignature(&low, f.vs, H2V4VoteSigningMessage(f.id, 39, low.BlockHash), "QC"); err != nil {
		t.Fatalf("view-39 QC must be genuine: %v", err)
	}
	lowBytes, _ := EncodeQC(&low)
	swapped := *r
	swapped.Cert = lowBytes
	_, err = f.checkViewReport(swapped.encode(), nonce, self)
	if errors.Is(err, errV14BadSig) != it.RefuseSwappedCert {
		t.Errorf("swapped certificate: expected refusal %v, got %v", it.RefuseSwappedCert, err)
	}
	// refuse, low certificate: m signs the view-39 QC itself
	lowRep := v14ViewReport{Version: 1, Member: it.Member, VM: it.VM, Kind: 1, Cert: lowBytes}
	lowRep.Sig = f.sks[it.Member].Sign(v14ViewReportPreimage(f.id, nonce, it.VM, 1, lowBytes)).Marshal()
	_, err = f.checkViewReport(lowRep.encode(), nonce, self)
	if errors.Is(err, errV14CertTooLow) != it.LowCertSigOKViewBelow || it.LowCertView != 39 {
		t.Errorf("low certificate: expected bound refusal %v, got %v", it.LowCertSigOKViewBelow, err)
	}
	// the Round-1 QC relabelled as a CommitQC (kind 2) breaks m's signature
	relabel := *r
	relabel.Kind = 2
	if _, err := f.checkViewReport(relabel.encode(), nonce, self); !errors.Is(err, errV14BadSig) {
		t.Errorf("QC relabelled as kind 2: expected signature refusal, got %v", err)
	}
}

func TestV14DraftViewReportTC(t *testing.T) {
	f := loadV14Fixture(t)
	it := f.v.Item1.TC
	nonce := v14Hash(t, "nonce", f.v.Item1.Nonce)
	certBytes := v14Hex(t, "tc.cert", it.Cert)
	if len(certBytes) != 270 {
		t.Errorf("tc.cert length: expected 270, got %d", len(certBytes))
	}

	tc, err := decodeTC(certBytes)
	if err != nil {
		t.Fatalf("gov5 decodeTC(tc.cert): %v", err)
	}
	enc, _ := encodeTC(tc)
	v14Bytes(t, "tc.cert re-encoded by gov5", enc, certBytes)
	if tc.View != it.TCView || tc.HighQC.View != it.HighQCView {
		t.Errorf("tc views: expected %d/%d, got %d/%d", it.TCView, it.HighQCView, tc.View, tc.HighQC.View)
	}
	v14Bytes(t, "tc signers bitmap", packBoolBitmap(tc.Signers), v14Hex(t, "tc_signers_bitmap", it.TCSignersBitmap))
	tcErr := verifyTCAgainstMessage(tc, f.vs, H2V4TimeoutSigningMessage(f.id, tc.View))
	if (tcErr == nil) != it.TCAggregateOK {
		t.Errorf("tc aggregate: expected ok=%v, got %v", it.TCAggregateOK, tcErr)
	}
	hq := tc.HighQC
	hqErr := verifyAggregateSignature(&hq, f.vs, H2V4VoteSigningMessage(f.id, hq.View, hq.BlockHash), "HighQC")
	if (hqErr == nil) != it.HighQCAggregateOK {
		t.Errorf("tc high_qc aggregate: expected ok=%v, got %v", it.HighQCAggregateOK, hqErr)
	}
	// The HighQC is the same view-39 QC as item 1's swapped certificate.
	low := f.signedQC(39, v14Keccak("n42-v14-vector-block-39"), v14Keccak("n42-v14-vector-block-39"), 0, 1, 3)
	regen := f.signedTC(40, low, 0, 2, 3)
	regenBytes, _ := encodeTC(&regen)
	v14Bytes(t, "tc.cert regenerated by gov5 blst", regenBytes, certBytes)

	// The TC bytes are exactly NewView.timeout_certificate in gov5's codec.
	nvWire, err := EncodeConsensusMsg(&ConsensusMsg{Type: MsgNewView, Payload: &NewViewMsg{
		View: tc.View + 1, TimeoutCert: *tc, Leader: 0, Signature: f.sks[0].Sign([]byte("placeholder")).Marshal(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	framed := binary.LittleEndian.AppendUint32(nil, uint32(len(certBytes)))
	if !bytes.Contains(nvWire, append(framed, certBytes...)) {
		t.Error("tc.cert is not the length-prefixed TC field of a gov5-encoded NewView")
	}

	pre := v14ViewReportPreimage(f.id, nonce, it.VM, it.CertKind, certBytes)
	v14Bytes(t, "tc preimage", pre, v14Hex(t, "tc.preimage", it.Preimage))
	sig := v14Hex(t, "tc.signature", it.Signature)
	if !VerifyBLSSignature(sig, f.pks[it.Member], pre) {
		t.Errorf("tc signature does not verify for pk_%d", it.Member)
	}
	v14Bytes(t, "tc signature regenerated by gov5 (sk_1)", f.sks[it.Member].Sign(pre).Marshal(), sig)

	body := v14Hex(t, "tc.response_body", it.ResponseBody)
	if len(body) != 384 {
		t.Errorf("tc response body length: expected 384, got %d", len(body))
	}
	r, err := decodeV14ViewReport(body)
	if err != nil {
		t.Fatalf("decode tc response body: %v", err)
	}
	if r.Member != it.Member || r.VM != it.VM || r.Kind != 3 {
		t.Errorf("tc response fields: member %d v_m %d kind %d", r.Member, r.VM, r.Kind)
	}
	v14Bytes(t, "tc response cert", r.Cert, certBytes)
	v14Bytes(t, "tc response body re-encoded", r.encode(), body)

	const self = 3
	view, err := f.checkViewReport(body, nonce, self)
	if (err == nil) != it.Accept || view != 40 {
		t.Errorf("tc accept: expected %v (W0 40), got view %d err %v", it.Accept, view, err)
	}
	// refuse: the same TC bytes relabelled as cert_kind 1
	relabel := *r
	relabel.Kind = 1
	_, err = f.checkViewReport(relabel.encode(), nonce, self)
	if errors.Is(err, errV14BadSig) != it.RefuseKindRelabel {
		t.Errorf("tc relabelled as kind 1: expected signature refusal %v, got %v", it.RefuseKindRelabel, err)
	}
	// refuse: low TC at view 39 (HighQC at 38, signers {0,1,2}) signed by m
	h38 := v14Keccak("n42-v14-vector-block-38")
	tc39 := f.signedTC(39, f.signedQC(38, h38, h38, 0, 1, 2), 0, 2, 3)
	tc39Bytes, _ := encodeTC(&tc39)
	lowRep := v14ViewReport{Version: 1, Member: it.Member, VM: it.VM, Kind: 3, Cert: tc39Bytes}
	lowRep.Sig = f.sks[it.Member].Sign(v14ViewReportPreimage(f.id, nonce, it.VM, 3, tc39Bytes)).Marshal()
	_, err = f.checkViewReport(lowRep.encode(), nonce, self)
	if errors.Is(err, errV14CertTooLow) != it.LowTCVerifiesBelow || it.LowTCView != 39 {
		t.Errorf("low TC: expected bound refusal %v, got %v", it.LowTCVerifiesBelow, err)
	}
}

// ---------------------------------------------------------------------------
// V14-2: ProposalV2 preimage (test-local)
// ---------------------------------------------------------------------------

// v14ProposalV2Preimage follows the draft's 264-byte table.
func v14ProposalV2Preimage(id H2V4ChainIdentity, p *Proposal, epoch uint64, changes types.Hash) []byte {
	justify, _ := EncodeQC(&p.JustifyQC)
	msg := h2V4Base(id, v14PhaseProposalV2, p.View, 208)
	msg = binary.LittleEndian.AppendUint64(msg, epoch)
	msg = append(msg, p.BlockHash[:]...)
	msg = append(msg, changes[:]...)
	msg = binary.LittleEndian.AppendUint64(msg, p.JustifyQC.View)
	msg = append(msg, p.JustifyQC.BlockHash[:]...)
	msg = append(msg, crypto.Keccak256(justify)...)
	if p.PrepareQC != nil {
		prep, _ := EncodeQC(p.PrepareQC)
		msg = append(msg, crypto.Keccak256(prep)...)
	} else {
		msg = append(msg, make([]byte, 32)...)
	}
	return append(msg, p.TxRootHash[:]...)
}

func (f *v14Fixture) checkQCVector(t *testing.T, name string, q v14QCVector) *QuorumCertificate {
	t.Helper()
	raw := v14Hex(t, name+".ssz", q.SSZ)
	qc, err := DecodeQC(raw)
	if err != nil {
		t.Fatalf("%s: gov5 DecodeQC: %v", name, err)
	}
	enc, _ := EncodeQC(qc)
	v14Bytes(t, name+" re-encoded by gov5", enc, raw)
	if qc.View != q.View {
		t.Errorf("%s view: expected %d, got %d", name, q.View, qc.View)
	}
	if qc.BlockHash != v14Hash(t, name+".block_hash", q.BlockHash) {
		t.Errorf("%s block_hash: expected %s, got %s", name, q.BlockHash, qc.BlockHash.Hex())
	}
	v14Bytes(t, name+" aggregate_signature", qc.AggregateSignature, v14Hex(t, name+".aggregate_signature", q.AggregateSignature))
	v14Bytes(t, name+" signers_bitmap", packBoolBitmap(qc.Signers), v14Hex(t, name+".signers_bitmap", q.SignersBitmap))
	err = verifyAggregateSignature(qc, f.vs, H2V4VoteSigningMessage(f.id, qc.View, qc.BlockHash), "QC")
	if (err == nil) != q.AggregateOK {
		t.Errorf("%s aggregate: expected ok=%v, got %v", name, q.AggregateOK, err)
	}
	v14Bytes(t, name+" cache_key", v14FailKey(f.setID(), H2V4VoteSigningMessage(f.id, qc.View, qc.BlockHash), qc),
		v14Hex(t, name+".cache_key", q.CacheKey))
	return qc
}

func TestV14DraftProposalV2(t *testing.T) {
	f := loadV14Fixture(t)
	it := f.v.Item2
	block := v14Hash(t, "block_hash", it.BlockHash)
	if block != v14Keccak("n42-v14-vector-block-12") || it.View != 12 || it.Leader != 3 || it.Epoch != 0 {
		t.Errorf("item2 inputs: view %d leader %d epoch %d block %s", it.View, it.Leader, it.Epoch, block.Hex())
	}
	changes := v14Hash(t, "changes_hash", it.ChangesHash)
	parent := v14Keccak("n42-v14-vector-block-11")
	qa := f.checkQCVector(t, "justify_a", it.JustifyA)
	qb := f.checkQCVector(t, "justify_b", it.JustifyB)
	if qa.BlockHash != parent || qb.BlockHash != parent || qa.View != 11 || qb.View != 11 {
		t.Errorf("justify A/B are not view-11 QCs on block-11")
	}
	if !it.BothJustifyValid || !it.JustifyA.AggregateOK || !it.JustifyB.AggregateOK {
		t.Errorf("file flags: both_justify_qcs_valid=%v", it.BothJustifyValid)
	}
	encA, _ := EncodeQC(qa)
	encB, _ := EncodeQC(qb)
	v14Bytes(t, "keccak256(qc_ssz(A))", crypto.Keccak256(encA), v14Hex(t, "draft table", "0xe3034fcb8d2c16d2171e1c3b967fad88245672c85149cc61d17c869d6d893d64"))
	v14Bytes(t, "keccak256(qc_ssz(B))", crypto.Keccak256(encB), v14Hex(t, "draft table", "0xcb0ed31d987fd0ef1d82ac83459fad58947821285e301cee28e2c87c6481c6f8"))

	// The kind-1 proposal message, gov5 codec.
	wire := v14Hex(t, "proposal_wire_kind1", it.ProposalWireKind1)
	msg, err := DecodeConsensusMsg(wire)
	if err != nil {
		t.Fatalf("gov5 DecodeConsensusMsg(proposal_wire_kind1): %v", err)
	}
	if msg.Type != MsgProposal {
		t.Fatalf("message type: expected %d, got %d", MsgProposal, msg.Type)
	}
	reenc, _ := EncodeConsensusMsg(msg)
	v14Bytes(t, "proposal_wire_kind1 re-encoded by gov5", reenc, wire)
	p := msg.Payload.(*Proposal)
	if p.View != it.View || p.BlockHash != block || p.Proposer != it.Leader || p.PrepareQC != nil ||
		p.TxRootHash != v14Keccak("n42-v14-vector-txroot-12") {
		t.Errorf("proposal fields: view %d block %s proposer %d prepare %v tx_root %s",
			p.View, p.BlockHash.Hex(), p.Proposer, p.PrepareQC != nil, p.TxRootHash.Hex())
	}
	pj, _ := EncodeQC(&p.JustifyQC)
	v14Bytes(t, "proposal justify_qc", pj, encA)
	v2Sig := v14Hex(t, "v2_signature", it.V2Signature)
	v14Bytes(t, "proposal signature", p.Signature, v2Sig)

	// v1.3 preimage: gov5's own H2V4ProposalSigningMessage.
	v13Pre := H2V4ProposalSigningMessage(f.id, p.View, p.BlockHash, changes)
	v14Bytes(t, "v13_preimage (gov5 H2V4ProposalSigningMessage)", v13Pre, v14Hex(t, "v13_preimage", it.V13Preimage))

	// V2 preimage from the received fields.
	v2Pre := v14ProposalV2Preimage(f.id, p, it.Epoch, changes)
	if len(v2Pre) != 264 {
		t.Errorf("v2 preimage length: expected 264, got %d", len(v2Pre))
	}
	v14Bytes(t, "v2_preimage", v2Pre, v14Hex(t, "v2_preimage", it.V2Preimage))
	swapped := *p
	swapped.JustifyQC = *qb
	swappedPre := v14ProposalV2Preimage(f.id, &swapped, it.Epoch, changes)
	v14Bytes(t, "swapped_v2_preimage", swappedPre, v14Hex(t, "swapped_v2_preimage", it.SwappedV2Preimage))

	pk := f.pks[it.Leader]
	v14Bytes(t, "v2 signature regenerated by gov5 (sk_3)", f.sks[it.Leader].Sign(v2Pre).Marshal(), v2Sig)
	if got := VerifyBLSSignature(v2Sig, pk, v2Pre); got != it.V2Accept {
		t.Errorf("v2 accept: expected %v, got %v", it.V2Accept, got)
	}
	if got := !VerifyBLSSignature(v2Sig, pk, swappedPre); got != it.V2RefuseSwapped {
		t.Errorf("v2 refuse swapped justify: expected %v, got %v", it.V2RefuseSwapped, got)
	}
	// The v1.3 preimage does not depend on the justify at all, so the swap
	// cannot change it (the residual). The file does not carry the v1.3
	// signature; gov5 makes it (deterministic) from sk_3.
	v13Sig := f.sks[it.Leader].Sign(v13Pre).Marshal()
	swappedV13 := H2V4ProposalSigningMessage(f.id, swapped.View, swapped.BlockHash, changes)
	if got := VerifyBLSSignature(v13Sig, pk, swappedV13); got != it.V13SurvivesSwap {
		t.Errorf("v1.3 signature survives swap: expected %v, got %v", it.V13SurvivesSwap, got)
	}
	if got := !VerifyBLSSignature(v13Sig, pk, v2Pre); got != it.V13RefusedUnderV2 {
		t.Errorf("v1.3 signature refused under V2: expected %v, got %v", it.V13RefusedUnderV2, got)
	}
	// What a gov5 v1.3 follower does with this V2 message: its proposer
	// signature fails gov5's phase-1 check (AM44 item 2's early rejection).
	if VerifyBLSSignature(v2Sig, pk, v13Pre) {
		t.Error("a V2 signature verifies under gov5's v1.3 proposal domain")
	}
}

// ---------------------------------------------------------------------------
// V14-3: failed aggregate cache (test-local)
// ---------------------------------------------------------------------------

func (f *v14Fixture) setID() []byte {
	var set []byte
	for _, pk := range f.pks {
		set = append(set, pk.Marshal()...)
	}
	return crypto.Keccak256(set)
}

// v14FailKey: keccak256("N42V14QCFAIL" || set_id || u32 LE len(msg) || msg ||
// aggregate_signature || signers_bitmap). gov5 does not keep the raw wire
// bitmap after decoding; packBoolBitmap reproduces it for canonical input.
func v14FailKey(setID, msg []byte, qc *QuorumCertificate) []byte {
	return crypto.Keccak256([]byte("N42V14QCFAIL"), setID,
		binary.LittleEndian.AppendUint32(nil, uint32(len(msg))), msg,
		qc.AggregateSignature, packBoolBitmap(qc.Signers))
}

type v14FailCache struct {
	f      *v14Fixture
	failed map[string]struct{}
	checks int // aggregate (pairing) checks actually run
}

func (c *v14FailCache) verify(qc *QuorumCertificate) (ok bool, hit bool) {
	msg := H2V4VoteSigningMessage(c.f.id, qc.View, qc.BlockHash)
	k := string(v14FailKey(c.f.setID(), msg, qc))
	if _, bad := c.failed[k]; bad {
		return false, true
	}
	c.checks++
	if err := verifyAggregateSignature(qc, c.f.vs, msg, "QC"); err != nil {
		c.failed[k] = struct{}{}
		return false, false
	}
	return true, false
}

func TestV14DraftFailedAggregateCache(t *testing.T) {
	f := loadV14Fixture(t)
	it := f.v.Item3
	bad := f.checkQCVector(t, "bad", it.Bad)
	other := f.checkQCVector(t, "good_other_bitmap", it.GoodOtherBitmap)
	same := f.checkQCVector(t, "good_same_bitmap", it.GoodSameBitmap)
	h20 := v14Keccak("n42-v14-vector-block-20")
	for _, q := range []*QuorumCertificate{bad, other, same} {
		if q.View != 20 || q.BlockHash != h20 {
			t.Errorf("item3 QC: view %d block %s", q.View, q.BlockHash.Hex())
		}
	}
	// bad is a {0,1,2} aggregate over the junk hash.
	junk := f.signedQC(20, h20, v14Keccak("n42-v14-vector-junk"), 0, 1, 2)
	v14Bytes(t, "bad aggregate regenerated by gov5", junk.AggregateSignature, bad.AggregateSignature)

	c := &v14FailCache{f: f, failed: map[string]struct{}{}}
	step := func(n int, qc *QuorumCertificate, wantOK, wantHit bool, wantChecks int) {
		t.Helper()
		before := c.checks
		ok, hit := c.verify(qc)
		if ok != wantOK || hit != wantHit || c.checks-before != wantChecks {
			t.Errorf("step %d: ok=%v hit=%v checks=%d, want ok=%v hit=%v checks=%d",
				n, ok, hit, c.checks-before, wantOK, wantHit, wantChecks)
		}
	}
	step(1, bad, false, false, 1)
	step(2, bad, false, true, 0)
	step(3, other, true, false, 1)
	step(4, same, true, false, 1)
	if len(c.failed) != 1 {
		t.Errorf("cache holds %d entries, want 1 (only bad)", len(c.failed))
	}
	c = &v14FailCache{f: f, failed: map[string]struct{}{}} // restart
	step(5, bad, false, false, 1)

	// gov5 today: verifiedCertCache memoizes successes only, so every replay
	// of bad costs one pairing check (V14-3 is not implemented).
	pc := newVerifiedCertCache(16)
	msg := H2V4VoteSigningMessage(f.id, 20, h20)
	before := PairingChecks()
	for i := 0; i < 3; i++ {
		if err := pc.verifyQCCached(bad, f.vs, msg, "QC"); err == nil {
			t.Fatal("bad QC verified")
		}
	}
	if n := PairingChecks() - before; n != 3 {
		t.Logf("gov5 verifiedCertCache: %d pairing checks for 3 replays of bad (expected 3: no failure memo)", n)
	}
}

// TestV14DraftCertCanonicality records two gov5 codec facts the draft does
// not address: DecodeQC ignores bytes after the bitmap field, and the bitmap
// decoder ignores padding bits above the count. Both give a second byte
// string for the same QC, so keccak256(cert_kind || cert) (V14-1) and the
// failure-cache key over the raw bitmap (V14-3) depend on whether a client
// requires canonical bytes. checkViewReport above re-encodes and refuses.
func TestV14DraftCertCanonicality(t *testing.T) {
	f := loadV14Fixture(t)
	cert := v14Hex(t, "cert_ssz", f.v.Item1.CertSSZ)
	qc, err := DecodeQC(append(append([]byte(nil), cert...), 0xee))
	if err != nil {
		t.Fatalf("gov5 DecodeQC refused trailing data (draft review assumed tolerance): %v", err)
	}
	enc, _ := EncodeQC(qc)
	v14Bytes(t, "QC with trailing byte, re-encoded", enc, cert)

	padded := append([]byte(nil), cert...)
	padded[len(padded)-1] |= 0x80 // bit 7: above the 4-validator count
	qc2, err := DecodeQC(padded)
	if err != nil {
		t.Fatalf("gov5 DecodeQC refused a padding bit: %v", err)
	}
	if fmt.Sprint(qc2.Signers) != fmt.Sprint(qc.Signers) {
		t.Errorf("padding bit changed the signers: %v vs %v", qc2.Signers, qc.Signers)
	}
	if err := verifyAggregateSignature(qc2, f.vs, H2V4VoteSigningMessage(f.id, qc2.View, qc2.BlockHash), "QC"); err != nil {
		t.Errorf("padded-bitmap QC no longer verifies: %v", err)
	}

	// Even when m itself signs a non-canonical variant, a requester that
	// re-encodes the certificate refuses it.
	nonce := v14Hash(t, "nonce", f.v.Item1.Nonce)
	for name, c := range map[string][]byte{"trailing": append(append([]byte(nil), cert...), 0xee), "padding": padded} {
		rep := v14ViewReport{Version: 1, Member: 2, VM: 41, Kind: 1, Cert: c}
		rep.Sig = f.sks[2].Sign(v14ViewReportPreimage(f.id, nonce, 41, 1, c)).Marshal()
		if _, err := f.checkViewReport(rep.encode(), nonce, 3); !errors.Is(err, errV14BadCert) {
			t.Errorf("%s variant signed by m: expected non-canonical refusal, got %v", name, err)
		}
	}
}
