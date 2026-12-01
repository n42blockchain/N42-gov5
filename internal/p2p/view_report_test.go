// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package p2p

import (
	"bytes"
	"errors"
	"testing"

	"github.com/golang/snappy"

	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

func TestViewReportTopic(t *testing.T) {
	if RPCViewReportTopicV1+"/"+encoder.ProtocolSuffixSSZSnappy != "/rpc/view_report/1/ssz_snappy" {
		t.Fatalf("protocol id %q", RPCViewReportTopicV1)
	}
	prefix, msg, version, err := TopicDeconstructor(RPCViewReportTopicV1)
	if err != nil || prefix != protocolPrefix || msg != ViewReportMessageName || version != SchemaVersionV1 {
		t.Fatalf("deconstruct: %q %q %q %v", prefix, msg, version, err)
	}
	if err := VerifyTopicMapping(RPCViewReportTopicV1, new(ViewReportRequest)); err != nil {
		t.Fatal(err)
	}
}

func TestViewReportRequestRoundTrip(t *testing.T) {
	var nonce [32]byte
	for i := range nonce {
		nonce[i] = byte(i)
	}
	var buf bytes.Buffer
	if err := WriteViewReportRequest(&buf, nonce); err != nil {
		t.Fatal(err)
	}
	if buf.Bytes()[0] != 32 {
		t.Fatalf("varint %d, want 32", buf.Bytes()[0])
	}
	got, err := ReadViewReportRequest(&buf)
	if err != nil || got != nonce {
		t.Fatalf("round trip: %x %v", got, err)
	}
}

// frame builds varint(declared) ‖ snappy-framed(payload).
func frame(t *testing.T, declared uint64, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.Write(encoder.EncodeVarint(declared))
	w := snappy.NewBufferedWriter(&buf)
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestViewReportRequestRefusals(t *testing.T) {
	cases := map[string][]byte{
		"short varint":        frame(t, 31, make([]byte, 31)),
		"long varint":         frame(t, 33, make([]byte, 33)),
		"payload longer":      frame(t, 32, make([]byte, 33)),
		"payload shorter":     frame(t, 32, make([]byte, 31)),
		"huge varint":         append(encoder.EncodeVarint(1<<40), 0xff),
		"unterminated varint": bytes.Repeat([]byte{0x80}, 11),
	}
	for name, b := range cases {
		if _, err := ReadViewReportRequest(bytes.NewReader(b)); !errors.Is(err, ErrViewReportWire) {
			t.Errorf("%s: expected a wire refusal, got %v", name, err)
		}
	}
}

func TestViewReportResponseRoundTripAndCaps(t *testing.T) {
	body := bytes.Repeat([]byte{7}, ViewReportResponseCap)
	var buf bytes.Buffer
	if err := WriteViewReportResponse(&buf, body); err != nil {
		t.Fatal(err)
	}
	if buf.Bytes()[0] != 0 {
		t.Fatalf("response code %d", buf.Bytes()[0])
	}
	got, err := ReadViewReportResponse(&buf)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("round trip: %d bytes, %v", len(got), err)
	}
	if err := WriteViewReportResponse(&bytes.Buffer{}, make([]byte, ViewReportResponseCap+1)); !errors.Is(err, ErrViewReportWire) {
		t.Fatalf("writer accepted a body over the cap: %v", err)
	}

	// Over the cap: refused on the varint, before any decompression (the
	// payload here is not even valid snappy).
	over := append([]byte{0}, encoder.EncodeVarint(ViewReportResponseCap+1)...)
	over = append(over, 0xde, 0xad)
	if _, err := ReadViewReportResponse(bytes.NewReader(over)); !errors.Is(err, ErrViewReportWire) || !errors.Is(err, ErrViewReportOversize) {
		t.Fatalf("over-cap varint: %v", err)
	}
	// Decompressed length must equal the varint.
	long := append([]byte{0}, frame(t, 100, make([]byte, 101))...)
	if _, err := ReadViewReportResponse(bytes.NewReader(long)); !errors.Is(err, ErrViewReportOversize) {
		t.Fatalf("payload longer than the varint: %v", err)
	}
	short := append([]byte{0}, frame(t, 100, make([]byte, 99))...)
	if _, err := ReadViewReportResponse(bytes.NewReader(short)); !errors.Is(err, ErrViewReportWire) || errors.Is(err, ErrViewReportOversize) {
		t.Fatalf("payload shorter than the varint (a truncated stream, no penalty): %v", err)
	}
	// Any other response code is a no-reply.
	for _, code := range []byte{1, 2, 3} {
		b := append([]byte{code}, frame(t, 10, make([]byte, 10))...)
		if _, err := ReadViewReportResponse(bytes.NewReader(b)); !errors.Is(err, ErrViewReportNoReply) {
			t.Fatalf("code %d: %v", code, err)
		}
	}
	if _, err := ReadViewReportResponse(bytes.NewReader(nil)); !errors.Is(err, ErrViewReportNoReply) {
		t.Fatalf("closed without a response chunk: %v", err)
	}
}
