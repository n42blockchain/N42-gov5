// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Cross-client check of the adopted v1.4 draft with the JC and tenure
// amendments (n42-rs docs/V14_SPEC_DRAFT.md at rs commit 958515a15, vectors
// schema n42-v14-draft-vectors-5, file sha256 f6a42ad9...819b; every refusal
// carries a check id, matched through gov5's sentinel errors): every
// vector of testdata/v14_draft_vectors.json is decoded with gov5's own codec,
// re-encoded byte for byte, its preimages are rebuilt from gov5's H2-v4
// domain (h2V4Base), its certificates and signatures are regenerated with
// gov5's blst wrapper from the draft's key rule and compared, and every
// accept/refuse result (with the check that refuses it) is replayed.
//
// gov5 implements V14-3 (FailedAggregateKey, failedAggCache in
// cert_cache.go; v14_fail_cache_test.go runs it), the canonical QC/TC
// decode, and V14-1: the view-report codec and acceptance check are gov5's
// production code (view_report.go). The ProposalV2 kind-8 codec and
// preimage (v14_proposal_v2_test.go) are test-local, written from the
// draft's text.

package hotstuff

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/proto/sync_pb"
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

// v14ReportEntry is one item1_view_report entry. Entries built from a
// report carry its fields; raw negative bodies carry only the body.
type v14ReportEntry struct {
	Member              *uint32 `json:"member"`
	VM                  *uint64 `json:"v_m"`
	CertKind            *uint8  `json:"cert_kind"`
	ChangesHash         string  `json:"changes_hash"`
	Cert                string  `json:"cert"`
	Preimage            string  `json:"preimage"`
	Signature           string  `json:"signature"`
	ResponseBody        string  `json:"response_body"`
	CheckedAgainstNonce string  `json:"checked_against_nonce"`
	Result              struct {
		Accept   bool            `json:"accept"`
		CertView *uint64         `json:"cert_view"`
		Enter    *uint64         `json:"enter"`
		Reason   string          `json:"reason"`
		Check    json.RawMessage `json:"check"`
	} `json:"result"`
}

type v14ProposalCommitCase struct {
	Epoch                       uint64      `json:"epoch"`
	ChangesHash                 string      `json:"changes_hash"`
	JustifyChangesHash          string      `json:"justify_changes_hash"`
	Justify                     v14QCVector `json:"justify"`
	JustifyVoteDomainOK         bool        `json:"justify_vote_domain_ok"`
	JustifyCommitDomainOK       bool        `json:"justify_commit_domain_ok"`
	JustifyCommitDomainWrongOK  bool        `json:"justify_commit_domain_wrong_changes_ok"`
	V2Preimage                  string      `json:"v2_preimage"`
	V2Signature                 string      `json:"v2_signature"`
	ProposalV2WireKind8         string      `json:"proposal_v2_wire_kind8"`
	V2Accept                    bool        `json:"v2_accept"`
	V2RefuseOtherJustifyChanges bool        `json:"v2_refuse_other_justify_changes_hash"`
}

type v14Vectors struct {
	Schema        string   `json:"schema"`
	Generator     string   `json:"generator"`
	KeyDerivation string   `json:"key_derivation"`
	ChainID       uint64   `json:"chain_id"`
	GenesisHash   string   `json:"genesis_hash"`
	Pubkeys       []string `json:"pubkeys"`
	SetID         string   `json:"set_id"`

	SizeCaps struct {
		QCBytes         int `json:"qc_bytes"`
		TCBytes         int `json:"tc_bytes"`
		JCBytes         int `json:"jc_bytes"`
		CertCap         int `json:"cert_cap"`
		ResponseBodyCap int `json:"response_body_cap"`
		RequestBody     int `json:"request_body"`
	} `json:"size_caps_4096_validators"`

	Item1   map[string]json.RawMessage `json:"item1_view_report"`
	Item1T8 map[string]json.RawMessage `json:"item1_view_report_tenure8"`
	VAT     struct {
		Fields          []string             `json:"fields"`
		Rule            string               `json:"rule"`
		Standard104     [][5]json.RawMessage `json:"standard_10_4"`
		Tenure1         [][2]uint64          `json:"tenure1"`
		Tenure8Epoch200 [][2]uint64          `json:"tenure8_epoch200"`
	} `json:"view_after_timeout"`

	Item2 struct {
		View                   uint64                `json:"view"`
		BlockHash              string                `json:"block_hash"`
		Leader                 uint32                `json:"leader"`
		Epoch                  uint64                `json:"epoch"`
		ChangesHash            string                `json:"changes_hash"`
		JustifyChangesHash     string                `json:"justify_changes_hash"`
		JustifyA               v14QCVector           `json:"justify_a"`
		JustifyB               v14QCVector           `json:"justify_b"`
		V2Preimage             string                `json:"v2_preimage"`
		V2Signature            string                `json:"v2_signature"`
		ProposalV2WireKind8    string                `json:"proposal_v2_wire_kind8"`
		SwappedV2Preimage      string                `json:"swapped_v2_preimage"`
		BothJustifyValid       bool                  `json:"both_justify_qcs_valid"`
		V2Accept               bool                  `json:"v2_accept"`
		V2RefuseSwapped        bool                  `json:"v2_refuse_swapped_justify"`
		V13Preimage            string                `json:"v13_preimage"`
		V13Signature           string                `json:"v13_signature"`
		V13PreimageFromSwapped string                `json:"v13_preimage_rebuilt_from_swapped_proposal"`
		V13VerifiesOnSwapped   bool                  `json:"v13_signature_verifies_on_swapped_proposal"`
		V13RefusedUnderV2      bool                  `json:"v13_signature_refused_under_v2"`
		Profile2CommitJustify  v14ProposalCommitCase `json:"profile2_commit_justify"`
	} `json:"item2_proposal_v2"`

	Item3 struct {
		Bad             v14QCVector `json:"bad"`
		GoodOtherBitmap v14QCVector `json:"good_other_bitmap"`
		GoodSameBitmap  v14QCVector `json:"good_same_bitmap"`
	} `json:"item3_failed_aggregate_cache"`
}

// v14Fixture is the decoded file plus what gov5 derives from the common
// inputs: the chain identity, the four secret keys (regenerated from the
// draft's KeyGen rule) and the validator set.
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
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != v14VectorsSHA256 {
		t.Fatalf("vector file sha256 %x, want %s (rs fc80d6a48)", sum, v14VectorsSHA256)
	}
	f := &v14Fixture{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f.v); err != nil {
		t.Fatalf("decode vectors: %v", err)
	}
	if f.v.Schema != "n42-v14-draft-vectors-5" {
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

// v14VectorsSHA256 is the sha256 of testdata/v14_draft_vectors.json as
// adopted (schema 5, check ids; rs 958515a15).
const v14VectorsSHA256 = "2619aac979419f89f918d56e6e6099863c81007a43c77b2363407219c53abeaf"

func v14Signers(idx ...int) []bool {
	out := make([]bool, 4)
	for _, i := range idx {
		out[i] = true
	}
	return out
}

func (f *v14Fixture) aggregate(msg []byte, signers ...int) []byte {
	sigs := make([]common.Signature, 0, len(signers))
	for _, i := range signers {
		sigs = append(sigs, f.sks[i].Sign(msg))
	}
	return bls.AggregateSignatures(sigs).Marshal()
}

// voteQC builds a Vote-domain QC on (view, hash) whose aggregate is over
// signedHash (differs from hash only for a forged QC).
func (f *v14Fixture) voteQC(view uint64, hash, signedHash types.Hash, signers ...int) QuorumCertificate {
	return QuorumCertificate{
		View: view, BlockHash: hash,
		AggregateSignature: f.aggregate(H2V4VoteSigningMessage(f.id, view, signedHash), signers...),
		Signers:            v14Signers(signers...),
	}
}

// commitQC builds a Commit-domain QC with an explicit changes_hash.
func (f *v14Fixture) commitQC(view uint64, hash, changes types.Hash, signers ...int) QuorumCertificate {
	return QuorumCertificate{
		View: view, BlockHash: hash,
		AggregateSignature: f.aggregate(H2V4CommitSigningMessage(f.id, view, hash, changes), signers...),
		Signers:            v14Signers(signers...),
	}
}

func (f *v14Fixture) timeoutCert(view uint64, high QuorumCertificate, signers ...int) TimeoutCertificate {
	return TimeoutCertificate{
		View:               view,
		AggregateSignature: f.aggregate(H2V4TimeoutSigningMessage(f.id, view), signers...),
		Signers:            v14Signers(signers...),
		HighQC:             high,
	}
}

func v14EncQC(t *testing.T, q QuorumCertificate) []byte {
	t.Helper()
	b, err := EncodeQC(&q)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func v14EncTC(t *testing.T, tc TimeoutCertificate) []byte {
	t.Helper()
	b, err := encodeTC(&tc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// v14IsGenesisQC: the canonical genesis QC (view 0, zero hash, empty
// aggregate, empty bitmap). Call on a QC whose bytes passed the canonical
// re-encode check.
func v14IsGenesisQC(q *QuorumCertificate) bool {
	return q.View == 0 && q.BlockHash == (types.Hash{}) && len(q.AggregateSignature) == 0 && len(q.Signers) == 0
}

// verifyEmbedded: an embedded QC (HighQC, justify) is the genesis QC, or
// verifies in the Vote domain, or in the Commit domain with the carried
// changes_hash; refused only after every domain failed.
func (f *v14Fixture) verifyEmbedded(q *QuorumCertificate, changes types.Hash) error {
	if q.View == 0 {
		if v14IsGenesisQC(q) {
			return nil
		}
		return errors.New("view-0 QC that is not the genesis QC")
	}
	errVote := verifyAggregateSignature(q, f.vs, H2V4VoteSigningMessage(f.id, q.View, q.BlockHash), "QC")
	if errVote == nil {
		return nil
	}
	if err := verifyAggregateSignature(q, f.vs, H2V4CommitSigningMessage(f.id, q.View, q.BlockHash, changes), "QC"); err != nil {
		return fmt.Errorf("vote: %v; commit: %v", errVote, err)
	}
	return nil
}

func (f *v14Fixture) setID() []byte {
	var set []byte
	for _, pk := range f.pks {
		set = append(set, pk.Marshal()...)
	}
	return crypto.Keccak256(set)
}

// v14FailKey is the production V14-3 key (FailedAggregateKey) over the
// canonical bitmap bytes; the set_id passed in is the test-local one, so
// TestV14DraftFailedAggregateCache also checks ValidatorSet.SetID.
func v14FailKey(setID, msg []byte, qc *QuorumCertificate) []byte {
	k := FailedAggregateKey(types.BytesToHash(setID), msg, qc.AggregateSignature, packBoolBitmap(qc.Signers))
	return k[:]
}

// checkQCVector decodes a QC vector with gov5's codec, re-encodes it and
// checks its fields, its Vote-domain aggregate flag and its cache key.
func (f *v14Fixture) checkQCVector(t *testing.T, name string, q v14QCVector) *QuorumCertificate {
	t.Helper()
	raw := v14Hex(t, name+".ssz", q.SSZ)
	qc, err := DecodeQC(raw)
	if err != nil {
		t.Fatalf("%s: gov5 DecodeQC: %v", name, err)
	}
	v14Bytes(t, name+" re-encoded by gov5", v14EncQC(t, *qc), raw)
	if qc.View != q.View {
		t.Errorf("%s view: expected %d, got %d", name, q.View, qc.View)
	}
	if qc.BlockHash != v14Hash(t, name+".block_hash", q.BlockHash) {
		t.Errorf("%s block_hash: expected %s, got %s", name, q.BlockHash, qc.BlockHash.Hex())
	}
	v14Bytes(t, name+" aggregate_signature", qc.AggregateSignature, v14Hex(t, name+".aggregate_signature", q.AggregateSignature))
	v14Bytes(t, name+" signers_bitmap", packBoolBitmap(qc.Signers), v14Hex(t, name+".signers_bitmap", q.SignersBitmap))
	msg := H2V4VoteSigningMessage(f.id, qc.View, qc.BlockHash)
	err = verifyAggregateSignature(qc, f.vs, msg, "QC")
	if (err == nil) != q.AggregateOK {
		t.Errorf("%s Vote-domain aggregate: expected ok=%v, got %v", name, q.AggregateOK, err)
	}
	v14Bytes(t, name+" cache_key", v14FailKey(f.setID(), msg, qc), v14Hex(t, name+".cache_key", q.CacheKey))
	return qc
}

// ---------------------------------------------------------------------------
// Common inputs and size caps
// ---------------------------------------------------------------------------

func TestV14DraftCommonInputs(t *testing.T) {
	f := loadV14Fixture(t)
	if f.v.ChainID != 1143 {
		t.Errorf("chain_id: expected 1143, got %d", f.v.ChainID)
	}
	if want := v14Keccak("n42-v14-vector-genesis"); f.id.GenesisHash != want {
		t.Errorf("genesis_hash: expected %s, got %s", want.Hex(), f.id.GenesisHash.Hex())
	}
	for i := range f.sks {
		v14Bytes(t, fmt.Sprintf("pk_%d (gov5 KeyGen vs file)", i), f.sks[i].PublicKey().Marshal(), f.pks[i].Marshal())
	}
	v14Bytes(t, "set_id", f.setID(), v14Hex(t, "set_id", f.v.SetID))
}

const (
	v14PhaseProposalV2 byte = 6
	v14ReportFixed          = ViewReportFixed
	v14ReportBodyCap        = ViewReportBodyCap
)

// TestV14DraftSizeCaps recomputes the caps at 4,096 validators with gov5's
// codec (MaxValidators is the largest bitmap gov5 decodes).
func TestV14DraftSizeCaps(t *testing.T) {
	f := loadV14Fixture(t)
	all := make([]bool, MaxValidators)
	for i := range all {
		all[i] = true
	}
	var ff types.Hash
	for i := range ff {
		ff[i] = 0xff
	}
	maxQC := QuorumCertificate{View: ^uint64(0), BlockHash: ff, AggregateSignature: bytes.Repeat([]byte{0xff}, 96), Signers: all}
	qcBytes := v14EncQC(t, maxQC)
	tcBytes := v14EncTC(t, TimeoutCertificate{View: ^uint64(0), AggregateSignature: bytes.Repeat([]byte{0xff}, 96), Signers: all, HighQC: maxQC})
	// The largest JC: f + 1 = 1,366 entries at 4,096 members, all views
	// distinct (one group each).
	need := JCEntriesFor(MaxValidators)
	maxJC := &JoinCertificate{AggregateSignature: bytes.Repeat([]byte{0xff}, 96)}
	for i := 0; i < need; i++ {
		maxJC.Entries = append(maxJC.Entries, JoinCertEntry{Signer: ValidatorIndex(i), View: ViewNumber(i + 1)})
	}
	jcBytes, err := EncodeJC(maxJC)
	if err != nil {
		t.Fatal(err)
	}
	certCap := max(len(qcBytes), len(tcBytes), len(jcBytes))
	c := f.v.SizeCaps
	if need != 1366 || len(jcBytes) != ViewReportJCCap {
		t.Errorf("JC at 4,096: %d entries, %d bytes; gov5 cap %d", need, len(jcBytes), ViewReportJCCap)
	}
	if len(qcBytes) != c.QCBytes || len(tcBytes) != c.TCBytes || len(jcBytes) != c.JCBytes || c.CertCap != certCap ||
		c.ResponseBodyCap != v14ReportFixed+certCap || c.ResponseBodyCap != v14ReportBodyCap || c.RequestBody != 32 {
		t.Errorf("size caps: file qc %d tc %d jc %d cert %d body %d request %d; gov5 computes qc %d tc %d jc %d body %d",
			c.QCBytes, c.TCBytes, c.JCBytes, c.CertCap, c.ResponseBodyCap, c.RequestBody,
			len(qcBytes), len(tcBytes), len(jcBytes), v14ReportFixed+certCap)
	}
}

// ---------------------------------------------------------------------------
// V14-1: signed view report (production codec and acceptance check,
// view_report.go)
// ---------------------------------------------------------------------------

func v14ViewReportPreimage(id H2V4ChainIdentity, nonce types.Hash, vm uint64, kind byte, changes types.Hash, cert []byte) []byte {
	return ViewReportPreimage(id, nonce, vm, kind, changes, cert)
}

func (f *v14Fixture) signReport(signer int, nonce types.Hash, member uint32, vm uint64, kind byte, changes types.Hash, cert []byte) *ViewReport {
	return &ViewReport{
		Version: 1, Member: member, VM: vm, Kind: kind, Changes: changes, Cert: cert,
		Sig: f.sks[signer].Sign(ViewReportPreimage(f.id, nonce, vm, kind, changes, cert)).Marshal(),
	}
}

// checkViewReport runs the production checks 1-5 and returns the
// certificate view the reply contributes to W0.
func (f *v14Fixture) checkViewReport(body []byte, nonce types.Hash, self uint32) (uint64, error) {
	rep, err := VerifyViewReport(body, nonce, ValidatorIndex(self), f.id, f.vs, EnterRule{})
	if err != nil {
		return 0, err
	}
	return rep.CertView, nil
}

// v14RsCheck maps n42-rs's refusal reason (check_report in the generator)
// to the draft's check number.
func v14RsCheck(reason string) error {
	switch {
	case strings.HasPrefix(reason, "body "), reason == "truncated", strings.HasPrefix(reason, "version "),
		reason == "trailing bytes":
		return ErrViewReportDecode
	case reason == "not a member":
		return ErrViewReportMember
	case reason == "signature", reason == "bad signature encoding":
		return ErrViewReportSig
	case strings.HasPrefix(reason, "bound: "):
		return ErrViewReportBound
	default: // cert: ..., non-canonical, changes_hash, certificate, TC ..., cert_kind
		return ErrViewReportCert
	}
}

// v14CheckIDs maps gov5's refusal sentinels to the draft's check ids
// (schema 5, n42-rs Refusal::check), most specific first.
var v14CheckIDs = []struct {
	err error
	id  string
}{
	{ErrViewReportOverCap, "over_cap"}, {ErrViewReportBodyLength, "body_length"}, {ErrViewReportVersion, "version"},
	{ErrViewReportMember, "non_member"}, {ErrViewReportSig, "signature"},
	{ErrViewReportUnknownKind, "unknown_kind"}, {ErrViewReportChangesHash, "changes_hash"},
	{ErrViewReportCertEncoding, "cert_encoding"}, {ErrViewReportQCAggregate, "qc_aggregate"},
	{ErrViewReportTCAggregate, "tc_aggregate"}, {ErrViewReportTCHighQC, "tc_high_qc"},
	{ErrJCTruncated, "jc_length"}, {ErrJCTrailing, "jc_length"}, {ErrJCNoGroup, "jc_no_group"},
	{ErrJCEmptyGroup, "jc_empty_group"}, {ErrJCViewsOrder, "jc_view_order"}, {ErrJCSignersOrder, "jc_signer_order"},
	{ErrJCDuplicate, "jc_duplicate"}, {ErrJCCount, "jc_count"}, {ErrJCNonMember, "jc_non_member"},
	{ErrJCViewZero, "jc_view_zero"}, {ErrJCAggregate, "jc_aggregate"},
	{ErrViewReportBound, "bound"},
}

// v14CheckID is the check id of a refusal ("" for none).
func v14CheckID(err error) string {
	for _, c := range v14CheckIDs {
		if errors.Is(err, c.err) {
			return c.id
		}
	}
	return ""
}

// v14CheckMatches reports whether id is the file's check: one id, or one of
// the sorted set of ids that all fail on that input.
func v14CheckMatches(t *testing.T, check json.RawMessage, id string) bool {
	t.Helper()
	var one string
	if json.Unmarshal(check, &one) == nil {
		return one == id
	}
	var set []string
	if err := json.Unmarshal(check, &set); err != nil || len(set) == 0 {
		t.Fatalf("check %s: %v", check, err)
	}
	for _, c := range set {
		if c == id {
			return true
		}
	}
	return false
}

// v14ReportExpect is what gov5 rebuilds independently for a report entry:
// the certificate from its own codec and blst, the report from its fields.
type v14ReportExpect struct {
	signer  int // the key that signs (differs from member for refuse_other_member)
	member  uint32
	vm      uint64
	kind    byte
	changes types.Hash
	cert    []byte
	sigCert []byte // the cert the signature covers, when swapped afterwards
	sigKind byte   // the kind the signature covers, when relabelled afterwards
}

func TestV14DraftViewReport(t *testing.T) {
	f := loadV14Fixture(t)
	var s string
	if err := json.Unmarshal(f.v.Item1["nonce"], &s); err != nil {
		t.Fatal(err)
	}
	nonce := v14Hash(t, "nonce", s)
	if err := json.Unmarshal(f.v.Item1["wrong_nonce"], &s); err != nil {
		t.Fatal(err)
	}
	wrongNonce := v14Hash(t, "wrong_nonce", s)
	if nonce != v14Keccak("n42-v14-vector-nonce") || wrongNonce != v14Keccak("n42-v14-vector-other-nonce") {
		t.Errorf("nonces: %s / %s", nonce.Hex(), wrongNonce.Hex())
	}

	// Certificates, built by gov5.
	h40, h39, h38 := v14Keccak("n42-v14-vector-block-40"), v14Keccak("n42-v14-vector-block-39"), v14Keccak("n42-v14-vector-block-38")
	changes40 := v14Keccak("n42-v14-vector-changes-40")
	qc40 := v14EncQC(t, f.voteQC(40, h40, h40, 0, 1, 2))
	qc39 := f.voteQC(39, h39, h39, 0, 1, 3)
	qc39b := v14EncQC(t, qc39)
	tc40 := v14EncTC(t, f.timeoutCert(40, qc39, 0, 2, 3))
	tc39 := v14EncTC(t, f.timeoutCert(39, f.voteQC(38, h38, h38, 0, 1, 2), 0, 2, 3))
	genesis := v14EncQC(t, GenesisQC())
	if len(genesis) != 52 {
		t.Errorf("genesis QC: expected 52 bytes, gov5 encodes %d", len(genesis))
	}
	tc3g := v14EncTC(t, f.timeoutCert(3, GenesisQC(), 1, 2, 3))
	tc0g := v14EncTC(t, f.timeoutCert(0, GenesisQC(), 1, 2, 3))
	commit40 := v14EncQC(t, f.commitQC(40, h40, changes40, 0, 1, 2))
	var zero types.Hash

	signed := map[string]v14ReportExpect{
		"accept_qc":                                      {signer: 2, member: 2, vm: 41, kind: 1, cert: qc40},
		"refuse_other_member":                            {signer: 1, member: 2, vm: 41, kind: 1, cert: qc40},
		"refuse_swapped_cert":                            {signer: 2, member: 2, vm: 41, kind: 1, cert: qc39b, sigCert: qc40},
		"refuse_low_qc":                                  {signer: 2, member: 2, vm: 41, kind: 1, cert: qc39b},
		"accept_tc":                                      {signer: 1, member: 1, vm: 41, kind: 3, cert: tc40},
		"refuse_tc_relabelled_as_qc":                     {signer: 1, member: 1, vm: 41, kind: 1, cert: tc40, sigKind: 3},
		"refuse_tc_view_0":                               {signer: 3, member: 3, vm: 1, kind: 3, cert: tc0g},
		"refuse_low_tc":                                  {signer: 1, member: 1, vm: 41, kind: 3, cert: tc39},
		"accept_genesis_qc":                              {signer: 0, member: 0, vm: 0, kind: 1, cert: genesis},
		"refuse_genesis_qc_v_m_2":                        {signer: 0, member: 0, vm: 2, kind: 1, cert: genesis},
		"accept_tc_with_genesis_high_qc":                 {signer: 3, member: 3, vm: 4, kind: 3, cert: tc3g},
		"refuse_commit_qc_nonzero_changes_hash_v4":       {signer: 3, member: 3, vm: 41, kind: 2, changes: changes40, cert: commit40},
		"refuse_tc_vote_high_qc_nonzero_changes_hash_v4": {signer: 1, member: 1, vm: 41, kind: 3, changes: changes40, cert: tc40},
		"refuse_commit_qc_wrong_changes_hash":            {signer: 3, member: 3, vm: 41, kind: 2, changes: v14Keccak("n42-v14-vector-other-changes"), cert: commit40},
		"refuse_kind1_nonzero_changes_hash":              {signer: 2, member: 2, vm: 41, kind: 1, changes: changes40, cert: qc40},
		"refuse_unknown_kind":                            {signer: 2, member: 2, vm: 41, kind: 4, cert: qc40},
		"refuse_unknown_kind_5":                          {signer: 2, member: 2, vm: 41, kind: 5, cert: qc40},
	}
	// Kind 4 (JC): m = 2, v_m 41, f + 1 = 2 at n = 4. The canonical ones
	// come from gov5's FormJC + EncodeJC; the refusals that no canonical
	// encoder writes from f.jcGroups.
	mixed := f.jc(t, [2]int{1, 41}, [2]int{3, 43})
	both41 := f.jcAggregate([2]int{1, 41}, [2]int{3, 41})
	jcSigned := map[string][]byte{
		"accept_jc_mixed_views":           mixed,
		"accept_jc_one_view":              f.jc(t, [2]int{0, 41}, [2]int{3, 41}),
		"refuse_jc_f_signers":             f.jc(t, [2]int{1, 41}),
		"refuse_jc_duplicate_signer":      v14JCGroups([]v14JCGroup{{41, []uint16{1}}, {43, []uint16{1}}}, f.jcAggregate([2]int{1, 41}, [2]int{1, 43})),
		"refuse_jc_non_ascending_signers": v14JCGroups([]v14JCGroup{{41, []uint16{3, 1}}}, both41),
		"refuse_jc_views_not_ascending":   v14JCGroups([]v14JCGroup{{43, []uint16{3}}, {41, []uint16{1}}}, mixed[len(mixed)-96:]),
		"refuse_jc_empty_group":           v14JCGroups([]v14JCGroup{{41, []uint16{1, 3}}, {43, nil}}, both41),
		"refuse_jc_bound":                 f.jc(t, [2]int{1, 40}, [2]int{3, 42}),
		"refuse_jc_bad_aggregate":         v14JCGroups([]v14JCGroup{{41, []uint16{1}}, {43, []uint16{3}}}, f.jcAggregate([2]int{1, 41}, [2]int{3, 42})),
		"refuse_jc_view_0":                v14JCGroups([]v14JCGroup{{0, []uint16{0, 3}}}, f.jcAggregate([2]int{0, 41}, [2]int{3, 41})),
		"refuse_jc_signer_not_a_member":   v14JCGroups([]v14JCGroup{{41, []uint16{0, 4}}}, f.jcAggregate([2]int{0, 41}, [2]int{3, 41})),
	}
	for name, cert := range jcSigned {
		signed[name] = v14ReportExpect{signer: 2, member: 2, vm: 41, kind: ViewReportKindJC, cert: cert}
	}
	accept := f.signReport(2, nonce, 2, 41, 1, zero, qc40).Encode()
	overCert := append(append([]byte(nil), qc40...), make([]byte, f.v.SizeCaps.CertCap+1-len(qc40))...)
	padded := append([]byte(nil), qc40...)
	padded[len(padded)-1] |= 0x80 // bitmap count 4: bit 7 is padding
	raw := map[string][]byte{
		"refuse_wrong_nonce":        accept,
		"refuse_version_2":          append([]byte{2}, accept[1:]...),
		"refuse_truncated":          accept[:len(accept)-1],
		"refuse_trailing_byte":      append(append([]byte(nil), accept...), 0),
		"refuse_over_cap":           f.signReport(2, nonce, 2, 41, 1, zero, overCert).Encode(),
		"refuse_bitmap_padding_bit": f.signReport(2, nonce, 2, 41, 1, zero, padded).Encode(),
	}

	var names []string
	for k := range f.v.Item1 {
		if k != "nonce" && k != "wrong_nonce" {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	if len(names) != len(signed)+len(raw) {
		t.Errorf("item1: %d entries in the file, the test knows %d", len(names), len(signed)+len(raw))
	}
	accepts, refuses := 0, 0
	for _, name := range names {
		name := name
		t.Run(name, func(t *testing.T) {
			var e v14ReportEntry
			dec := json.NewDecoder(bytes.NewReader(f.v.Item1[name]))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&e); err != nil {
				t.Fatalf("entry: %v", err)
			}
			body := v14Hex(t, name+".response_body", e.ResponseBody)
			checkNonce := nonce
			if exp, ok := signed[name]; ok {
				if e.Member == nil || e.VM == nil || e.CertKind == nil ||
					*e.Member != exp.member || *e.VM != exp.vm || *e.CertKind != exp.kind {
					t.Errorf("fields: member %v v_m %v kind %v", e.Member, e.VM, e.CertKind)
				}
				v14Bytes(t, "changes_hash", v14Hex(t, "changes_hash", e.ChangesHash), exp.changes[:])
				v14Bytes(t, "cert (gov5 codec + blst)", v14Hex(t, "cert", e.Cert), exp.cert)
				pre := v14ViewReportPreimage(f.id, nonce, exp.vm, exp.kind, exp.changes, exp.cert)
				if len(pre) != 130 {
					t.Errorf("preimage length %d, want 130", len(pre))
				}
				v14Bytes(t, "preimage", pre, v14Hex(t, "preimage", e.Preimage))
				sigCert, sigKind := exp.cert, exp.kind
				if exp.sigCert != nil {
					sigCert = exp.sigCert
				}
				if exp.sigKind != 0 {
					sigKind = exp.sigKind
				}
				sig := f.sks[exp.signer].Sign(v14ViewReportPreimage(f.id, nonce, exp.vm, sigKind, exp.changes, sigCert)).Marshal()
				v14Bytes(t, "signature (gov5 blst)", sig, v14Hex(t, "signature", e.Signature))
				rep := &ViewReport{Version: 1, Member: exp.member, VM: exp.vm, Kind: exp.kind, Changes: exp.changes, Cert: exp.cert, Sig: sig}
				v14Bytes(t, "response_body (test codec)", rep.Encode(), body)
				got, err := DecodeViewReport(body)
				if err != nil {
					t.Fatalf("decode body: %v", err)
				}
				v14Bytes(t, "response_body round trip", got.Encode(), body)
			} else {
				v14Bytes(t, "response_body (rebuilt by gov5)", body, raw[name])
				if name == "refuse_wrong_nonce" {
					checkNonce = v14Hash(t, "checked_against_nonce", e.CheckedAgainstNonce)
					if checkNonce != wrongNonce {
						t.Errorf("checked_against_nonce %s", checkNonce.Hex())
					}
				}
			}

			view, err := f.checkViewReport(body, checkNonce, 99) // the requester is not one of m
			if e.Result.Accept {
				accepts++
				if err != nil || e.Result.CertView == nil || view != *e.Result.CertView {
					t.Errorf("result: expected accept (cert_view %v), gov5 got view %d err %v", e.Result.CertView, view, err)
				}
				return
			}
			refuses++
			want := v14RsCheck(e.Result.Reason)
			if err == nil {
				t.Errorf("result: expected refusal (%q), gov5 accepted (view %d)", e.Result.Reason, view)
			} else if !errors.Is(err, want) {
				t.Errorf("result: rs refuses at %v (%q), gov5 at: %v", want, e.Result.Reason, err)
			} else if strings.HasPrefix(e.Result.Reason, "JC") && !strings.HasSuffix(err.Error(), e.Result.Reason) {
				t.Errorf("result: rs refuses the JC with %q, gov5 with: %v", e.Result.Reason, err)
			} else if id := v14CheckID(err); !v14CheckMatches(t, e.Result.Check, id) {
				t.Errorf("result: rs check %s, gov5 refuses at %q: %v", e.Result.Check, id, err)
			} else {
				t.Logf("refused at %v (rs: %q)", err, e.Result.Reason)
			}
		})
	}
	t.Logf("item1: %d accepted, %d refused", accepts, refuses)

	// gov5-only extras. A node never counts its own reply.
	if _, err := f.checkViewReport(accept, nonce, 2); !errors.Is(err, ErrViewReportMember) {
		t.Errorf("own reply: expected check 2, got %v", err)
	}
	// gov5's codec refuses a padding-bit or trailing-byte QC at decode, as
	// rs's codec does (canonical-encoding MUST).
	if _, err := DecodeQC(padded); !errors.Is(err, ErrNonCanonicalCert) {
		t.Errorf("gov5 DecodeQC on the padding-bit cert: %v, want ErrNonCanonicalCert", err)
	}
	trail := append(append([]byte(nil), qc40...), 0xee)
	if _, err := DecodeQC(trail); !errors.Is(err, sync_pb.ErrTrailingBytes) {
		t.Errorf("gov5 DecodeQC on a cert with a trailing byte: %v, want ErrTrailingBytes", err)
	}
	if _, err := f.checkViewReport(f.signReport(2, nonce, 2, 41, 1, zero, trail).Encode(), nonce, 99); !errors.Is(err, ErrViewReportCert) {
		t.Errorf("trailing-byte cert signed by m: expected check 4, got %v", err)
	}
	// The in-memory [0,0] genesis bitmap is not canonical.
	g00 := append(append([]byte(nil), genesis[:len(genesis)-4]...), 2, 0, 0, 0, 0, 0)
	if _, err := f.checkViewReport(f.signReport(0, nonce, 0, 0, 1, zero, g00).Encode(), nonce, 99); !errors.Is(err, ErrViewReportCert) {
		t.Errorf("genesis QC with a [0,0] bitmap: expected check 4, got %v", err)
	}
	// The TC bytes are exactly NewView.timeout_certificate in gov5's codec,
	// and accept_tc's HighQC is the swapped-cert QC.
	tc, err := decodeTC(tc40)
	if err != nil || !bytes.Equal(v14EncQC(t, tc.HighQC), qc39b) {
		t.Fatalf("accept_tc HighQC is not the view-39 QC: %v", err)
	}
	nvWire, err := EncodeConsensusMsg(&ConsensusMsg{Type: MsgNewView, Payload: &NewViewMsg{
		View: 41, TimeoutCert: *tc, Signature: f.sks[0].Sign([]byte("placeholder")).Marshal(),
	}})
	if err != nil || !bytes.Contains(nvWire, append(binary.LittleEndian.AppendUint32(nil, uint32(len(tc40))), tc40...)) {
		t.Errorf("tc_ssz is not the length-prefixed TC field of a gov5 NewView: %v", err)
	}
}

// jcAggregate aggregates each (signer, view) entry's Timeout signature over
// base(4, view), in the given order.
func (f *v14Fixture) jcAggregate(entries ...[2]int) []byte {
	sigs := make([]common.Signature, 0, len(entries))
	for _, e := range entries {
		sigs = append(sigs, f.sks[e[0]].Sign(H2V4TimeoutSigningMessage(f.id, ViewNumber(e[1]))))
	}
	return bls.AggregateSignatures(sigs).Marshal()
}

// jc builds a canonical JC from (signer, view) entries with gov5's FormJC
// (the signatures aggregated as they are) and EncodeJC.
func (f *v14Fixture) jc(t *testing.T, entries ...[2]int) []byte {
	t.Helper()
	timeouts := make([]*TimeoutMessage, 0, len(entries))
	for _, e := range entries {
		timeouts = append(timeouts, &TimeoutMessage{
			View: ViewNumber(e[1]), Sender: ValidatorIndex(e[0]),
			Signature: f.sks[e[0]].Sign(H2V4TimeoutSigningMessage(f.id, ViewNumber(e[1]))).Marshal(),
		})
	}
	jc, err := FormJC(timeouts)
	if err != nil {
		t.Fatal(err)
	}
	b, err := EncodeJC(jc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type v14JCGroup struct {
	view    uint64
	signers []uint16
}

// v14JCGroups writes groups in the order given (refusal vectors).
func v14JCGroups(groups []v14JCGroup, aggregate []byte) []byte {
	out := binary.LittleEndian.AppendUint16(nil, uint16(len(groups)))
	for _, g := range groups {
		out = binary.LittleEndian.AppendUint64(out, g.view)
		out = binary.LittleEndian.AppendUint16(out, uint16(len(g.signers)))
		for _, s := range g.signers {
			out = binary.LittleEndian.AppendUint16(out, s)
		}
	}
	return append(out, aggregate...)
}
