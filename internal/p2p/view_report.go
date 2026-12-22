// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-1 signed view report wire (/rpc/view_report/1/ssz_snappy). Framing as
// the status RPC: request varint(len) ‖ snappy-framed(body), response
// 0x00 ‖ varint(len) ‖ snappy-framed(body), one request and one response
// per stream. The bodies are NOT SSZ despite the suffix (kept for the RPC
// stack): the request is the 32-byte nonce, the response the fixed
// little-endian layout of hotstuff.ViewReport. ViewReportRequest and
// ViewReportBody wrap them in SSZ-shaped types for the encoder.
//
// Caps are checked on the varint before decompressing, and again on the
// decompressed length, which must equal the varint: request exactly 32,
// response at most 1,438 (REPORT_FIXED 146 + a TC at 4,096 validators).

package p2p

import (
	"errors"
	"fmt"
	"io"

	"github.com/golang/snappy"

	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

const (
	// ViewReportMessageName is the V14-1 req/resp message name.
	ViewReportMessageName = "/view_report"
	// RPCViewReportTopicV1 is the protocol id without the encoding suffix.
	RPCViewReportTopicV1 = protocolPrefix + ViewReportMessageName + SchemaVersionV1

	// ViewReportRequestBytes is the request body: the round's nonce.
	ViewReportRequestBytes = 32
	// ViewReportResponseCap is the largest response body: REPORT_FIXED 146
	// plus a JC at 4,096 validators (16,490; 1,438 before the JC amendment).
	ViewReportResponseCap = 16636

	// viewReportSuccess is the only response code that carries a body.
	viewReportSuccess byte = 0x00
)

var (
	// ErrViewReportWire: a frame broke the V14-1 framing or a size cap.
	ErrViewReportWire = errors.New("view report wire")
	// ErrViewReportNoReply: a response code other than 0 (a no-reply).
	ErrViewReportNoReply = errors.New("view report: no reply")
	// ErrViewReportOversize: a declared or decompressed length beyond the
	// cap or the varint -- a provably bad frame (the requester's check 1),
	// as opposed to a truncated or timed-out stream (a no-reply). Always
	// wrapped together with ErrViewReportWire.
	ErrViewReportOversize = errors.New("view report: frame over its cap or its varint")
)

// ViewReportRequest is the request body (the nonce) as an SSZ-shaped type.
type ViewReportRequest struct {
	Nonce [32]byte
}

// MarshalSSZ returns the nonce.
func (r *ViewReportRequest) MarshalSSZ() ([]byte, error) { return append([]byte(nil), r.Nonce[:]...), nil }

// MarshalSSZTo appends the nonce to buf.
func (r *ViewReportRequest) MarshalSSZTo(buf []byte) ([]byte, error) { return append(buf, r.Nonce[:]...), nil }

// SizeSSZ is 32.
func (r *ViewReportRequest) SizeSSZ() int { return ViewReportRequestBytes }

// UnmarshalSSZ takes exactly 32 bytes.
func (r *ViewReportRequest) UnmarshalSSZ(b []byte) error {
	if len(b) != ViewReportRequestBytes {
		return fmt.Errorf("%w: request %d bytes, want %d", ErrViewReportWire, len(b), ViewReportRequestBytes)
	}
	copy(r.Nonce[:], b)
	return nil
}

// ViewReportBody is a response body as an SSZ-shaped type (raw bytes; the
// layout is checked by hotstuff.VerifyViewReport).
type ViewReportBody struct {
	Body []byte
}

// MarshalSSZ returns the body.
func (b *ViewReportBody) MarshalSSZ() ([]byte, error) { return append([]byte(nil), b.Body...), nil }

// MarshalSSZTo appends the body to buf.
func (b *ViewReportBody) MarshalSSZTo(buf []byte) ([]byte, error) { return append(buf, b.Body...), nil }

// SizeSSZ is the body length.
func (b *ViewReportBody) SizeSSZ() int { return len(b.Body) }

// UnmarshalSSZ copies at most ViewReportResponseCap bytes.
func (b *ViewReportBody) UnmarshalSSZ(buf []byte) error {
	if len(buf) > ViewReportResponseCap {
		return fmt.Errorf("%w: response %d bytes above the cap %d", ErrViewReportWire, len(buf), ViewReportResponseCap)
	}
	b.Body = append([]byte(nil), buf...)
	return nil
}

// WriteViewReportRequest writes varint(32) ‖ snappy-framed(nonce).
func WriteViewReportRequest(w io.Writer, nonce [32]byte) error {
	_, err := encoder.EncodeWithMaxLengthLimit(w, &ViewReportRequest{Nonce: nonce}, ViewReportRequestBytes)
	return err
}

// ReadViewReportRequest reads one request: the varint must be exactly 32
// and the stream must end after the frame (the requester closes its write
// side).
func ReadViewReportRequest(r io.Reader) ([32]byte, error) {
	b, err := readExactChunk(r, ViewReportRequestBytes)
	if err != nil {
		return [32]byte{}, err
	}
	var req ViewReportRequest
	if err := req.UnmarshalSSZ(b); err != nil {
		return [32]byte{}, err
	}
	return req.Nonce, nil
}

// WriteViewReportResponse writes 0x00 ‖ varint(len) ‖ snappy-framed(body).
func WriteViewReportResponse(w io.Writer, body []byte) error {
	if len(body) > ViewReportResponseCap {
		return fmt.Errorf("%w: response %d bytes above the cap %d", ErrViewReportWire, len(body), ViewReportResponseCap)
	}
	if _, err := w.Write([]byte{viewReportSuccess}); err != nil {
		return err
	}
	_, err := encoder.EncodeWithMaxLengthLimit(w, &ViewReportBody{Body: body}, ViewReportResponseCap)
	return err
}

// ReadViewReportResponse reads one response: code 0, a varint at most the
// cap (checked before decompressing), exactly that many decompressed bytes,
// then the end of the stream.
func ReadViewReportResponse(r io.Reader) ([]byte, error) {
	var code [1]byte
	if _, err := io.ReadFull(r, code[:]); err != nil {
		return nil, fmt.Errorf("%w: response code: %v", ErrViewReportNoReply, err)
	}
	if code[0] != viewReportSuccess {
		return nil, fmt.Errorf("%w: response code %d", ErrViewReportNoReply, code[0])
	}
	return readExactChunk(r, ViewReportResponseCap)
}

// readExactChunk reads varint(len) ‖ snappy-framed(payload) with len <= cap
// (refused before any decompression) and requires the decompressed payload
// to be exactly len bytes: no more data may follow before the end of the
// stream.
func readExactChunk(r io.Reader, cap uint64) ([]byte, error) {
	var (
		buf [10]byte
		n   int
	)
	for {
		if n == len(buf) {
			return nil, fmt.Errorf("%w: varint too long", ErrViewReportWire)
		}
		if _, err := io.ReadFull(r, buf[n:n+1]); err != nil {
			return nil, fmt.Errorf("%w: varint: %v", ErrViewReportWire, err)
		}
		n++
		if buf[n-1]&0x80 == 0 {
			break
		}
	}
	length, used := encoder.DecodeVarint(buf[:n])
	if used != n {
		return nil, fmt.Errorf("%w: bad varint", ErrViewReportWire)
	}
	if length > cap {
		return nil, fmt.Errorf("%w: %w: length %d above the cap %d", ErrViewReportWire, ErrViewReportOversize, length, cap)
	}
	sr := snappy.NewReader(io.LimitReader(r, int64(snappy.MaxEncodedLen(int(cap))+64)))
	out := make([]byte, length)
	if _, err := io.ReadFull(sr, out); err != nil {
		return nil, fmt.Errorf("%w: payload: %v", ErrViewReportWire, err)
	}
	var extra [1]byte
	switch k, err := sr.Read(extra[:]); {
	case k > 0:
		return nil, fmt.Errorf("%w: %w: decompressed payload longer than the varint %d", ErrViewReportWire, ErrViewReportOversize, length)
	case err != nil && !errors.Is(err, io.EOF):
		return nil, fmt.Errorf("%w: after payload: %v", ErrViewReportWire, err)
	}
	return out, nil
}
