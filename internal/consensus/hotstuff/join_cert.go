// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// v1.4 join certificate (JC, V14-1 amendment 2026-12-01, n42-rs
// docs/V14_SPEC_DRAFT.md "Join certificate"). A member that enters view w by
// the weak-sync join (handleFutureViewTimeout) holds no QC or TC of w - 1;
// the JC is the certificate it holds instead: the f + 1 verified Timeouts it
// joined on, (signer_i, view_i) with every view_i >= w, combined into one
// aggregate signature. JC.view = min(view_i) - 1.
//
// jc_ssz, the one canonical encoding (integers little-endian):
//
//	g u16 (>= 1) ‖ g × (view u64 ‖ count u16 (>= 1) ‖ count × signer u16) ‖ aggregate (96)
//
// Group views strictly ascending, signers strictly ascending within a group,
// no signer in two groups, exactly f + 1 entries (f = ⌊(n - 1)/3⌋), every
// signer < n, every view >= 1, nothing after the aggregate.

package hotstuff

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"

	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/crypto/bls/common"
)

// JoinCertEntry is one Timeout of a JC: signer's signature over
// base(4, view).
type JoinCertEntry struct {
	Signer ValidatorIndex
	View   ViewNumber
}

// JoinCertificate is a JC. Entries are in canonical order: by view, then by
// signer.
type JoinCertificate struct {
	Entries            []JoinCertEntry
	AggregateSignature []byte
}

// JC refusals: one sentinel per rule, so a caller (and the cross-client
// vector test) maps a refusal to its check by errors.Is, not by text. The
// texts follow the n42-rs generator (decode_jc).
var (
	ErrJCTruncated    = errors.New("JC: truncated")
	ErrJCNoGroup      = errors.New("JC: no group")
	ErrJCViewsOrder   = errors.New("JC: views not ascending")
	ErrJCEmptyGroup   = errors.New("JC: empty group")
	ErrJCDuplicate    = errors.New("JC: duplicate signer")
	ErrJCSignersOrder = errors.New("JC: signers not ascending")
	ErrJCTrailing     = errors.New("JC: trailing bytes")
	ErrJCCount        = errors.New("JC: entry count is not f+1")
	ErrJCNonMember    = errors.New("JC: signer not a member")
	ErrJCViewZero     = errors.New("JC: view 0")
	ErrJCAggregate    = errors.New("JC aggregate")
)

// jcCountError is ErrJCCount with the generator's text
// ("JC: <k> entries, needs f+1 = <need>").
type jcCountError struct{ got, need int }

func (e *jcCountError) Error() string {
	return fmt.Sprintf("JC: %d entries, needs f+1 = %d", e.got, e.need)
}
func (e *jcCountError) Unwrap() error { return ErrJCCount }

// jcAggregateSize is the length of the JC's aggregate (a compressed G2 point).
const jcAggregateSize = 96

// JCEntriesFor is the number of entries a JC carries at n members: f + 1
// with f = ⌊(n - 1)/3⌋.
func JCEntriesFor(n int) int {
	if n < 1 {
		return 1
	}
	return (n-1)/3 + 1
}

// JCSize is the encoded size of a JC with g groups and k entries.
func JCSize(groups, entries int) int { return 2 + 10*groups + 2*entries + jcAggregateSize }

// View is JC.view = min(view_i) - 1. A JC always has an entry with view >= 1.
func (jc *JoinCertificate) View() ViewNumber {
	if jc == nil || len(jc.Entries) == 0 {
		return 0
	}
	low := jc.Entries[0].View
	for _, e := range jc.Entries[1:] {
		if e.View < low {
			low = e.View
		}
	}
	if low == 0 {
		return 0
	}
	return low - 1
}

// Clone returns a deep copy.
func (jc *JoinCertificate) Clone() *JoinCertificate {
	if jc == nil {
		return nil
	}
	return &JoinCertificate{
		Entries:            append([]JoinCertEntry(nil), jc.Entries...),
		AggregateSignature: append([]byte(nil), jc.AggregateSignature...),
	}
}

// sortJCEntries puts entries in canonical order (view, then signer).
func sortJCEntries(entries []JoinCertEntry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].View != entries[j].View {
			return entries[i].View < entries[j].View
		}
		return entries[i].Signer < entries[j].Signer
	})
}

// EncodeJC writes jc_ssz: the entries grouped by ascending view, signers
// ascending in each group, then the aggregate.
func EncodeJC(jc *JoinCertificate) ([]byte, error) {
	if jc == nil || len(jc.Entries) == 0 {
		return nil, errors.New("JC: no entry")
	}
	if len(jc.AggregateSignature) != jcAggregateSize {
		return nil, fmt.Errorf("JC: aggregate is %d bytes", len(jc.AggregateSignature))
	}
	entries := append([]JoinCertEntry(nil), jc.Entries...)
	sortJCEntries(entries)
	type group struct {
		view    ViewNumber
		signers []uint16
	}
	var groups []group
	for _, e := range entries {
		if e.Signer > 0xffff {
			return nil, fmt.Errorf("JC: signer %d above u16", e.Signer)
		}
		if len(groups) == 0 || groups[len(groups)-1].view != e.View {
			groups = append(groups, group{view: e.View})
		}
		g := &groups[len(groups)-1]
		g.signers = append(g.signers, uint16(e.Signer))
	}
	if len(groups) > 0xffff {
		return nil, errors.New("JC: too many groups")
	}
	out := make([]byte, 0, JCSize(len(groups), len(entries)))
	out = binary.LittleEndian.AppendUint16(out, uint16(len(groups)))
	for _, g := range groups {
		out = binary.LittleEndian.AppendUint64(out, g.view)
		out = binary.LittleEndian.AppendUint16(out, uint16(len(g.signers)))
		for _, s := range g.signers {
			out = binary.LittleEndian.AppendUint16(out, s)
		}
	}
	return append(out, jc.AggregateSignature...), nil
}

// DecodeJC decodes jc_ssz against a set of n members and refuses every
// encoding the rules above do not allow. The error texts follow the n42-rs
// generator (decode_jc).
func DecodeJC(b []byte, n int) (*JoinCertificate, error) {
	jc, err := decodeJCLayout(b)
	if err != nil {
		return nil, err
	}
	if need := JCEntriesFor(n); len(jc.Entries) != need {
		return nil, &jcCountError{got: len(jc.Entries), need: need}
	}
	for _, e := range jc.Entries {
		if int(e.Signer) >= n {
			return nil, ErrJCNonMember
		}
		if e.View == 0 {
			return nil, ErrJCViewZero
		}
	}
	return jc, nil
}

// decodeJCLayout is DecodeJC without the checks that need the set (entry
// count, membership) and the view-0 check: the journal stores a JC this
// node formed and re-reads it with the layout rules only.
func decodeJCLayout(b []byte) (*JoinCertificate, error) {
	errTruncated := ErrJCTruncated
	at := 0
	u16 := func() (uint16, bool) {
		if len(b)-at < 2 {
			return 0, false
		}
		v := binary.LittleEndian.Uint16(b[at:])
		at += 2
		return v, true
	}
	groups, ok := u16()
	if !ok {
		return nil, errTruncated
	}
	if groups == 0 {
		return nil, ErrJCNoGroup
	}
	seen := make(map[uint16]struct{})
	var entries []JoinCertEntry
	var lastView ViewNumber
	for g := 0; g < int(groups); g++ {
		if len(b)-at < 8 {
			return nil, errTruncated
		}
		view := binary.LittleEndian.Uint64(b[at:])
		at += 8
		if g > 0 && view <= lastView {
			return nil, ErrJCViewsOrder
		}
		lastView = view
		count, ok := u16()
		if !ok {
			return nil, errTruncated
		}
		if count == 0 {
			return nil, ErrJCEmptyGroup
		}
		for i := 0; i < int(count); i++ {
			signer, ok := u16()
			if !ok {
				return nil, errTruncated
			}
			if _, dup := seen[signer]; dup {
				return nil, ErrJCDuplicate
			}
			if i > 0 && signer < uint16(entries[len(entries)-1].Signer) {
				return nil, ErrJCSignersOrder
			}
			seen[signer] = struct{}{}
			entries = append(entries, JoinCertEntry{Signer: ValidatorIndex(signer), View: view})
		}
	}
	if len(b)-at < jcAggregateSize {
		return nil, errTruncated
	}
	if len(b)-at != jcAggregateSize {
		return nil, ErrJCTrailing
	}
	return &JoinCertificate{Entries: entries, AggregateSignature: append([]byte(nil), b[at:]...)}, nil
}

// VerifyJC checks a decoded JC's aggregate with BLS AggregateVerify over the
// pairs (pk_signer_i, base(4, view_i)): the keys of the signers that share a
// view are summed, then one pairing per distinct view message. The aggregate
// must decode to a G2 point in the subgroup. Every key is a
// proof-of-possession key, so repeated messages are sound.
func VerifyJC(id H2V4ChainIdentity, vs *ValidatorSet, jc *JoinCertificate) error {
	if jc == nil || len(jc.Entries) == 0 {
		return errors.New("JC: no entry")
	}
	if vs == nil {
		return errors.New("JC: no validator set")
	}
	sig, err := bls.SignatureFromBytes(jc.AggregateSignature)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrJCAggregate, err)
	}
	byView := make(map[ViewNumber][]common.PublicKey)
	var views []ViewNumber
	for _, e := range jc.Entries {
		pk, err := vs.GetPublicKey(e.Signer)
		if err != nil {
			return fmt.Errorf("JC: signer %d: %v", e.Signer, err)
		}
		if _, ok := byView[e.View]; !ok {
			views = append(views, e.View)
		}
		byView[e.View] = append(byView[e.View], pk)
	}
	pks := make([]common.PublicKey, len(views))
	msgs := make([][]byte, len(views))
	for i, v := range views {
		pks[i] = bls.AggregateMultiplePubkeys(byView[v])
		msgs[i] = H2V4TimeoutSigningMessage(id, v)
	}
	notePairingCheck()
	if !bls.AggregateVerifyMessages(sig, pks, msgs) {
		return ErrJCAggregate
	}
	return nil
}

// FormJC combines verified Timeouts into a JC: their signatures are
// aggregated as they are (no member signs anything new for a JC). The
// caller passes exactly the Timeouts it joined on.
func FormJC(timeouts []*TimeoutMessage) (*JoinCertificate, error) {
	if len(timeouts) == 0 {
		return nil, errors.New("JC: no timeout")
	}
	raw := make([][]byte, 0, len(timeouts))
	entries := make([]JoinCertEntry, 0, len(timeouts))
	seen := make(map[ValidatorIndex]struct{}, len(timeouts))
	for _, t := range timeouts {
		if t == nil || t.View == 0 {
			return nil, errors.New("JC: timeout at view 0")
		}
		if _, dup := seen[t.Sender]; dup {
			return nil, errors.New("JC: duplicate signer")
		}
		seen[t.Sender] = struct{}{}
		raw = append(raw, t.Signature)
		entries = append(entries, JoinCertEntry{Signer: t.Sender, View: t.View})
	}
	sigs, err := bls.MultipleSignaturesFromBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("JC: %v", err)
	}
	sortJCEntries(entries)
	return &JoinCertificate{Entries: entries, AggregateSignature: bls.AggregateSignatures(sigs).Marshal()}, nil
}
