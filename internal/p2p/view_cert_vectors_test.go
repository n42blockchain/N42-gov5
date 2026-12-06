// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The wire cases of the shared view_cert vectors (the file lives in the
// hotstuff testdata, pinned there and here by sha256): a request wire is one
// uncompressed snappy chunk and must match gov5's writer byte for byte; a
// response wire is the generator's framing (informative), read by gov5's
// reader back to the body; over-cap declarations are refused on the varint.

package p2p

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"testing"
)

const viewCertVectorsSHA256 = "2a01403014be9d591fb9306c2b21e2fd0c457918f3c109090044d0a3ab2a8e10"

type viewCertWireCase struct {
	Body   string  `json:"body"`
	Wire   string  `json:"wire"`
	View   *uint64 `json:"view"`
	Result struct {
		Accept      *bool `json:"accept"`
		Unavailable bool  `json:"unavailable"`
		Check       string
	} `json:"result"`
}

func viewCertHex(t *testing.T, s string) []byte {
	t.Helper()
	if len(s) < 2 || s[:2] != "0x" {
		t.Fatalf("not 0x-hex: %q", s)
	}
	b, err := hex.DecodeString(s[2:])
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestViewCertVectorsWire(t *testing.T) {
	raw, err := os.ReadFile("../consensus/hotstuff/testdata/view_cert_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != viewCertVectorsSHA256 {
		t.Fatalf("vector file sha256 %x, want %s", sum, viewCertVectorsSHA256)
	}
	var f struct {
		Requests  map[string]viewCertWireCase `json:"requests"`
		Responses map[string]viewCertWireCase `json:"responses"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	names := func(m map[string]viewCertWireCase) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	checked := 0
	for _, name := range names(f.Requests) {
		c := f.Requests[name]
		if c.Wire == "" {
			continue
		}
		checked++
		wire := viewCertHex(t, c.Wire)
		view, err := ReadViewCertRequest(bytes.NewReader(wire))
		if c.Result.Accept != nil && *c.Result.Accept {
			if err != nil || c.View == nil || view != *c.View {
				t.Errorf("request %s: read %d %v", name, view, err)
				continue
			}
			var buf bytes.Buffer
			if err := WriteViewCertRequest(&buf, view); err != nil || !bytes.Equal(buf.Bytes(), wire) {
				t.Errorf("request %s: wrote %x, want %x", name, buf.Bytes(), wire)
			}
			continue
		}
		if !errors.Is(err, ErrViewReportOversize) {
			t.Errorf("request %s: %v, want an over-cap refusal on the varint", name, err)
		}
	}
	for _, name := range names(f.Responses) {
		c := f.Responses[name]
		if c.Wire == "" {
			continue
		}
		checked++
		wire := viewCertHex(t, c.Wire)
		got, err := ReadViewCertResponse(bytes.NewReader(wire))
		switch {
		case c.Result.Unavailable:
			if !errors.Is(err, ErrViewCertUnavailable) {
				t.Errorf("response %s: %v, want RESOURCE_UNAVAILABLE", name, err)
			}
			var buf bytes.Buffer
			if err := WriteViewCertUnavailable(&buf); err != nil || !bytes.Equal(buf.Bytes(), wire) {
				t.Errorf("response %s: wrote %x, want %x", name, buf.Bytes(), wire)
			}
		case c.Body == "":
			if !errors.Is(err, ErrViewReportOversize) {
				t.Errorf("response %s: %v, want an over-cap refusal on the varint", name, err)
			}
		default:
			body := viewCertHex(t, c.Body)
			if err != nil || !bytes.Equal(got, body) {
				t.Errorf("response %s: read %x %v, want the body", name, got, err)
				continue
			}
			// gov5's own framing reads back to the same body.
			var buf bytes.Buffer
			if err := WriteViewCertResponse(&buf, body); err != nil {
				t.Fatal(err)
			}
			if back, err := ReadViewCertResponse(&buf); err != nil || !bytes.Equal(back, body) {
				t.Errorf("response %s: own framing round trip %v", name, err)
			}
		}
	}
	if checked != 15 {
		t.Fatalf("checked %d wire cases, want 15", checked)
	}
}
