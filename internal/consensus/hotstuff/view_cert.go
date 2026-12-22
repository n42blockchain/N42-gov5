// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// View certificate by direct request (/rpc/view_cert/1/ssz_snappy, the TC
// gap rule R1): the request and response body codec. Pure functions over
// bytes, so a shared vector file can test them byte for byte.
//
// Request body (8 bytes): view u64 LE.
//
// Response body (integers little-endian), after the status byte 0x00:
//
//	cert_kind (1) ‖ changes_hash (32) ‖ cert_len (u32) ‖ cert
//
// cert_kind and cert reuse the view-report encodings, kinds 1-3 only (a
// Vote-domain QC, a Commit-domain QC with its changes_hash, a TC with the
// changes_hash of a Commit-domain HighQC). The body is not signed: the
// certificate verifies on its own. The status byte 0x03 (RESOURCE_UNAVAILABLE)
// carries no body; the framing lives in internal/p2p/view_cert.go.

package hotstuff

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/types"
)

const (
	// ViewCertRequestSize is the request body: the asker's view, u64 LE.
	ViewCertRequestSize = 8
	// ViewCertFixed is the response body without the certificate.
	ViewCertFixed = 1 + 32 + 4
	// ViewCertCertCap is the largest certificate: a TC at 4,096 validators.
	ViewCertCertCap = 1292
	// ViewCertBodyCap is the largest response body (1,329 bytes).
	ViewCertBodyCap = ViewCertFixed + ViewCertCertCap
)

var (
	// ErrViewCertDecode: a body that breaks the codec (caps, lengths, kind,
	// canonical certificate encoding). It counts against the peer that sent
	// it, as a gossip Reject.
	ErrViewCertDecode = errors.New("view cert: decode")
	// ErrViewCertRequest: a request body that is not exactly 8 bytes.
	ErrViewCertRequest = errors.New("view cert: request")
)

// EncodeViewCertRequest returns the 8-byte request body for view.
func EncodeViewCertRequest(view uint64) []byte {
	return binary.LittleEndian.AppendUint64(make([]byte, 0, ViewCertRequestSize), view)
}

// DecodeViewCertRequest decodes a request body: exactly 8 bytes.
func DecodeViewCertRequest(b []byte) (uint64, error) {
	switch {
	case len(b) > ViewCertRequestSize:
		return 0, fmt.Errorf("%w: %w: body %d bytes above the cap %d", ErrViewCertRequest, ErrViewReportOverCap, len(b), ViewCertRequestSize)
	case len(b) < ViewCertRequestSize:
		return 0, fmt.Errorf("%w: %w: truncated", ErrViewCertRequest, ErrViewReportBodyLength)
	}
	return binary.LittleEndian.Uint64(b), nil
}

// ViewCert is one response body: a certificate of kind 1, 2 or 3.
type ViewCert struct {
	Kind    byte
	Changes types.Hash
	Cert    []byte
}

// Encode returns the body bytes (without the status byte).
func (c *ViewCert) Encode() []byte {
	out := make([]byte, 0, ViewCertFixed+len(c.Cert))
	out = append(out, c.Kind)
	out = append(out, c.Changes[:]...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(c.Cert)))
	return append(out, c.Cert...)
}

// viewCertKindValid: kinds 1-3; the JC (kind 4) is not used.
func viewCertKindValid(kind byte) bool {
	return kind == ViewReportKindQCVote || kind == ViewReportKindQCCommit || kind == ViewReportKindTC
}

// DecodeViewCert decodes a response body: the cap first (before any
// allocation), a known kind, and the exact length cert_len implies (no
// trailing bytes). The certificate itself is decoded by Certificate.
func DecodeViewCert(b []byte) (*ViewCert, error) {
	if len(b) > ViewCertBodyCap {
		return nil, fmt.Errorf("%w: %w: body %d bytes above the cap %d", ErrViewCertDecode, ErrViewReportOverCap, len(b), ViewCertBodyCap)
	}
	if len(b) < ViewCertFixed {
		return nil, fmt.Errorf("%w: %w: truncated", ErrViewCertDecode, ErrViewReportBodyLength)
	}
	c := &ViewCert{Kind: b[0]}
	if !viewCertKindValid(c.Kind) {
		return nil, fmt.Errorf("%w: %w: cert_kind %d", ErrViewCertDecode, ErrViewReportUnknownKind, c.Kind)
	}
	copy(c.Changes[:], b[1:33])
	n := uint64(binary.LittleEndian.Uint32(b[33:37]))
	switch want := uint64(ViewCertFixed) + n; {
	case n > ViewCertCertCap:
		return nil, fmt.Errorf("%w: %w: cert_len %d above the cap %d", ErrViewCertDecode, ErrViewReportOverCap, n, ViewCertCertCap)
	case uint64(len(b)) < want:
		return nil, fmt.Errorf("%w: %w: truncated", ErrViewCertDecode, ErrViewReportBodyLength)
	case uint64(len(b)) > want:
		return nil, fmt.Errorf("%w: %w: trailing bytes", ErrViewCertDecode, ErrViewReportBodyLength)
	}
	c.Cert = append([]byte(nil), b[ViewCertFixed:]...)
	return c, nil
}

// Certificate decodes c.Cert canonically by its kind: a QC for kinds 1 and
// 2 (kind 1 with a zero changes_hash), a TC for kind 3. It verifies no
// signature; the receipt does that through the gossip paths.
func (c *ViewCert) Certificate() (*QuorumCertificate, *TimeoutCertificate, error) {
	switch c.Kind {
	case ViewReportKindQCVote, ViewReportKindQCCommit:
		if c.Kind == ViewReportKindQCVote && c.Changes != (types.Hash{}) {
			return nil, nil, fmt.Errorf("%w: %w must be zero for kind 1", ErrViewCertDecode, ErrViewReportChangesHash)
		}
		qc, err := decodeCanonicalQC(c.Cert)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w: %v", ErrViewCertDecode, ErrViewReportCertEncoding, err)
		}
		return qc, nil, nil
	case ViewReportKindTC:
		tc, err := decodeCanonicalTC(c.Cert)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w: %v", ErrViewCertDecode, ErrViewReportCertEncoding, err)
		}
		return nil, tc, nil
	}
	return nil, nil, fmt.Errorf("%w: %w: cert_kind %d", ErrViewCertDecode, ErrViewReportUnknownKind, c.Kind)
}
