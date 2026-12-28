package params

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// pqDigestVector is testdata/profile1/pq/config-digest.json: one config
// without pqTxBlock and the same with it (standard PQ-1, amendments 1 and 2).
// All clients compare with it.
type pqDigestVector struct {
	About  string          `json:"about"`
	Config json.RawMessage `json:"config"`
	Good   []pqDigestCase  `json:"good"`
	Refuse []string        `json:"refused"`
}

type pqDigestCase struct {
	PQTxBlock string `json:"pqTxBlock"` // the JSON literal; empty: no key
	Bytes     string `json:"bytes"`
	Digest    string `json:"digest"`
}

func withPQTxBlock(config []byte, literal string) []byte {
	if literal == "" {
		return config
	}
	end := bytes.LastIndexByte(config, '}')
	return []byte(string(config[:end]) + `,"pqTxBlock":` + literal + "}")
}

func TestPQConfigDigestVector(t *testing.T) {
	const path = "testdata/profile1/pq/config-digest.json"
	var v pqDigestVector
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Good) != 4 || len(v.Refuse) == 0 {
		t.Fatalf("vector has %d good and %d refused cases", len(v.Good), len(v.Refuse))
	}
	var plain []byte
	for i, c := range v.Good {
		cfg := withPQTxBlock(v.Config, c.PQTxBlock)
		if err := ValidateProfile1ConfigJSON(cfg); err != nil {
			t.Fatalf("pqTxBlock %q: %v", c.PQTxBlock, err)
		}
		digest, enc, err := Profile1ConfigDigestJSON(cfg)
		if err != nil {
			t.Fatalf("pqTxBlock %q: %v", c.PQTxBlock, err)
		}
		if hex.EncodeToString(enc) != c.Bytes || digest.Hex() != c.Digest {
			t.Fatalf("pqTxBlock %q: digest %s of %x", c.PQTxBlock, digest.Hex(), enc)
		}
		// The copy a node reads back from its database gives the same.
		var parsed ChainConfig
		if err := json.Unmarshal(cfg, &parsed); err != nil {
			t.Fatal(err)
		}
		if back, _, err := parsed.Profile1ConfigDigest(); err != nil || back != digest {
			t.Fatalf("pqTxBlock %q: parsed digest %s (%v)", c.PQTxBlock, back.Hex(), err)
		}
		if i == 0 {
			plain = enc
			continue
		}
		if enc[8] != 2 || len(enc) != len(plain)+8 || !bytes.Equal(enc[9:len(plain)], plain[9:]) {
			t.Fatalf("pqTxBlock %q: not version 2 with 8 more bytes at the end", c.PQTxBlock)
		}
	}
	for _, literal := range v.Refuse {
		if _, _, err := Profile1ConfigDigestJSON(withPQTxBlock(v.Config, literal)); err == nil {
			t.Errorf("pqTxBlock %s accepted", literal)
		} else if !strings.Contains(err.Error(), "pqTxBlock") {
			t.Errorf("pqTxBlock %s refused for another reason: %v", literal, err)
		}
	}
}
