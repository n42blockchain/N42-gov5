// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"encoding/binary"
	"errors"
)

// Signer peek for the consensus gossip guard's own-signed lane (coordinator
// ruling F1 on the fourth review). The guard must know whether a copy is
// signed by the validator mapped to its sending peer BEFORE any budget is
// charged, at any relayed rate, so it cannot afford a full snappy and SSZ
// decode per copy. The wire format allows a cheap peek instead:
//
//   - gossip data is one snappy block (varint length, then literal and copy
//     elements). Copies only reference output already produced, so a prefix
//     of the decoded bytes can be produced without decoding the rest;
//   - the decoded bytes are the envelope type(1) || len(4) || payload, and
//     every signed payload starts with view(8), then at most one
//     length-prefixed field (block hash, justify QC, high QC or timeout
//     certificate), then the signer index (uint32, little endian):
//     Vote / CommitVote: view, block_hash, voter;
//     Proposal: view, block_hash, justify_qc, proposer;
//     TimeoutMessage: view, high_qc, sender;
//     NewView: view, timeout_cert, leader.
//     PrepareQC and Decide carry no signer.
//
// So type and signer sit in the first few hundred decoded bytes (a NewView
// with a 512-member TC: about 420). The peek decodes at most
// signerPeekMaxPrefix bytes, whatever the message size, and validates
// nothing else: a copy it labels own still goes through the full decode and
// every check in the topic validator.

// signerPeekMaxPrefix bounds the decoded prefix a peek may produce. An
// honest signer field ends well inside it; a copy whose length fields put
// the signer beyond it is not own-lane traffic.
const signerPeekMaxPrefix = 1024

var errPeek = errors.New("hotstuff: signer peek failed")

// snappyPrefix decodes the snappy block src only until out holds at least
// need bytes (or the block ends), into out (reused). It follows the snappy
// block format: a varint decoded length, then elements tagged literal (0),
// copy with 1-, 2- or 4-byte offset (1, 2, 3).
type snappyPrefix struct {
	src   []byte
	s     int // next element in src
	total int // decoded length announced by the block
	out   []byte
}

func newSnappyPrefix(src []byte, buf []byte) (snappyPrefix, error) {
	total, n := binary.Uvarint(src)
	if n <= 0 || total > 0xffffffff {
		return snappyPrefix{}, errPeek
	}
	return snappyPrefix{src: src, s: n, total: int(total), out: buf[:0]}, nil
}

// fill decodes elements until len(out) >= need. It fails when need is
// beyond the announced length or signerPeekMaxPrefix, or on a corrupt
// element.
func (p *snappyPrefix) fill(need int) error {
	if need > p.total || need > signerPeekMaxPrefix {
		return errPeek
	}
	src := p.src
	for len(p.out) < need {
		if p.s >= len(src) {
			return errPeek
		}
		tag := src[p.s]
		switch tag & 3 {
		case 0: // literal
			x := uint32(tag >> 2)
			p.s++
			switch {
			case x < 60:
			case x == 60:
				if p.s+1 > len(src) {
					return errPeek
				}
				x = uint32(src[p.s])
				p.s++
			case x == 61:
				if p.s+2 > len(src) {
					return errPeek
				}
				x = uint32(src[p.s]) | uint32(src[p.s+1])<<8
				p.s += 2
			case x == 62:
				if p.s+3 > len(src) {
					return errPeek
				}
				x = uint32(src[p.s]) | uint32(src[p.s+1])<<8 | uint32(src[p.s+2])<<16
				p.s += 3
			default:
				if p.s+4 > len(src) {
					return errPeek
				}
				x = binary.LittleEndian.Uint32(src[p.s:])
				p.s += 4
			}
			length := int(x) + 1
			if length <= 0 || length > len(src)-p.s {
				return errPeek
			}
			// Only what is needed; a literal may be long (a block body).
			take := length
			if room := signerPeekMaxPrefix - len(p.out); take > room {
				take = room
			}
			p.out = append(p.out, src[p.s:p.s+take]...)
			if take < length {
				// The prefix is full; the rest of this literal is never
				// needed (fill never asks past signerPeekMaxPrefix).
				p.s = len(src)
				return nil
			}
			p.s += length
		default: // copy
			var length, offset int
			switch tag & 3 {
			case 1:
				if p.s+2 > len(src) {
					return errPeek
				}
				length = 4 + int(tag>>2)&7
				offset = int(uint32(tag&0xe0)<<3 | uint32(src[p.s+1]))
				p.s += 2
			case 2:
				if p.s+3 > len(src) {
					return errPeek
				}
				length = 1 + int(tag>>2)
				offset = int(uint32(src[p.s+1]) | uint32(src[p.s+2])<<8)
				p.s += 3
			case 3:
				if p.s+5 > len(src) {
					return errPeek
				}
				length = 1 + int(tag>>2)
				offset = int(binary.LittleEndian.Uint32(src[p.s+1:]))
				p.s += 5
			}
			if offset <= 0 || offset > len(p.out) {
				return errPeek
			}
			for i := 0; i < length && len(p.out) < signerPeekMaxPrefix; i++ {
				p.out = append(p.out, p.out[len(p.out)-offset])
			}
		}
	}
	return nil
}

// u32 reads a little-endian uint32 at off of the decoded prefix.
func (p *snappyPrefix) u32(off int) (uint32, error) {
	if err := p.fill(off + 4); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(p.out[off:]), nil
}

// peekConsensusSigner returns the message type and the signer index a
// consensus gossip message names, from a decoded prefix of its snappy
// block; ok is false for a message with no signer (PrepareQC, Decide) or
// one the peek cannot read. buf is scratch space of signerPeekMaxPrefix
// bytes (nil allocates).
func peekConsensusSigner(data, buf []byte) (typ ConsensusMsgType, signer ValidatorIndex, ok bool) {
	if cap(buf) < signerPeekMaxPrefix {
		buf = make([]byte, 0, signerPeekMaxPrefix)
	}
	p, err := newSnappyPrefix(data, buf)
	if err != nil {
		return 0, 0, false
	}
	// Envelope: type(1) || payload length(4) || payload.
	if p.fill(5) != nil {
		return 0, 0, false
	}
	typ = ConsensusMsgType(p.out[0])
	const payload = 5
	// view(8), then one length-prefixed field, then the signer.
	switch typ {
	case MsgVote, MsgCommitVote, MsgProposal, MsgTimeout, MsgNewView:
	default:
		return typ, 0, false
	}
	n, err := p.u32(payload + 8)
	if err != nil {
		return typ, 0, false
	}
	at := payload + 8 + 4 + int(n)
	if typ == MsgProposal {
		// view, block_hash, justify_qc, proposer: one more field.
		m, err := p.u32(at)
		if err != nil {
			return typ, 0, false
		}
		at += 4 + int(m)
	}
	if at < 0 || at > signerPeekMaxPrefix {
		return typ, 0, false
	}
	s, err := p.u32(at)
	if err != nil {
		return typ, 0, false
	}
	return typ, ValidatorIndex(s), true
}
