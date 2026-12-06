// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package p2p

import (
	"bytes"
	"errors"
	"testing"

	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

func TestViewCertTopic(t *testing.T) {
	if RPCViewCertTopicV1+"/"+encoder.ProtocolSuffixSSZSnappy != "/rpc/view_cert/1/ssz_snappy" {
		t.Fatalf("protocol id %q", RPCViewCertTopicV1)
	}
	prefix, msg, version, err := TopicDeconstructor(RPCViewCertTopicV1)
	if err != nil || prefix != protocolPrefix || msg != ViewCertMessageName || version != SchemaVersionV1 {
		t.Fatalf("deconstruct: %q %q %q %v", prefix, msg, version, err)
	}
	if err := VerifyTopicMapping(RPCViewCertTopicV1, new(ViewCertRequest)); err != nil {
		t.Fatal(err)
	}
	if ViewCertResponseCap != 1329 {
		t.Fatalf("response cap %d", ViewCertResponseCap)
	}
}

func TestViewCertRequestRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteViewCertRequest(&buf, 0x0102030405060708); err != nil {
		t.Fatal(err)
	}
	if buf.Bytes()[0] != 8 {
		t.Fatalf("varint %d, want 8", buf.Bytes()[0])
	}
	v, err := ReadViewCertRequest(bytes.NewReader(buf.Bytes()))
	if err != nil || v != 0x0102030405060708 {
		t.Fatalf("round trip: %x %v", v, err)
	}
	// The same bytes as the frame of the raw LE body.
	if !bytes.Equal(buf.Bytes(), frame(t, 8, []byte{8, 7, 6, 5, 4, 3, 2, 1})) {
		t.Fatalf("request frame %x", buf.Bytes())
	}
}

func TestViewCertRequestRefusals(t *testing.T) {
	cases := map[string][]byte{
		"short varint":        frame(t, 7, make([]byte, 7)),
		"long varint":         frame(t, 9, make([]byte, 9)),
		"payload longer":      frame(t, 8, make([]byte, 9)),
		"payload shorter":     frame(t, 8, make([]byte, 7)),
		"huge varint":         append(encoder.EncodeVarint(1<<40), 0xff),
		"unterminated varint": bytes.Repeat([]byte{0x80}, 11),
		"empty":               nil,
	}
	for name, b := range cases {
		if _, err := ReadViewCertRequest(bytes.NewReader(b)); !errors.Is(err, ErrViewReportWire) {
			t.Errorf("%s: expected a wire refusal, got %v", name, err)
		}
	}
}

func TestViewCertResponseRoundTripAndCaps(t *testing.T) {
	body := bytes.Repeat([]byte{3}, ViewCertResponseCap)
	var buf bytes.Buffer
	if err := WriteViewCertResponse(&buf, body); err != nil {
		t.Fatal(err)
	}
	if buf.Bytes()[0] != 0 {
		t.Fatalf("response code %d", buf.Bytes()[0])
	}
	got, err := ReadViewCertResponse(&buf)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("round trip: %d bytes, %v", len(got), err)
	}
	if err := WriteViewCertResponse(&bytes.Buffer{}, make([]byte, ViewCertResponseCap+1)); !errors.Is(err, ErrViewReportWire) {
		t.Fatalf("writer accepted a body over the cap: %v", err)
	}

	// RESOURCE_UNAVAILABLE is 0x03 and an empty error message (varint 0);
	// a reader decides on the code byte alone.
	var un bytes.Buffer
	if err := WriteViewCertUnavailable(&un); err != nil || !bytes.Equal(un.Bytes(), []byte{0x03, 0x00}) {
		t.Fatalf("unavailable bytes %x %v", un.Bytes(), err)
	}
	for _, b := range [][]byte{un.Bytes(), {0x03}, {0x03, 0x05, 'e', 'r', 'r'}} {
		if _, err := ReadViewCertResponse(bytes.NewReader(b)); !errors.Is(err, ErrViewCertUnavailable) {
			t.Fatalf("unavailable %x read as %v", b, err)
		}
	}

	// Over the cap: refused on the varint before any decompression (the
	// payload is not even valid snappy).
	over := append([]byte{0}, encoder.EncodeVarint(ViewCertResponseCap+1)...)
	over = append(over, 0xde, 0xad)
	if _, err := ReadViewCertResponse(bytes.NewReader(over)); !errors.Is(err, ErrViewReportOversize) {
		t.Fatalf("over-cap varint: %v", err)
	}
	// Decompressed length must equal the varint.
	long := append([]byte{0}, frame(t, 100, make([]byte, 101))...)
	if _, err := ReadViewCertResponse(bytes.NewReader(long)); !errors.Is(err, ErrViewReportOversize) {
		t.Fatalf("payload longer than the varint: %v", err)
	}
	short := append([]byte{0}, frame(t, 100, make([]byte, 99))...)
	if _, err := ReadViewCertResponse(bytes.NewReader(short)); !errors.Is(err, ErrViewReportWire) || errors.Is(err, ErrViewReportOversize) {
		t.Fatalf("payload shorter than the varint (truncated, no penalty): %v", err)
	}
	for _, code := range []byte{1, 2, 4} {
		b := append([]byte{code}, frame(t, 10, make([]byte, 10))...)
		if _, err := ReadViewCertResponse(bytes.NewReader(b)); !errors.Is(err, ErrViewReportNoReply) {
			t.Fatalf("code %d: %v", code, err)
		}
	}
	if _, err := ReadViewCertResponse(bytes.NewReader(nil)); !errors.Is(err, ErrViewReportNoReply) {
		t.Fatalf("closed without a response: %v", err)
	}
}
