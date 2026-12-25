// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-1 signed view report (v1.4 spec, AM43's deferred extension): the body
// codec, the signed preimage and the requester's acceptance checks 1-5.
//
// Response body (integers little-endian):
//
//	version(1) = 1 ‖ member m (u32) ‖ v_m (u64) ‖ cert_kind (1) ‖
//	changes_hash (32) ‖ cert_len (u32) ‖ cert ‖ signature (96)
//
// Signed preimage (130 bytes), with m's consensus key:
//
//	base(7, v_m) ‖ "N42VIEWRPT" ‖ nonce ‖ keccak256(cert_kind ‖ changes_hash ‖ cert)

package hotstuff

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
)

const (
	// h2V4ViewReport is the H2-v4 signing phase of a view report (phase 7).
	h2V4ViewReport byte = 7

	// ViewReportVersion is the only body version.
	ViewReportVersion byte = 1

	// ViewReportKindQCVote: a QC in the Vote domain, also the genesis QC.
	ViewReportKindQCVote byte = 1
	// ViewReportKindQCCommit: a QC in the Commit domain with the carried changes_hash.
	ViewReportKindQCCommit byte = 2
	// ViewReportKindTC: a TC; changes_hash belongs to a Commit-domain HighQC.
	ViewReportKindTC byte = 3
	// ViewReportKindJC: a join certificate (join_cert.go); changes_hash is zero.
	ViewReportKindJC byte = 4

	// ViewReportRequestSize is the request body: the round's nonce.
	ViewReportRequestSize = 32
	// ViewReportFixed is the body without the certificate (146 bytes).
	ViewReportFixed = 1 + 4 + 8 + 1 + 32 + 4 + 96
	// ViewReportJCCap is the largest certificate: a JC at 4,096 validators
	// with f + 1 = 1,366 entries, all at distinct views (the TC cap is 1,292,
	// the QC cap 662).
	ViewReportJCCap = 2 + 1366*12 + 96
	// ViewReportBodyCap is the largest body: REPORT_FIXED plus the largest
	// certificate (16,636 bytes; 1,438 before the JC amendment).
	ViewReportBodyCap = ViewReportFixed + ViewReportJCCap
	// ViewReportPreimageSize is the length of the signed preimage.
	ViewReportPreimageSize = 56 + 10 + 32 + 32
)

var viewReportTag = []byte("N42VIEWRPT")

// EnterRule is the chain's view-entry rule (V14-1 tenure amendment): the
// view a certificate lets its holder enter. A QC of view c enters c + 1
// (the genesis QC 1), a TC of view t >= 1 enters VAT(t) =
// ViewAfterTimeout(t, tenure, epochLength, rotate) or, when that is higher,
// the view after its HighQC (ruling 57, EnterTC), a JC enters
// min(view_i) = JC.view + 1. The zero value is tenure 1 (VAT(t) = t + 1).
// The engine's rule is the one viewAfterTC uses.
type EnterRule struct {
	Tenure      uint64
	EpochLength uint64
	Rotate      bool
	RotateFrom  ViewNumber
}

// VAT is ViewAfterTimeout under the rule. For t >= 1 it is >= t + 1 and
// non-decreasing (TestEnterRuleVATSweep).
func (r EnterRule) VAT(t ViewNumber) ViewNumber {
	return ViewAfterTimeout(t, r.Tenure, r.EpochLength, r.Rotate && t >= r.RotateFrom)
}

// Enter is enter(cert) for a certificate of kind and view (kinds as the
// view-report cert_kind; for a JC, view is JC.view). It saturates at the
// last view. For a TC it is the VAT part only: use EnterTC, which counts the
// HighQC too.
func (r EnterRule) Enter(kind byte, view ViewNumber) ViewNumber {
	if kind == ViewReportKindTC {
		return r.VAT(view)
	}
	if view+1 < view {
		return view
	}
	return view + 1
}

// EnterTC is enter() of a TC of view whose HighQC is of view high:
// max(VAT(view), high + 1) (ruling 57). The two views have no relation: a
// verified HighQC enters inside a TC what it enters by itself.
func (r EnterRule) EnterTC(view, high ViewNumber) ViewNumber {
	return max(r.VAT(view), r.Enter(ViewReportKindQCVote, high))
}

// The requester's checks. The check also decides peer scoring: a refusal at
// check 1, 3 or 4 counts like one gossip Reject (ViewReportPenalizes); a
// refusal at check 2 or 5 is dropped without a penalty.
var (
	ErrViewReportDecode = errors.New("view report check 1: decode")
	ErrViewReportMember = errors.New("view report check 2: not a member, or this node")
	ErrViewReportSig    = errors.New("view report check 3: signature")
	ErrViewReportCert   = errors.New("view report check 4: certificate")
	ErrViewReportBound  = errors.New("view report check 5: bound")

	// Finer refusal kinds, wrapped inside the check errors above, one per
	// check id of the draft (schema 5): a caller maps a refusal to its id
	// by errors.Is. The JC's own are in join_cert.go.
	ErrViewReportOverCap      = errors.New("over the body cap")
	ErrViewReportBodyLength   = errors.New("body length")
	ErrViewReportVersion      = errors.New("version")
	ErrViewReportUnknownKind  = errors.New("unknown cert_kind")
	ErrViewReportChangesHash  = errors.New("changes_hash")
	ErrViewReportCertEncoding = errors.New("certificate encoding")
	ErrViewReportQCAggregate  = errors.New("QC aggregate")
	ErrViewReportTCAggregate  = errors.New("TC aggregate")
	ErrViewReportTCHighQC     = errors.New("TC HighQC")
)

// ViewReportPenalizes reports whether a refusal counts against the peer that
// sent the reply (checks 1, 3 and 4: a provably bad message).
func ViewReportPenalizes(err error) bool {
	return errors.Is(err, ErrViewReportDecode) || errors.Is(err, ErrViewReportSig) || errors.Is(err, ErrViewReportCert)
}

// ViewReport is one decoded response body.
type ViewReport struct {
	Version byte
	Member  uint32
	VM      uint64
	Kind    byte
	Changes types.Hash
	Cert    []byte
	Sig     []byte
}

// DecodeViewReport decodes a response body: the cap, version 1, and the
// exact length the cert_len implies (no trailing bytes).
func DecodeViewReport(b []byte) (*ViewReport, error) {
	if len(b) > ViewReportBodyCap {
		return nil, fmt.Errorf("%w: %w: body %d bytes above the cap %d", ErrViewReportDecode, ErrViewReportOverCap, len(b), ViewReportBodyCap)
	}
	if len(b) < ViewReportFixed {
		return nil, fmt.Errorf("%w: %w: truncated", ErrViewReportDecode, ErrViewReportBodyLength)
	}
	r := &ViewReport{
		Version: b[0],
		Member:  binary.LittleEndian.Uint32(b[1:5]),
		VM:      binary.LittleEndian.Uint64(b[5:13]),
		Kind:    b[13],
	}
	if r.Version != ViewReportVersion {
		return nil, fmt.Errorf("%w: %w %d", ErrViewReportDecode, ErrViewReportVersion, r.Version)
	}
	copy(r.Changes[:], b[14:46])
	n := uint64(binary.LittleEndian.Uint32(b[46:50]))
	switch want := 50 + n + 96; {
	case uint64(len(b)) < want:
		return nil, fmt.Errorf("%w: %w: truncated", ErrViewReportDecode, ErrViewReportBodyLength)
	case uint64(len(b)) > want:
		return nil, fmt.Errorf("%w: %w: trailing bytes", ErrViewReportDecode, ErrViewReportBodyLength)
	}
	r.Cert = append([]byte(nil), b[50:50+n]...)
	r.Sig = append([]byte(nil), b[50+n:]...)
	return r, nil
}

// Encode returns the body bytes.
func (r *ViewReport) Encode() []byte {
	out := make([]byte, 0, ViewReportFixed+len(r.Cert))
	out = append(out, r.Version)
	out = binary.LittleEndian.AppendUint32(out, r.Member)
	out = binary.LittleEndian.AppendUint64(out, r.VM)
	out = append(out, r.Kind)
	out = append(out, r.Changes[:]...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(r.Cert)))
	out = append(out, r.Cert...)
	return append(out, r.Sig...)
}

// ViewReportPreimage is the 130-byte message m signs:
// base(7, v_m) ‖ "N42VIEWRPT" ‖ nonce ‖ keccak256(cert_kind ‖ changes_hash ‖ cert).
func ViewReportPreimage(id H2V4ChainIdentity, nonce types.Hash, vm uint64, kind byte, changes types.Hash, cert []byte) []byte {
	msg := h2V4Base(id, h2V4ViewReport, vm, len(viewReportTag)+32+32)
	msg = append(msg, viewReportTag...)
	msg = append(msg, nonce[:]...)
	return append(msg, crypto.Keccak256([]byte{kind}, changes[:], cert)...)
}

// VerifiedViewReport is a reply that passed checks 1-5.
type VerifiedViewReport struct {
	Member   uint32
	VM       uint64
	Kind     byte
	Changes  types.Hash
	CertView ViewNumber
	Enter    ViewNumber          // enter(cert) under the requester's EnterRule
	QC       *QuorumCertificate  // kinds 1 and 2
	TC       *TimeoutCertificate // kind 3
	JC       *JoinCertificate    // kind 4
}

// isCanonicalGenesisQC: view 0, zero hash, empty aggregate, empty bitmap.
// Call on a QC whose bytes passed the canonical re-encode check.
func isCanonicalGenesisQC(q *QuorumCertificate) bool {
	return q.View == 0 && q.BlockHash == (types.Hash{}) && len(q.AggregateSignature) == 0 && len(q.Signers) == 0
}

// decodeCanonicalQC decodes a QC and refuses bytes the codec does not
// re-encode to exactly (trailing bytes, a set padding bit, a bitmap count
// that differs from the set size, the in-memory [0,0] genesis bitmap).
func decodeCanonicalQC(b []byte) (*QuorumCertificate, error) {
	qc, err := DecodeQC(b)
	if err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if enc, err := EncodeQC(qc); err != nil || !bytes.Equal(enc, b) {
		return nil, errors.New("non-canonical QC bytes")
	}
	return qc, nil
}

// decodeCanonicalTC is decodeCanonicalQC for a TC.
func decodeCanonicalTC(b []byte) (*TimeoutCertificate, error) {
	tc, err := decodeTC(b)
	if err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if enc, err := encodeTC(tc); err != nil || !bytes.Equal(enc, b) {
		return nil, errors.New("non-canonical TC bytes")
	}
	return tc, nil
}

// verifyViewReportEmbeddedQC: an embedded QC (a TC's HighQC) is the genesis
// QC, or verifies in the Vote domain, or in the Commit domain with the
// carried changes_hash; it is refused only after every domain failed.
func verifyViewReportEmbeddedQC(id H2V4ChainIdentity, vs *ValidatorSet, q *QuorumCertificate, changes types.Hash) error {
	if q.View == 0 {
		if isCanonicalGenesisQC(q) {
			return nil
		}
		return errors.New("view-0 QC that is not the genesis QC")
	}
	errVote := verifyAggregateSignature(q, vs, H2V4VoteSigningMessage(id, q.View, q.BlockHash), "QC")
	if errVote == nil {
		return nil
	}
	if err := VerifyH2V4CommitQCCarried(id, q, vs, changes); err != nil {
		return fmt.Errorf("vote: %v; commit: %v", errVote, err)
	}
	return nil
}

// viewReportCertVerifier is check 4 for one cert_kind: it decodes r.Cert
// canonically, verifies it and fills out's certificate and CertView.
type viewReportCertVerifier func(id H2V4ChainIdentity, vs *ValidatorSet, r *ViewReport, out *VerifiedViewReport) error

// viewReportCertKinds maps each accepted cert_kind to its check 4. A new
// kind adds an entry here, a candidate in the responder (BuildViewReport)
// and a case in AdoptViewReport.
var viewReportCertKinds = map[byte]viewReportCertVerifier{
	ViewReportKindQCVote:   verifyViewReportQC,
	ViewReportKindQCCommit: verifyViewReportQC,
	ViewReportKindTC:       verifyViewReportTC,
	ViewReportKindJC:       verifyViewReportJC,
}

// verifyViewReportQC is check 4 for kinds 1 and 2: kind 1 carries a zero
// changes_hash and is the genesis QC or verifies in the Vote domain; kind 2
// carries a zero changes_hash too and verifies in the Commit domain over it
// (view > 0): H2-v4 never signs a non-zero one.
func verifyViewReportQC(id H2V4ChainIdentity, vs *ValidatorSet, r *ViewReport, out *VerifiedViewReport) error {
	qc, err := decodeCanonicalQC(r.Cert)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrViewReportCertEncoding, err)
	}
	if r.Changes != (types.Hash{}) {
		// Kind 1 carries none; kind 2 is signed over the zero hash on H2-v4.
		return fmt.Errorf("%w must be zero for kind %d", ErrViewReportChangesHash, r.Kind)
	}
	switch {
	case qc.View == 0:
		if r.Kind != ViewReportKindQCVote || !isCanonicalGenesisQC(qc) {
			return fmt.Errorf("%w: view-0 certificate is not the kind-1 genesis QC", ErrViewReportQCAggregate)
		}
	case r.Kind == ViewReportKindQCVote:
		if err := verifyAggregateSignature(qc, vs, H2V4VoteSigningMessage(id, qc.View, qc.BlockHash), "QC"); err != nil {
			return fmt.Errorf("%w: %v", ErrViewReportQCAggregate, err)
		}
	default:
		if err := VerifyH2V4CommitQCCarried(id, qc, vs, r.Changes); err != nil {
			return fmt.Errorf("%w: %v", ErrViewReportQCAggregate, err)
		}
	}
	out.QC, out.CertView = qc, qc.View
	return nil
}

// verifyViewReportTC is check 4 for kind 3: the TC aggregate over
// base(4, tc.view), tc.view > 0, and the HighQC admissible as an embedded QC
// (genesis, Vote, or Commit over the zero changes_hash; the carried
// changes_hash must be zero). The HighQC's view has no relation to tc.view
// (ruling 57): members that hold the PrepareQC of the view they time out in
// form a TC whose HighQC is of that view.
func verifyViewReportTC(id H2V4ChainIdentity, vs *ValidatorSet, r *ViewReport, out *VerifiedViewReport) error {
	tc, err := decodeCanonicalTC(r.Cert)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrViewReportCertEncoding, err)
	}
	if r.Changes != (types.Hash{}) {
		// A Commit-domain HighQC is signed over the zero hash on H2-v4.
		return fmt.Errorf("%w must be zero for kind 3", ErrViewReportChangesHash)
	}
	if err := verifyTCAgainstMessage(tc, vs, H2V4TimeoutSigningMessage(id, tc.View)); err != nil {
		return fmt.Errorf("%w: %v", ErrViewReportTCAggregate, err)
	}
	if tc.View == 0 {
		return fmt.Errorf("%w: a TC of view 0", ErrViewReportTCHighQC)
	}
	if err := verifyViewReportEmbeddedQC(id, vs, &tc.HighQC, r.Changes); err != nil {
		return fmt.Errorf("%w: %v", ErrViewReportTCHighQC, err)
	}
	out.TC, out.CertView = tc, tc.View
	return nil
}

// verifyViewReportJC is check 4 for kind 4: changes_hash is zero, the JC
// decodes canonically against the set (DecodeJC) and its aggregate
// verifies (VerifyJC). Its view is min(view_i) - 1; check 5 then reads
// min(view_i) >= v_m.
func verifyViewReportJC(id H2V4ChainIdentity, vs *ValidatorSet, r *ViewReport, out *VerifiedViewReport) error {
	if r.Changes != (types.Hash{}) {
		return fmt.Errorf("%w must be zero for kind 4", ErrViewReportChangesHash)
	}
	jc, err := DecodeJC(r.Cert, int(vs.Len()))
	if err != nil {
		return err
	}
	if err := VerifyJC(id, vs, jc); err != nil {
		return err
	}
	out.JC, out.CertView = jc, jc.View()
	return nil
}

// VerifyViewReport applies the requester's checks 1-5 to a reply body,
// in that order, against this round's nonce. self is this node's index in
// vs (a node never counts its own reply); vs is the validator set (Profile
// 1: the genesis set); rule is the genesis's view-entry rule (check 5).
func VerifyViewReport(body []byte, nonce types.Hash, self ValidatorIndex, id H2V4ChainIdentity, vs *ValidatorSet, rule EnterRule) (*VerifiedViewReport, error) {
	// 1. decode.
	r, err := DecodeViewReport(body)
	if err != nil {
		return nil, err
	}
	// 2. m is a member and not this node.
	if vs == nil || r.Member >= vs.Len() || ValidatorIndex(r.Member) == self {
		return nil, ErrViewReportMember
	}
	pk, err := vs.GetPublicKey(ValidatorIndex(r.Member))
	if err != nil {
		return nil, ErrViewReportMember
	}
	// 3. m's signature over this round's preimage.
	if !VerifyBLSSignature(r.Sig, pk, ViewReportPreimage(id, nonce, r.VM, r.Kind, r.Changes, r.Cert)) {
		return nil, ErrViewReportSig
	}
	// 4. the certificate is canonical and verifies, by its kind.
	out := &VerifiedViewReport{Member: r.Member, VM: r.VM, Kind: r.Kind, Changes: r.Changes}
	verify, ok := viewReportCertKinds[r.Kind]
	if !ok {
		return nil, fmt.Errorf("%w: %w: cert_kind %d", ErrViewReportCert, ErrViewReportUnknownKind, r.Kind)
	}
	if err := verify(id, vs, r, out); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrViewReportCert, err)
	}
	// 5. enter(cert) >= v_m (tenure amendment; cert.view + 1 >= v_m at
	// tenure 1). The reason text follows the n42-rs generator.
	out.Enter = rule.Enter(r.Kind, out.CertView)
	if out.TC != nil {
		out.Enter = rule.EnterTC(out.TC.View, out.TC.HighQC.View)
	}
	if out.Enter < r.VM {
		if out.Enter == out.CertView+1 {
			return nil, fmt.Errorf("%w: %d + 1 < %d", ErrViewReportBound, out.CertView, r.VM)
		}
		return nil, fmt.Errorf("%w: enter %d < %d", ErrViewReportBound, out.Enter, r.VM)
	}
	return out, nil
}

// ViewReportRound collects the replies of one round: one nonce sent to every
// member. A reply counts only for the nonce of its own round, and N0 needs
// counted replies from 2f+1 distinct other members of that one
// round; replies of different rounds are never combined.
type ViewReportRound struct {
	voids *voidGuard // refuses a report by its certificate
	nonce types.Hash
	self  ValidatorIndex
	id    H2V4ChainIdentity
	vs    *ValidatorSet
	rule  EnterRule
	need  int
	got   map[uint32]ViewNumber
	n0    ViewNumber
	done  bool
}

// NewViewReportRound starts a round for nonce.
func NewViewReportRound(nonce types.Hash, self ValidatorIndex, id H2V4ChainIdentity, vs *ValidatorSet, rule EnterRule) *ViewReportRound {
	return &ViewReportRound{nonce: nonce, self: self, id: id, vs: vs, rule: rule, need: ViewReportQuorum(vs), got: make(map[uint32]ViewNumber)}
}

// Nonce is the round's nonce.
func (r *ViewReportRound) Nonce() types.Hash { return r.nonce }

// Add verifies one reply body against this round's nonce. It returns the
// verified report (nil and the refusal otherwise). A second reply of the
// same member does not count twice.
func (r *ViewReportRound) Add(body []byte) (*VerifiedViewReport, error) {
	rep, err := VerifyViewReport(body, r.nonce, r.self, r.id, r.vs, r.rule)
	if err == nil {
		err = r.voids.report(rep)
	}
	if err != nil {
		return nil, err
	}
	if _, dup := r.got[rep.Member]; !dup {
		r.got[rep.Member] = rep.Enter
		r.n0 = max(r.n0, rep.Enter)
		if len(r.got) >= r.need {
			r.done = true
		}
	}
	return rep, nil
}

// Senders lists the members counted so far, ascending.
func (r *ViewReportRound) Senders() []uint32 {
	out := make([]uint32, 0, len(r.got))
	for m := range r.got {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Counted is the number of distinct members counted so far.
func (r *ViewReportRound) Counted() int { return len(r.got) }

// N0 returns the highest enter(cert) among the counted replies and whether
// the round is complete (2f+1 distinct other members). At tenure 1 it is
// W0 + 1.
func (r *ViewReportRound) N0() (ViewNumber, bool) { return r.n0, r.done }

// ViewReportQuorum is the number of distinct other members a round needs:
// 2f+1 of the set (not n-f: at n > 3f+1 the spec's bound is 2f+1).
func ViewReportQuorum(vs *ValidatorSet) int {
	return 2*int(vs.FaultTolerance()) + 1
}

// ViewReportFloor is the floor a completed round gives: VAT(N0) (tenure
// amendment; W0 + 2 at tenure 1, and VAT(1) for a genesis-only round),
// never below minFloor (CP1: VAT(q + 1)).
func ViewReportFloor(n0, minFloor ViewNumber, rule EnterRule) ViewNumber {
	return max(rule.VAT(max(n0, 1)), minFloor)
}
