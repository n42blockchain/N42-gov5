// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"testing"

	"github.com/golang/snappy"

	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

var encoderForBench = &encoder.SszNetworkEncoder{}

var peekTypeName = map[ConsensusMsgType]string{MsgVote: "vote", MsgNewView: "newview", MsgProposal: "proposal"}

// peekTestMsgs builds one message of each type with certificates over n
// signers (all set) and random 96-byte signatures; incompressible
// signatures keep snappy from turning the prefix into copies only.
func peekTestMsgs(t testing.TB, n int) []*ConsensusMsg {
	sig := func() []byte {
		b := make([]byte, 96)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	bits := make([]bool, n)
	for i := range bits {
		bits[i] = true
	}
	qc := func(v ViewNumber) QuorumCertificate {
		return QuorumCertificate{View: v, BlockHash: floodBlock(v), AggregateSignature: sig(), Signers: bits}
	}
	tc := func(v ViewNumber) TimeoutCertificate {
		return TimeoutCertificate{View: v, AggregateSignature: sig(), Signers: bits, HighQC: qc(v - 1)}
	}
	const v = ViewNumber(1_000_003)
	htc := tc(v - 1)
	pqc := qc(v)
	return []*ConsensusMsg{
		{Type: MsgVote, Payload: &Vote{View: v, BlockHash: floodBlock(v), Voter: ValidatorIndex(n - 1), Signature: sig(), HighTC: &htc}},
		{Type: MsgCommitVote, Payload: &CommitVote{View: v, BlockHash: floodBlock(v), Voter: 3, Signature: sig()}},
		{Type: MsgProposal, Payload: &Proposal{View: v, BlockHash: floodBlock(v), JustifyQC: qc(v - 1), PrepareQC: &pqc, Proposer: 5, Signature: sig(), TxRootHash: floodBlock(7)}},
		{Type: MsgTimeout, Payload: &TimeoutMessage{View: v, HighQC: qc(v - 1), Sender: ValidatorIndex(n / 2), Signature: sig(), HighTC: &htc}},
		{Type: MsgNewView, Payload: &NewViewMsg{View: v, TimeoutCert: tc(v - 1), Leader: 2, Signature: sig()}},
		{Type: MsgPrepareQC, Payload: &PrepareQCMsg{View: v, BlockHash: floodBlock(v), QC: qc(v)}},
		{Type: MsgDecide, Payload: &Decide{View: v, BlockHash: floodBlock(v), CommitQC: qc(v)}},
	}
}

// The peek reads the same type and signer as the full decode, for every
// type, at 7 and 512 members (the largest honest prefix: a NewView with a
// 512-member TC), from at most signerPeekMaxPrefix decoded bytes.
func TestPeekConsensusSignerMatchesDecode(t *testing.T) {
	for _, n := range []int{7, 512} {
		for _, m := range peekTestMsgs(t, n) {
			wire := vtfGossip(t, m)
			typ, signer, ok := peekConsensusSigner(wire, nil)
			if typ != m.Type {
				t.Fatalf("n=%d %v: peek type %v", n, m.Type, typ)
			}
			want, wantOK := consensusMsgSigner(m)
			if ok != wantOK || (ok && signer != want) {
				t.Fatalf("n=%d %v: peek (%d, %v), decode (%d, %v)", n, m.Type, signer, ok, want, wantOK)
			}
		}
	}
}

// Snappy copies in the prefix (a highly compressible message) are followed
// correctly, and a block body far beyond the prefix is never decoded: a
// 60 KiB literal after the signer does not matter.
func TestPeekConsensusSignerCopiesAndLongTail(t *testing.T) {
	m := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: 9, BlockHash: floodBlock(0), Voter: 6,
		Signature: bytes.Repeat([]byte{0x11}, 96), HighTC: nil}}
	raw, err := EncodeConsensusMsg(m)
	if err != nil {
		t.Fatal(err)
	}
	tail := make([]byte, 60<<10)
	if _, err := rand.Read(tail); err != nil {
		t.Fatal(err)
	}
	for _, body := range [][]byte{raw, append(append([]byte(nil), raw...), tail...)} {
		_, signer, ok := peekConsensusSigner(snappy.Encode(nil, body), nil)
		if !ok || signer != 6 {
			t.Fatalf("peek (%d, %v), want (6, true)", signer, ok)
		}
	}
}

// Corrupt, truncated or hostile input never panics and is never labelled
// with a signer it does not carry: a length field that puts the signer
// past signerPeekMaxPrefix fails the peek (relay lane), as does garbage.
func TestPeekConsensusSignerHostile(t *testing.T) {
	for _, m := range peekTestMsgs(t, 512) {
		wire := vtfGossip(t, m)
		for cut := 0; cut < len(wire); cut++ {
			_, _, _ = peekConsensusSigner(wire[:cut], nil)
		}
		bad := append([]byte(nil), wire...)
		for i := range bad {
			bad[i] ^= 0x5a
			_, _, _ = peekConsensusSigner(bad, nil)
			bad[i] ^= 0x5a
		}
	}
	// Vote whose block-hash length field claims 4000 bytes.
	raw := []byte{byte(MsgVote), 0, 0, 0, 0}
	raw = append(raw, make([]byte, 8)...)
	raw = append(raw, 0xa0, 0x0f, 0, 0) // 4000
	raw = append(raw, make([]byte, 4004)...)
	if _, _, ok := peekConsensusSigner(snappy.Encode(nil, raw), nil); ok {
		t.Fatal("signer beyond the peek prefix accepted")
	}
	for _, junk := range [][]byte{nil, {0}, {0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, []byte("not snappy at all")} {
		if _, _, ok := peekConsensusSigner(junk, nil); ok {
			t.Fatalf("junk %x peeked a signer", junk)
		}
	}
}

// Fifth review N1: three named hostile snappy blocks.
func TestPeekConsensusSignerHostileBlocks(t *testing.T) {
	vote := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: 9, BlockHash: floodBlock(0), Voter: 6,
		Signature: bytes.Repeat([]byte{0x11}, 96)}}
	raw, err := EncodeConsensusMsg(vote)
	if err != nil {
		t.Fatal(err)
	}
	// literal emits raw (up to 60 bytes per element) as snappy literals.
	literal := func(b []byte) []byte {
		var out []byte
		for len(b) > 0 {
			n := len(b)
			if n > 60 {
				n = 60
			}
			out = append(out, byte(n-1)<<2)
			out = append(out, b[:n]...)
			b = b[n:]
		}
		return out
	}
	uvarint := func(x uint64) []byte { return binary.AppendUvarint(nil, x) }
	cases := []struct {
		name  string
		block []byte
	}{
		// Two literal bytes, then a copy (1-byte offset form) of 4 bytes
		// at offset 10: past the produced output.
		{"copy offset past output", append(append(uvarint(uint64(len(raw))), literal(raw[:2])...), 0x01, 10)},
		// Copy offset 0 (never valid).
		{"copy offset zero", append(append(uvarint(uint64(len(raw))), literal(raw[:2])...), 0x01, 0)},
		// Declared decoded length above 2^32.
		{"varint above 2^32", append(uvarint(1<<33), literal(raw)...)},
		// A varint that overflows 64 bits.
		{"varint overflow", append(bytes.Repeat([]byte{0xff}, 11), literal(raw)...)},
		// Declared total smaller than the prefix the signer needs: the
		// elements carry the whole message, but the block claims 20 bytes.
		{"total below prefix", append(uvarint(20), literal(raw)...)},
		{"total below envelope", append(uvarint(4), literal(raw)...)},
	}
	for _, c := range cases {
		if _, _, ok := peekConsensusSigner(c.block, nil); ok {
			t.Fatalf("%s: peek read a signer", c.name)
		}
	}
	// Control: the same literal encoding with the true length peeks fine.
	if _, signer, ok := peekConsensusSigner(append(uvarint(uint64(len(raw))), literal(raw)...), nil); !ok || signer != 6 {
		t.Fatalf("control: peek (%d, %v), want (6, true)", signer, ok)
	}
}

// FuzzPeekConsensusSigner: whenever the full decode (snappy, then
// DecodeConsensusMsg) succeeds, the peek either fails or names the same
// type and signer as consensusMsgSigner. The peek must never panic. Seeds:
// one message of each type (go test runs the seeds only).
func FuzzPeekConsensusSigner(f *testing.F) {
	for _, m := range peekTestMsgs(f, 7) {
		raw, err := EncodeConsensusMsg(m)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(snappy.Encode(nil, raw))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		typ, signer, ok := peekConsensusSigner(data, nil)
		dec, err := snappy.Decode(nil, data)
		if err != nil {
			return
		}
		msg, err := DecodeConsensusMsg(dec)
		if err != nil || !ok {
			return
		}
		want, wantOK := consensusMsgSigner(msg)
		if typ != msg.Type || !wantOK || signer != want {
			t.Fatalf("peek (%v, %d), decode (%v, %d, %v)", typ, signer, msg.Type, want, wantOK)
		}
	})
}

// BenchmarkSignerPeek compares the peek with the full decode it replaces
// (snappy + SSZ, decodeConsensusWire), per message, at 512 members.
func BenchmarkSignerPeek(b *testing.B) {
	msgs := peekTestMsgs(b, 512)
	svc := &Service{}
	for _, m := range msgs {
		if m.Type != MsgVote && m.Type != MsgNewView && m.Type != MsgProposal {
			continue
		}
		wire := vtfGossipTB(b, m)
		buf := make([]byte, 0, signerPeekMaxPrefix)
		b.Run("peek/"+peekTypeName[m.Type], func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				peekConsensusSigner(wire, buf)
			}
		})
		b.Run("full/"+peekTypeName[m.Type], func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, _, err := svc.decodeConsensusWire(encoderForBench, wire); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
