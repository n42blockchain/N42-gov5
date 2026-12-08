// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM42 transport (/rpc/consensus_msg/1/ssz_snappy): one consensus message
// point to point, so a byte-identical re-broadcast reaches a peer whose
// gossip duplicate cache would hold it back. Request: one uncompressed
// H2-v4 envelope, framed as the status request (varint(uncompressed length)
// ‖ snappy-framed stream), the length checked against the caller's cap
// before decompressing. Response: one result byte, no body, then the
// stream closes. One request and one response per stream.

package p2p

import (
	"errors"
	"fmt"
	"io"

	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

const (
	// ConsensusMsgMessageName is the AM42 transport's req/resp message name.
	ConsensusMsgMessageName = "/consensus_msg"
	// RPCConsensusMsgTopicV1 is the protocol id without the encoding suffix.
	RPCConsensusMsgTopicV1 = protocolPrefix + ConsensusMsgMessageName + SchemaVersionV1
)

// ConsensusMsgResult is the one-byte answer.
type ConsensusMsgResult byte

const (
	// ConsensusMsgTaken: taken or ignored (a duplicate, a stale view,
	// another chain, a kind the path does not carry).
	ConsensusMsgTaken ConsensusMsgResult = 0
	// ConsensusMsgInvalid: decode, AM36 validation or the signature failed.
	ConsensusMsgInvalid ConsensusMsgResult = 1
	// ConsensusMsgRateLimited: over the per-peer budget; dropped unread.
	ConsensusMsgRateLimited ConsensusMsgResult = 2
)

// ErrConsensusMsgResult: the answer byte is not 0, 1 or 2.
var ErrConsensusMsgResult = errors.New("consensus_msg: unknown result byte")

// ConsensusMsgRequest is the request body as an SSZ-shaped type: the raw
// envelope bytes.
type ConsensusMsgRequest struct {
	Envelope []byte
}

// MarshalSSZ returns the envelope bytes.
func (r *ConsensusMsgRequest) MarshalSSZ() ([]byte, error) { return r.MarshalSSZTo(nil) }

// MarshalSSZTo appends the envelope bytes to buf.
func (r *ConsensusMsgRequest) MarshalSSZTo(buf []byte) ([]byte, error) {
	return append(buf, r.Envelope...), nil
}

// SizeSSZ is the envelope length.
func (r *ConsensusMsgRequest) SizeSSZ() int { return len(r.Envelope) }

// UnmarshalSSZ takes the bytes as they are.
func (r *ConsensusMsgRequest) UnmarshalSSZ(b []byte) error {
	r.Envelope = append([]byte(nil), b...)
	return nil
}

// WriteConsensusMsgRequest writes varint(len) ‖ snappy-framed(envelope);
// an envelope above maxLen is refused before anything is written.
func WriteConsensusMsgRequest(w io.Writer, envelope []byte, maxLen uint64) error {
	if uint64(len(envelope)) > maxLen {
		return fmt.Errorf("consensus_msg: envelope %d bytes above the cap %d", len(envelope), maxLen)
	}
	_, err := encoder.EncodeWithMaxLengthLimit(w, &ConsensusMsgRequest{Envelope: envelope}, maxLen)
	return err
}

// ReadConsensusMsgRequest reads one request: the varint is at most maxLen
// (checked before decompressing) and the stream decompresses to exactly
// that many bytes, then ends.
func ReadConsensusMsgRequest(r io.Reader, maxLen uint64) ([]byte, error) {
	return readExactChunk(r, maxLen)
}

// WriteConsensusMsgResult writes the one-byte answer.
func WriteConsensusMsgResult(w io.Writer, res ConsensusMsgResult) error {
	_, err := w.Write([]byte{byte(res)})
	return err
}

// ReadConsensusMsgResult reads the one-byte answer.
func ReadConsensusMsgResult(r io.Reader) (ConsensusMsgResult, error) {
	var b [1]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, fmt.Errorf("consensus_msg: result: %w", err)
	}
	if b[0] > byte(ConsensusMsgRateLimited) {
		return 0, fmt.Errorf("%w: %d", ErrConsensusMsgResult, b[0])
	}
	return ConsensusMsgResult(b[0]), nil
}
