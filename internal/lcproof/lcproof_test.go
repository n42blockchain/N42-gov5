// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package lcproof

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

const (
	proofVectorsSHA256 = "a63436195cc69dab03cb8efb0aa7ec7fa19b76f718695a9656bdc0f0a1865ae7"
	phoneVectorsSHA256 = "fdf8ca69e8d3a5a186a5701617e7808528eb62d725c740ef3af1363a7fa22871"
)

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func hash32(t *testing.T, s string) types.Hash {
	t.Helper()
	var h types.Hash
	b := unhex(t, s)
	if len(b) != 32 {
		t.Fatalf("hash of %d bytes", len(b))
	}
	copy(h[:], b)
	return h
}

type proofFile struct {
	ChainID       uint64   `json:"chain_id"`
	GenesisHash   string   `json:"genesis_hash"`
	Keys          []string `json:"validator_public_keys"`
	ValidatorSets map[string]struct {
		Keys []string `json:"validator_public_keys"`
	} `json:"validator_sets"`
	Cases []struct {
		Name        string   `json:"name"`
		Pins        string   `json:"pins"`
		ProofHex    string   `json:"proof_hex"`
		Expect      string   `json:"expect"`
		FinalHashes []string `json:"final_hashes"`
		FinalNums   []uint64 `json:"final_numbers"`
		State       []struct {
			Anchor   uint16  `json:"anchor"`
			Kind     string  `json:"kind"`
			Address  string  `json:"address"`
			Slot     string  `json:"slot"`
			Nonce    uint64  `json:"nonce"`
			Balance  string  `json:"balance"`
			CodeHash *string `json:"code_hash"`
			Value    string  `json:"value"`
			Raw      string  `json:"raw_value"`
		} `json:"state"`
	} `json:"cases"`
}

func loadPins(t *testing.T, f *proofFile, name string) *Pins {
	t.Helper()
	keys := f.Keys
	if name != "" && name != "n4" {
		keys = f.ValidatorSets[name].Keys
	} else if vs, ok := f.ValidatorSets["n4"]; ok && len(vs.Keys) > 0 {
		keys = vs.Keys
	}
	var raw [][]byte
	for _, k := range keys {
		raw = append(raw, unhex(t, k))
	}
	p, err := NewPins(f.ChainID, hash32(t, f.GenesisHash), raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProofVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/light_client_proof_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != proofVectorsSHA256 {
		t.Fatalf("vector file sha256 %x, want %s", sum, proofVectorsSHA256)
	}
	var f proofFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Cases) != 48 {
		t.Fatalf("%d cases, want 48", len(f.Cases))
	}
	pass := 0
	for _, c := range f.Cases {
		c := c
		ok := t.Run(c.Name, func(t *testing.T) {
			pins := loadPins(t, &f, c.Pins)
			v, err := Verify(unhex(t, c.ProofHex), pins)
			if c.Expect != "ok" {
				var le *Error
				switch {
				case err == nil:
					t.Errorf("case %s: expected %s, got accept", c.Name, c.Expect)
				case !errors.As(err, &le):
					t.Errorf("case %s: expected %s, got untagged error %v", c.Name, c.Expect, err)
				case string(le.Tag) != c.Expect:
					t.Errorf("case %s: expected %s, got %s (%s)", c.Name, c.Expect, le.Tag, le.Reason)
				}
				return
			}
			if err != nil {
				t.Errorf("case %s: expected ok, got %v", c.Name, err)
				return
			}
			if len(v.Headers) != len(c.FinalHashes) {
				t.Errorf("case %s: %d final headers, want %d", c.Name, len(v.Headers), len(c.FinalHashes))
				return
			}
			for i, h := range v.Headers {
				if h.Hash != hash32(t, c.FinalHashes[i]) || h.Number != c.FinalNums[i] {
					t.Errorf("case %s: header %d is %x/%d, want %s/%d", c.Name, i, h.Hash, h.Number, c.FinalHashes[i], c.FinalNums[i])
				}
			}
			if len(v.State) != len(c.State) {
				t.Errorf("case %s: %d state values, want %d", c.Name, len(v.State), len(c.State))
				return
			}
			for i, s := range c.State {
				got := v.State[i]
				if got.Anchor != s.Anchor || got.Address != types.Address(*(*[20]byte)(unhex(t, s.Address))) {
					t.Errorf("case %s: state %d anchor/address mismatch", c.Name, i)
				}
				if s.Kind == "storage" {
					if got.Slot == nil || *got.Slot != hash32(t, s.Slot) || got.Value != hash32(t, s.Value) {
						t.Errorf("case %s: state %d slot value mismatch", c.Name, i)
					}
					continue
				}
				if got.Account == nil || got.Account.Nonce != s.Nonce ||
					got.Account.Balance.ToBig().Cmp(new(big.Int).SetBytes(unhex(t, s.Balance))) != 0 {
					t.Errorf("case %s: state %d account mismatch", c.Name, i)
					continue
				}
				if (s.CodeHash == nil) != (got.Account.CodeHash == types.Hash{} || got.Account.IsEmptyCodeHash()) {
					t.Errorf("case %s: state %d code hash presence mismatch", c.Name, i)
				} else if s.CodeHash != nil && got.Account.CodeHash != hash32(t, *s.CodeHash) {
					t.Errorf("case %s: state %d code hash mismatch", c.Name, i)
				}
				if hex.EncodeToString(got.Raw) != strings.TrimPrefix(s.Raw, "0x") {
					t.Errorf("case %s: state %d raw leaf mismatch", c.Name, i)
				}
			}
		})
		if ok {
			pass++
		}
	}
	t.Logf("proof vectors: %d/%d pass", pass, len(f.Cases))
}

type phoneFile struct {
	proofFile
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

func TestPhoneVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/light_client_phone_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != phoneVectorsSHA256 {
		t.Fatalf("vector file sha256 %x, want %s", sum, phoneVectorsSHA256)
	}
	var f phoneFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Cases) != 10 {
		t.Fatalf("%d cases, want 10", len(f.Cases))
	}
	pins := loadPins(t, &f.proofFile, "")
	pass := 0
	for _, c := range f.Cases {
		c := c
		ok := t.Run(c.Name, func(t *testing.T) {
			rec := &SigningRecord{SignedFloor: c.Record.SignedFloor, Signed: map[uint64]types.Hash{}}
			for _, e := range c.Record.Signed {
				rec.Signed[uint64(e[0].(float64))] = hash32(t, e[1].(string))
			}
			var txs [][]byte
			for _, x := range c.Transactions {
				txs = append(txs, unhex(t, x))
			}
			pkt := Packet{
				Transactions: txs,
				HeaderH:      unhex(t, c.HeaderH),
				BlockHash:    hash32(t, c.PacketBlockHash),
				Proof:        unhex(t, c.ProofHex),
			}
			before := len(rec.Signed)
			vb, err := PreparePhoneSigning(pins, pkt, rec)
			phase := "prepare"
			if err == nil {
				if len(vb.Transactions()) != len(txs) || len(vb.RawTransactions()) != len(txs) {
					t.Fatalf("case %s: handle holds %d txs, want %d", c.Name, len(vb.Transactions()), len(txs))
				}
				phase = "finish"
				err = vb.FinishSigning(hash32(t, c.ReceiptsRoot), rec)
			}
			if err != nil && len(rec.Signed) != before {
				t.Errorf("case %s: a refusal recorded a signature", c.Name)
			}
			t.Logf("case %s: expect %s, phase %s, err %v", c.Name, c.Expect, phase, err)
			switch {
			case c.Expect == "ok" && err != nil:
				t.Errorf("case %s: expected ok, got %v", c.Name, err)
			case c.Expect == "refuse" && err == nil:
				t.Errorf("case %s: expected refuse, got accept", c.Name)
			}
			if c.Name == "refuse_tx_root_mismatch" && (err == nil || phase != "prepare" || !strings.Contains(err.Error(), "tx_root")) {
				t.Errorf("case %s: want a tx_root refusal from prepare, got %s %v", c.Name, phase, err)
			}
			if strings.Contains(c.Name, "receipts") && (err == nil || phase != "finish") {
				t.Errorf("case %s: want a refusal from FinishSigning, got %s %v", c.Name, phase, err)
			}
		})
		if ok {
			pass++
		}
	}
	t.Logf("phone vectors: %d/%d pass", pass, len(f.Cases))
}

func okPhoneCase(t *testing.T) (*Pins, Packet, types.Hash) {
	t.Helper()
	data, err := os.ReadFile("testdata/light_client_phone_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != phoneVectorsSHA256 {
		t.Fatalf("vector file sha256 %x, want %s", sum, phoneVectorsSHA256)
	}
	var f phoneFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.Cases {
		if c.Name != "accept_tx_root_match" {
			continue
		}
		var txs [][]byte
		for _, x := range c.Transactions {
			txs = append(txs, unhex(t, x))
		}
		return loadPins(t, &f.proofFile, ""), Packet{
			Transactions: txs, HeaderH: unhex(t, c.HeaderH),
			BlockHash: hash32(t, c.PacketBlockHash), Proof: unhex(t, c.ProofHex),
		}, hash32(t, c.ReceiptsRoot)
	}
	t.Fatal("no accept_tx_root_match case")
	return nil, Packet{}, types.Hash{}
}

func TestFinishSigningRecordsOnlyOnSuccess(t *testing.T) {
	pins, pkt, root := okPhoneCase(t)
	rec := &SigningRecord{Signed: map[uint64]types.Hash{}}
	vb, err := PreparePhoneSigning(pins, pkt, rec)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Signed) != 0 {
		t.Fatal("prepare recorded a signature")
	}
	wrong := root
	wrong[0] ^= 1
	if err := vb.FinishSigning(wrong, rec); err == nil || len(rec.Signed) != 0 {
		t.Fatalf("wrong receipts root: err %v, recorded %d", err, len(rec.Signed))
	}
	if err := vb.FinishSigning(root, rec); err != nil || rec.Signed[vb.Number()] != vb.Hash() {
		t.Fatalf("right receipts root: err %v, record %v", err, rec.Signed)
	}
	// A refused prepare records nothing.
	bad := pkt
	bad.BlockHash[0] ^= 1
	rec2 := &SigningRecord{Signed: map[uint64]types.Hash{}}
	if _, err := PreparePhoneSigning(pins, bad, rec2); err == nil || len(rec2.Signed) != 0 {
		t.Fatalf("bad block hash: err %v, recorded %d", err, len(rec2.Signed))
	}
}
