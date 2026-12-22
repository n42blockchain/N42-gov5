// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// v1.4 canonical-encoding MUST: every QC and TC decode, standalone or
// embedded in a consensus message, refuses trailing bytes, set padding bits
// and every other non-canonical bitmap, and whatever it accepts re-encodes
// to exactly its input.

package hotstuff

import (
	"bytes"
	"errors"
	"math/rand"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/proto/sync_pb"
)

type sszMarshaler interface{ MarshalSSZ() ([]byte, error) }

func strictTestQC(n int, signers ...int) QuorumCertificate {
	s := make([]bool, n)
	for _, i := range signers {
		s[i] = true
	}
	return QuorumCertificate{
		View:               40,
		BlockHash:          types.Hash{0xaa, 0xbb},
		AggregateSignature: bytes.Repeat([]byte{0x5a}, 96),
		Signers:            s,
	}
}

func strictQCBytes(t *testing.T, qc QuorumCertificate) []byte {
	t.Helper()
	b, err := encodeQC(&qc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// strictQCWire builds QC bytes with a caller-chosen bitmap and block hash.
func strictQCWire(t *testing.T, hash, bitmap []byte) []byte {
	t.Helper()
	b, err := (&sync_pb.HotStuffQC{View: 40, BlockHash: hash, AggregateSignature: bytes.Repeat([]byte{0x5a}, 96), SignersBitmap: bitmap}).MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestStrictDecodeQCRefusesNonCanonical(t *testing.T) {
	good := strictQCBytes(t, strictTestQC(4, 0, 1, 2))
	if _, err := DecodeQC(good); err != nil {
		t.Fatalf("canonical QC refused: %v", err)
	}
	hash := make([]byte, 32)
	cases := map[string]struct {
		data []byte
		want error
	}{
		"trailing byte":           {append(append([]byte(nil), good...), 0), sync_pb.ErrTrailingBytes},
		"padding bit 7 (count 4)": {strictQCWire(t, hash, []byte{4, 0, 0x87}), ErrNonCanonicalCert},
		"padding bit 4 (count 4)": {strictQCWire(t, hash, []byte{4, 0, 0x17}), ErrNonCanonicalCert},
		"zero-count bitmap [0,0]": {strictQCWire(t, hash, []byte{0, 0}), ErrNonCanonicalCert},
		"one-byte bitmap":         {strictQCWire(t, hash, []byte{4}), ErrNonCanonicalCert},
		"extra bitmap byte":       {strictQCWire(t, hash, []byte{4, 0, 0x07, 0}), ErrNonCanonicalCert},
		"short bitmap":            {strictQCWire(t, hash, []byte{9, 0, 0xff}), ErrNonCanonicalCert},
		"count above max":         {strictQCWire(t, hash, append([]byte{0x01, 0x10}, make([]byte, 513)...)), ErrNonCanonicalCert},
		"31-byte block hash":      {strictQCWire(t, hash[:31], []byte{4, 0, 0x07}), ErrNonCanonicalCert},
		"33-byte block hash":      {strictQCWire(t, append(hash, 0), []byte{4, 0, 0x07}), ErrNonCanonicalCert},
	}
	for name, c := range cases {
		if _, err := DecodeQC(c.data); !errors.Is(err, c.want) {
			t.Errorf("%s: DecodeQC = %v, want %v", name, err, c.want)
		}
	}
	// Every padding bit of every partial last byte is refused.
	for n := 1; n <= 20; n++ {
		if n%8 == 0 {
			continue
		}
		base := strictQCBytes(t, strictTestQC(n, 0))
		for bit := n % 8; bit < 8; bit++ {
			bad := append([]byte(nil), base...)
			bad[len(bad)-1] |= 1 << uint(bit)
			if _, err := DecodeQC(bad); !errors.Is(err, ErrNonCanonicalCert) {
				t.Errorf("n=%d padding bit %d: DecodeQC = %v", n, bit, err)
			}
		}
	}
}

func TestStrictDecodeTCRefusesNonCanonical(t *testing.T) {
	tc := TimeoutCertificate{View: 41, AggregateSignature: bytes.Repeat([]byte{0x33}, 96), Signers: []bool{true, true, false, true}, HighQC: strictTestQC(4, 0, 1, 2)}
	good, err := encodeTC(&tc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeTC(good); err != nil {
		t.Fatalf("canonical TC refused: %v", err)
	}
	highQC := strictQCBytes(t, tc.HighQC)
	tcWire := func(bitmap, high []byte) []byte {
		b, err := (&sync_pb.HotStuffTC{View: 41, AggregateSignature: tc.AggregateSignature, SignersBitmap: bitmap, HighQC: high}).MarshalSSZ()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	cases := map[string]struct {
		data []byte
		want error
	}{
		"trailing byte":                 {append(append([]byte(nil), good...), 0), sync_pb.ErrTrailingBytes},
		"TC padding bit":                {tcWire([]byte{4, 0, 0x8b}, highQC), ErrNonCanonicalCert},
		"TC [0,0] bitmap":               {tcWire([]byte{0, 0}, highQC), ErrNonCanonicalCert},
		"HighQC padding bit":            {tcWire([]byte{4, 0, 0x0b}, strictQCWire(t, make([]byte, 32), []byte{4, 0, 0x47})), ErrNonCanonicalCert},
		"HighQC trailing byte":          {tcWire([]byte{4, 0, 0x0b}, append(append([]byte(nil), highQC...), 0)), sync_pb.ErrTrailingBytes},
		"HighQC [0,0] genesis bitmap":   {tcWire([]byte{4, 0, 0x0b}, strictQCWire(t, make([]byte, 32), []byte{0, 0})), ErrNonCanonicalCert},
		"HighQC count above max":        {tcWire([]byte{4, 0, 0x0b}, strictQCWire(t, make([]byte, 32), append([]byte{0x01, 0x10}, make([]byte, 513)...))), ErrNonCanonicalCert},
		"HighQC 31-byte block hash":     {tcWire([]byte{4, 0, 0x0b}, strictQCWire(t, make([]byte, 31), []byte{4, 0, 0x07})), ErrNonCanonicalCert},
		"TC bitmap extra trailing byte": {tcWire([]byte{4, 0, 0x0b, 0}, highQC), ErrNonCanonicalCert},
	}
	for name, c := range cases {
		if _, err := decodeTC(c.data); !errors.Is(err, c.want) {
			t.Errorf("%s: decodeTC = %v, want %v", name, err, c.want)
		}
	}
}

// TestStrictDecodeEmbeddedCertificates: a non-canonical QC or TC refuses the
// enclosing consensus message, in every position a certificate is carried.
func TestStrictDecodeEmbeddedCertificates(t *testing.T) {
	goodQC := strictQCBytes(t, strictTestQC(4, 0, 1, 2))
	padQC := append([]byte(nil), goodQC...)
	padQC[len(padQC)-1] |= 0x80
	trailQC := append(append([]byte(nil), goodQC...), 0xee)
	tc := TimeoutCertificate{View: 41, AggregateSignature: bytes.Repeat([]byte{0x33}, 96), Signers: []bool{true, true, false, true}, HighQC: strictTestQC(4, 0, 1, 2)}
	goodTC, err := encodeTC(&tc)
	if err != nil {
		t.Fatal(err)
	}
	padTC := append([]byte(nil), goodTC...)
	padTC[len(padTC)-1] |= 0x80 // last byte of the HighQC bitmap
	trailTC := append(append([]byte(nil), goodTC...), 0xee)
	hash := make([]byte, 32)
	sig := make([]byte, 96)

	type builder func(qc, tc []byte) (ConsensusMsgType, sszMarshaler)
	builders := map[string]builder{
		"proposal justify": func(qc, _ []byte) (ConsensusMsgType, sszMarshaler) {
			return MsgProposal, &sync_pb.HotStuffProposal{View: 41, BlockHash: hash, JustifyQC: qc, Signature: sig, TxRootHash: hash}
		},
		"proposal prepare_qc": func(qc, _ []byte) (ConsensusMsgType, sszMarshaler) {
			return MsgProposal, &sync_pb.HotStuffProposal{View: 41, BlockHash: hash, JustifyQC: goodQC, Signature: sig, PrepareQC: qc, TxRootHash: hash}
		},
		"vote high_tc": func(_, tc []byte) (ConsensusMsgType, sszMarshaler) {
			return MsgVote, &sync_pb.HotStuffVote{View: 41, BlockHash: hash, Signature: sig, HighTC: tc}
		},
		"commit_vote high_tc": func(_, tc []byte) (ConsensusMsgType, sszMarshaler) {
			return MsgCommitVote, &sync_pb.HotStuffCommitVote{View: 41, BlockHash: hash, Signature: sig, HighTC: tc}
		},
		"prepare_qc msg": func(qc, _ []byte) (ConsensusMsgType, sszMarshaler) {
			return MsgPrepareQC, &sync_pb.HotStuffPrepareQCMsg{View: 40, BlockHash: hash, QC: qc}
		},
		"timeout high_qc": func(qc, _ []byte) (ConsensusMsgType, sszMarshaler) {
			return MsgTimeout, &sync_pb.HotStuffTimeoutMsg{View: 41, HighQC: qc, Signature: sig}
		},
		"timeout high_tc": func(_, tc []byte) (ConsensusMsgType, sszMarshaler) {
			return MsgTimeout, &sync_pb.HotStuffTimeoutMsg{View: 41, HighQC: goodQC, Signature: sig, HighTC: tc}
		},
		"new_view tc": func(_, tc []byte) (ConsensusMsgType, sszMarshaler) {
			return MsgNewView, &sync_pb.HotStuffNewViewMsg{View: 42, TimeoutCert: tc, Signature: sig}
		},
		"decide commit_qc": func(qc, _ []byte) (ConsensusMsgType, sszMarshaler) {
			return MsgDecide, &sync_pb.HotStuffDecide{View: 40, BlockHash: hash, CommitQC: qc}
		},
	}
	wire := func(typ ConsensusMsgType, m sszMarshaler) []byte {
		payload, err := m.MarshalSSZ()
		if err != nil {
			t.Fatal(err)
		}
		b, err := (&sync_pb.HotStuffConsensusMsg{Type: uint8(typ), Payload: payload}).MarshalSSZ()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for name, build := range builders {
		if _, err := DecodeConsensusMsg(wire(build(goodQC, goodTC))); err != nil {
			t.Errorf("%s: canonical message refused: %v", name, err)
		}
		if _, err := DecodeConsensusMsg(wire(build(padQC, padTC))); !errors.Is(err, ErrNonCanonicalCert) {
			t.Errorf("%s with a padding bit: DecodeConsensusMsg = %v, want ErrNonCanonicalCert", name, err)
		}
		if _, err := DecodeConsensusMsg(wire(build(trailQC, trailTC))); !errors.Is(err, sync_pb.ErrTrailingBytes) {
			t.Errorf("%s with a trailing byte: DecodeConsensusMsg = %v, want ErrTrailingBytes", name, err)
		}
	}
}

// TestStrictDecodeHeaderExtraQC: a header QC with a junk byte between it and
// the seal no longer decodes (it used to, with the junk ignored).
func TestStrictDecodeHeaderExtraQC(t *testing.T) {
	qc := strictTestQC(4, 0, 1, 2)
	extra, err := buildHeaderExtra(7, &qc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractHeaderQC(extra); err != nil {
		t.Fatalf("canonical header extra refused: %v", err)
	}
	seal := extra[len(extra)-extraSealLen:]
	bad := append(append(append([]byte(nil), extra[:len(extra)-extraSealLen]...), 0xee), seal...)
	if _, err := ExtractHeaderQC(bad); err == nil {
		t.Fatal("header extra with a junk byte after the QC decoded")
	}
}

// TestStrictDecodeAcceptedIsCanonical: the encoders never emit a padding bit
// or trailing byte (every encoding decodes and re-encodes to itself), and any
// mutation of a valid encoding that still decodes re-encodes to exactly the
// mutated bytes (decode accepts canonical bytes only).
func TestStrictDecodeAcceptedIsCanonical(t *testing.T) {
	rng := rand.New(rand.NewSource(14))
	randQC := func() QuorumCertificate {
		n := rng.Intn(40)
		qc := QuorumCertificate{View: rng.Uint64(), AggregateSignature: make([]byte, rng.Intn(100))}
		rng.Read(qc.BlockHash[:])
		rng.Read(qc.AggregateSignature)
		if n > 0 {
			qc.Signers = make([]bool, n)
			for i := range qc.Signers {
				qc.Signers[i] = rng.Intn(2) == 0
			}
		}
		return qc
	}
	accepted := 0
	for i := 0; i < 3000; i++ {
		qc := randQC()
		tc := TimeoutCertificate{View: rng.Uint64(), AggregateSignature: randQC().AggregateSignature, Signers: randQC().Signers, HighQC: qc}
		qcb := strictQCBytes(t, qc)
		tcb, err := encodeTC(&tc)
		if err != nil {
			t.Fatal(err)
		}
		for _, enc := range [][]byte{qcb, tcb} {
			mut := append([]byte(nil), enc...)
			switch rng.Intn(4) {
			case 0: // unchanged
			case 1:
				mut[rng.Intn(len(mut))] ^= byte(1 << uint(rng.Intn(8)))
			case 2:
				mut = append(mut, byte(rng.Intn(256)))
			case 3:
				mut = mut[:rng.Intn(len(mut))]
			}
			isQC := len(enc) == len(qcb) && bytes.Equal(enc, qcb)
			var re []byte
			if isQC {
				d, err := decodeQC(mut)
				if err != nil {
					if bytes.Equal(mut, enc) {
						t.Fatalf("encoder output refused: %v", err)
					}
					continue
				}
				re = strictQCBytes(t, *d)
			} else {
				d, err := decodeTC(mut)
				if err != nil {
					if bytes.Equal(mut, enc) {
						t.Fatalf("encoder output refused: %v", err)
					}
					continue
				}
				if re, err = encodeTC(d); err != nil {
					t.Fatal(err)
				}
			}
			accepted++
			if !bytes.Equal(re, mut) {
				t.Fatalf("decoded bytes are not canonical:\n in  %x\n out %x", mut, re)
			}
		}
	}
	t.Logf("%d accepted encodings re-encoded byte for byte", accepted)
}
