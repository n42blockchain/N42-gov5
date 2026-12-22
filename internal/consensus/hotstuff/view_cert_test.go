// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

func TestViewCertRequestCodec(t *testing.T) {
	b := EncodeViewCertRequest(0x0102030405060708)
	if !bytes.Equal(b, []byte{8, 7, 6, 5, 4, 3, 2, 1}) {
		t.Fatalf("request bytes %x", b)
	}
	v, err := DecodeViewCertRequest(b)
	if err != nil || v != 0x0102030405060708 {
		t.Fatalf("decode %d %v", v, err)
	}
	for _, n := range []int{0, 7, 9, 32} {
		if _, err := DecodeViewCertRequest(make([]byte, n)); !errors.Is(err, ErrViewCertRequest) {
			t.Fatalf("%d-byte request accepted: %v", n, err)
		}
	}
}

func TestViewCertBodyRoundTrip(t *testing.T) {
	setup := newTestSetup(t, 4)
	id := p1TestIdentity
	vote := p1VoteQC(t, setup, id, 40, types.Hash{0x40})
	commit := p1CommitQC(t, setup, id, 41, types.Hash{0x41})
	tc := p1TC(t, setup, 42, vote)
	voteB, _ := EncodeQC(&vote)
	commitB, _ := EncodeQC(&commit)
	tcB, err := encodeTC(&tc)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []ViewCert{
		{Kind: ViewReportKindQCVote, Cert: voteB},
		{Kind: ViewReportKindQCCommit, Changes: types.Hash{0xCC}, Cert: commitB},
		{Kind: ViewReportKindTC, Changes: types.Hash{0xDD}, Cert: tcB},
	} {
		body := c.Encode()
		if len(body) != ViewCertFixed+len(c.Cert) || body[0] != c.Kind ||
			binary.LittleEndian.Uint32(body[33:37]) != uint32(len(c.Cert)) {
			t.Fatalf("kind %d: layout %x", c.Kind, body[:37])
		}
		got, err := DecodeViewCert(body)
		if err != nil {
			t.Fatalf("kind %d: %v", c.Kind, err)
		}
		if got.Kind != c.Kind || got.Changes != c.Changes || !bytes.Equal(got.Cert, c.Cert) || !bytes.Equal(got.Encode(), body) {
			t.Fatalf("kind %d: round trip differs", c.Kind)
		}
		qc, tcOut, err := got.Certificate()
		if err != nil {
			t.Fatalf("kind %d certificate: %v", c.Kind, err)
		}
		switch c.Kind {
		case ViewReportKindTC:
			if tcOut == nil || tcOut.View != 42 || tcOut.HighQC.View != 40 {
				t.Fatalf("TC decoded as %+v", tcOut)
			}
		default:
			if qc == nil || (qc.View != 40 && qc.View != 41) {
				t.Fatalf("QC decoded as %+v", qc)
			}
		}
	}
}

func TestViewCertBodyRefusals(t *testing.T) {
	setup := newTestSetup(t, 4)
	vote := p1VoteQC(t, setup, p1TestIdentity, 40, types.Hash{0x40})
	voteB, _ := EncodeQC(&vote)
	good := (&ViewCert{Kind: ViewReportKindQCVote, Cert: voteB}).Encode()

	bad := func(name string, b []byte, want error) {
		t.Helper()
		if _, err := DecodeViewCert(b); !errors.Is(err, ErrViewCertDecode) || !errors.Is(err, want) {
			t.Fatalf("%s: %v, want %v", name, err, want)
		}
	}
	for _, k := range []byte{0, ViewReportKindJC, 5, 0xff} {
		b := append([]byte(nil), good...)
		b[0] = k
		bad("kind", b, ErrViewReportUnknownKind)
	}
	bad("over cap", make([]byte, ViewCertBodyCap+1), ErrViewReportOverCap)
	bad("truncated fixed", good[:ViewCertFixed-1], ErrViewReportBodyLength)
	bad("truncated cert", good[:len(good)-1], ErrViewReportBodyLength)
	bad("trailing", append(append([]byte(nil), good...), 0), ErrViewReportBodyLength)

	// Declared length above the cert cap, refused before any copy.
	big := append([]byte(nil), good[:ViewCertFixed]...)
	binary.LittleEndian.PutUint32(big[33:37], ViewCertCertCap+1)
	bad("cert_len over cap", big, ErrViewReportOverCap)
	// Declared length that disagrees with the bytes present.
	short := append([]byte(nil), good...)
	binary.LittleEndian.PutUint32(short[33:37], uint32(len(voteB)-1))
	bad("declared shorter", short, ErrViewReportBodyLength)
	long := append([]byte(nil), good...)
	binary.LittleEndian.PutUint32(long[33:37], uint32(len(voteB)+1))
	bad("declared longer", long, ErrViewReportBodyLength)

	// The largest body decodes.
	max := (&ViewCert{Kind: ViewReportKindTC, Cert: make([]byte, ViewCertCertCap)}).Encode()
	if len(max) != ViewCertBodyCap {
		t.Fatalf("max body %d", len(max))
	}
	if _, err := DecodeViewCert(max); err != nil {
		t.Fatalf("max body refused: %v", err)
	}

	// Certificate-level refusals.
	nz := &ViewCert{Kind: ViewReportKindQCVote, Changes: types.Hash{1}, Cert: voteB}
	if _, _, err := nz.Certificate(); !errors.Is(err, ErrViewCertDecode) || !errors.Is(err, ErrViewReportChangesHash) {
		t.Fatalf("kind 1 with changes_hash: %v", err)
	}
	junk := &ViewCert{Kind: ViewReportKindTC, Cert: voteB}
	if _, _, err := junk.Certificate(); !errors.Is(err, ErrViewCertDecode) || !errors.Is(err, ErrViewReportCertEncoding) {
		t.Fatalf("QC bytes as a TC: %v", err)
	}
	trail := &ViewCert{Kind: ViewReportKindQCVote, Cert: append(append([]byte(nil), voteB...), 0)}
	if _, _, err := trail.Certificate(); !errors.Is(err, ErrViewReportCertEncoding) {
		t.Fatalf("non-canonical QC: %v", err)
	}
}
