// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// View certificate by direct request (/rpc/view_cert/1/ssz_snappy, TC gap
// rule R1). Framing as /rpc/view_report/1 (status framing): request
// varint(8) ‖ snappy-framed(view u64 LE), response
// 0x00 ‖ varint(len) ‖ snappy-framed(body), or the single status byte 0x03
// RESOURCE_UNAVAILABLE (followed by an empty error message, varint 0), one
// request and one response per stream. The body
// layout is hotstuff.ViewCert (cert_kind ‖ changes_hash ‖ cert_len ‖ cert);
// it is not SSZ despite the suffix.
//
// Caps are checked on the varint before decompressing, and again on the
// decompressed length, which must equal the varint: request exactly 8,
// response body at most 1 + 32 + 4 + 1,292 = 1,329 bytes.

package p2p

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

const (
	// ViewCertMessageName is the TC gap rule req/resp message name.
	ViewCertMessageName = "/view_cert"
	// RPCViewCertTopicV1 is the protocol id without the encoding suffix.
	RPCViewCertTopicV1 = protocolPrefix + ViewCertMessageName + SchemaVersionV1

	// ViewCertRequestBytes is the request body: the asker's view, u64 LE.
	ViewCertRequestBytes = 8
	// ViewCertResponseCap is the largest response body: kind, changes_hash,
	// cert_len and a TC at 4,096 validators.
	ViewCertResponseCap = 1 + 32 + 4 + 1292

	// ViewCertResourceUnavailable is the status byte of a server that holds
	// no certificate entering a view above the requested one.
	ViewCertResourceUnavailable byte = 0x03
)

// ErrViewCertUnavailable: the server answered RESOURCE_UNAVAILABLE.
var ErrViewCertUnavailable = errors.New("view cert: resource unavailable")

// ViewCertRequest is the request body as an SSZ-shaped type.
type ViewCertRequest struct {
	View uint64
}

// MarshalSSZ returns view u64 LE.
func (r *ViewCertRequest) MarshalSSZ() ([]byte, error) { return r.MarshalSSZTo(nil) }

// MarshalSSZTo appends view u64 LE to buf.
func (r *ViewCertRequest) MarshalSSZTo(buf []byte) ([]byte, error) {
	return binary.LittleEndian.AppendUint64(buf, r.View), nil
}

// SizeSSZ is 8.
func (r *ViewCertRequest) SizeSSZ() int { return ViewCertRequestBytes }

// UnmarshalSSZ takes exactly 8 bytes.
func (r *ViewCertRequest) UnmarshalSSZ(b []byte) error {
	if len(b) != ViewCertRequestBytes {
		return fmt.Errorf("%w: request %d bytes, want %d", ErrViewReportWire, len(b), ViewCertRequestBytes)
	}
	r.View = binary.LittleEndian.Uint64(b)
	return nil
}

// WriteViewCertRequest writes varint(8) ‖ snappy-framed(view u64 LE).
func WriteViewCertRequest(w io.Writer, view uint64) error {
	_, err := encoder.EncodeWithMaxLengthLimit(w, &ViewCertRequest{View: view}, ViewCertRequestBytes)
	return err
}

// ReadViewCertRequest reads one request: the varint must be exactly 8 and
// the decompressed payload exactly 8 bytes.
func ReadViewCertRequest(r io.Reader) (uint64, error) {
	b, err := readExactChunk(r, ViewCertRequestBytes)
	if err != nil {
		return 0, err
	}
	var req ViewCertRequest
	if err := req.UnmarshalSSZ(b); err != nil {
		return 0, err
	}
	return req.View, nil
}

// WriteViewCertResponse writes 0x00 ‖ varint(len) ‖ snappy-framed(body).
func WriteViewCertResponse(w io.Writer, body []byte) error {
	if len(body) > ViewCertResponseCap {
		return fmt.Errorf("%w: response %d bytes above the cap %d", ErrViewReportWire, len(body), ViewCertResponseCap)
	}
	if _, err := w.Write([]byte{viewReportSuccess}); err != nil {
		return err
	}
	_, err := encoder.EncodeWithMaxLengthLimit(w, &ViewReportBody{Body: body}, ViewCertResponseCap)
	return err
}

// WriteViewCertUnavailable writes the status byte 0x03 and an empty error
// message (varint 0, no snappy frame): 0x03 0x00, as the shared vectors. A
// reader decides on the code byte alone.
func WriteViewCertUnavailable(w io.Writer) error {
	_, err := w.Write([]byte{ViewCertResourceUnavailable, 0})
	return err
}

// ReadViewCertResponse reads one response: 0x03 is ErrViewCertUnavailable
// (decided on the code byte alone; what follows is not read);
// 0x00 is followed by a varint at most the cap (checked before
// decompressing) and exactly that many decompressed bytes, then the end of
// the stream. Any other code is a no-reply (ErrViewReportNoReply).
func ReadViewCertResponse(r io.Reader) ([]byte, error) {
	var code [1]byte
	if _, err := io.ReadFull(r, code[:]); err != nil {
		return nil, fmt.Errorf("%w: response code: %v", ErrViewReportNoReply, err)
	}
	switch code[0] {
	case viewReportSuccess:
		return readExactChunk(r, ViewCertResponseCap)
	case ViewCertResourceUnavailable:
		return nil, ErrViewCertUnavailable
	default:
		return nil, fmt.Errorf("%w: response code %d", ErrViewReportNoReply, code[0])
	}
}
