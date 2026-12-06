// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package evmsdk

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/lib/rlp"
)

const lcTestdata = "../../internal/lcproof/testdata/"

func lcHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type lcKeys struct {
	ChainID       uint64   `json:"chain_id"`
	GenesisHash   string   `json:"genesis_hash"`
	Keys          []string `json:"validator_public_keys"`
	ValidatorSets map[string]struct {
		Keys []string `json:"validator_public_keys"`
	} `json:"validator_sets"`
}

func (f *lcKeys) pins(t *testing.T, name string) *LightClientPins {
	t.Helper()
	keys := f.Keys
	if name != "" && name != "n4" {
		keys = f.ValidatorSets[name].Keys
	} else if vs, ok := f.ValidatorSets["n4"]; ok && len(vs.Keys) > 0 {
		keys = vs.Keys
	}
	var cat []byte
	for _, k := range keys {
		cat = append(cat, lcHex(t, k)...)
	}
	p, err := NewLightClientPins(int64(f.ChainID), lcHex(t, f.GenesisHash), cat)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLightClientProofVectors(t *testing.T) {
	raw, err := os.ReadFile(lcTestdata + "light_client_proof_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		lcKeys
		Cases []struct {
			Name        string   `json:"name"`
			Pins        string   `json:"pins"`
			ProofHex    string   `json:"proof_hex"`
			Expect      string   `json:"expect"`
			FinalHashes []string `json:"final_hashes"`
			FinalNums   []uint64 `json:"final_numbers"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Cases) != 48 {
		t.Fatalf("%d cases, want 48", len(f.Cases))
	}
	pass, sawDomain := 0, false
	for _, c := range f.Cases {
		c := c
		if t.Run(c.Name, func(t *testing.T) {
			res, err := VerifyLightClientProofV1(f.pins(t, c.Pins), lcHex(t, c.ProofHex))
			if c.Expect != "ok" {
				var le *LightClientError
				if err == nil || !errors.As(err, &le) {
					t.Fatalf("expected %s, got %v", c.Expect, err)
				}
				if le.Tag() != c.Expect {
					t.Fatalf("expected %s, got %s (%s)", c.Expect, le.Tag(), le.Message())
				}
				if c.Expect == "prepare_domain" {
					sawDomain = true
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			last := len(c.FinalHashes) - 1
			if res.TargetNumber != int64(c.FinalNums[last]) || !bytes.Equal(res.TargetHash, lcHex(t, c.FinalHashes[last])) {
				t.Fatalf("target %d/%x, want %d/%s", res.TargetNumber, res.TargetHash, c.FinalNums[last], c.FinalHashes[last])
			}
		}) {
			pass++
		}
	}
	if !sawDomain {
		t.Error("no case exercised the distinct prepare_domain refusal")
	}
	t.Logf("sdk proof vectors: %d/%d pass", pass, len(f.Cases))
}

func TestLightClientPhoneVectors(t *testing.T) {
	raw, err := os.ReadFile(lcTestdata + "light_client_phone_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		lcKeys
		Cases []struct {
			Name            string `json:"name"`
			HeaderH         string `json:"header_h_rlp"`
			PacketBlockHash string `json:"packet_block_hash"`
			ProofHex        string `json:"proof_hex"`
			ReceiptsRoot    string `json:"computed_receipts_root"`
			Record          struct {
				SignedFloor uint64          `json:"signed_floor"`
				Signed      [][]interface{} `json:"signed"`
			} `json:"record"`
			Transactions []string `json:"transactions"`
			Expect       string   `json:"expect"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Cases) != 10 {
		t.Fatalf("%d cases, want 10", len(f.Cases))
	}
	pins := f.pins(t, "")
	pass := 0
	for _, c := range f.Cases {
		c := c
		if t.Run(c.Name, func(t *testing.T) {
			rec := NewSigningRecord(int64(c.Record.SignedFloor))
			for _, e := range c.Record.Signed {
				if err := rec.Record(int64(e[0].(float64)), lcHex(t, e[1].(string))); err != nil {
					t.Fatal(err)
				}
			}
			txs := make([][]byte, 0, len(c.Transactions))
			for _, x := range c.Transactions {
				txs = append(txs, lcHex(t, x))
			}
			txsRLP, err := rlp.EncodeToBytes(txs)
			if err != nil {
				t.Fatal(err)
			}
			before := len(rec.r.Signed)
			vb, err := PreparePhoneSigningV1(pins, lcHex(t, c.HeaderH), lcHex(t, c.PacketBlockHash),
				lcHex(t, c.ProofHex), txsRLP, rec)
			phase := "prepare"
			if err == nil {
				if int(vb.TransactionCount()) != len(txs) {
					t.Fatalf("handle holds %d txs, want %d", vb.TransactionCount(), len(txs))
				}
				for i := range txs {
					raw, rerr := vb.RawTransaction(int64(i))
					if rerr != nil || !bytes.Equal(raw, txs[i]) {
						t.Fatalf("raw tx %d: %v", i, rerr)
					}
				}
				phase = "finish"
				err = vb.FinishSigning(lcHex(t, c.ReceiptsRoot), rec)
			}
			if err != nil && len(rec.r.Signed) != before {
				t.Errorf("a refusal recorded a signature")
			}
			switch {
			case c.Expect == "ok" && err != nil:
				t.Errorf("expected ok, got %v", err)
			case c.Expect == "refuse" && err == nil:
				t.Errorf("expected refuse, got accept")
			}
			if strings.Contains(c.Name, "receipts") && (err == nil || phase != "finish") {
				t.Errorf("want a refusal from FinishSigning, got %s %v", phase, err)
			}
			if c.Name == "refuse_tx_root_mismatch" && (err == nil || phase != "prepare" || !strings.Contains(err.Error(), "tx_root")) {
				t.Errorf("want a tx_root refusal, got %v", err)
			}
			var le *LightClientError
			if err != nil && !errors.As(err, &le) {
				t.Errorf("refusal is not a *LightClientError: %v", err)
			}
		}) {
			pass++
		}
	}
	t.Logf("sdk phone vectors: %d/%d pass", pass, len(f.Cases))
}

func TestLightClientNoProofSignsNothing(t *testing.T) {
	raw, err := os.ReadFile(lcTestdata + "light_client_proof_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var f lcKeys
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	pins := f.pins(t, "")
	z := make([]byte, 32)
	for _, p := range [][]byte{nil, {}} {
		_, err := PreparePhoneSigningV1(pins, []byte{0xc0}, z, p, []byte{0xc0}, NewSigningRecord(0))
		var le *LightClientError
		if !errors.As(err, &le) || le.Tag() != LightClientTagPhone {
			t.Fatalf("empty proof: got %v", err)
		}
	}
	if _, err := NewLightClientPins(1, z, make([]byte, 47)); err == nil {
		t.Error("47-byte key blob accepted")
	}
}

func TestLightClientPrepareNilGuards(t *testing.T) {
	z := make([]byte, 32)
	for _, rec := range []*SigningRecord{nil, NewSigningRecord(0)} {
		if _, err := PreparePhoneSigningV1(nil, []byte{0xc0}, z, []byte{1}, []byte{0xc0}, rec); err == nil {
			t.Error("nil pins accepted")
		}
	}
	raw, err := os.ReadFile(lcTestdata + "light_client_proof_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var f lcKeys
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if _, err := PreparePhoneSigningV1(f.pins(t, ""), []byte{0xc0}, z, []byte{1}, []byte{0xc0}, nil); err == nil {
		t.Error("nil record accepted")
	}
}
