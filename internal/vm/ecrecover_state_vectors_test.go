package vm

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/params"
)

// Cross-client ecrecover vectors across account code states
// (docs/DIFFERENTIAL_CORPUS.md, "Required vectors: ecrecover across account code states").
// Set N42_UPDATE_ECREC_VECTORS=1 to rewrite the committed file.

const ecrecStateSchema = "n42-ecrecover-state-1"

const ecrecStateFile = "../../testdata/corpus/ecrecover-state/vectors.json"

type ecrecCell struct {
	ID            string   `json:"id"`
	CodeState     string   `json:"code_state"`
	InputKind     string   `json:"input_kind"`
	Account       string   `json:"account"`
	PreStateCode  string   `json:"pre_state_code"`
	Signer        string   `json:"signer"`
	Input         string   `json:"input"`
	Output        string   `json:"output"`
	Gas           uint64   `json:"gas"`
	ReplayOf      string   `json:"replay_of,omitempty"`
	ReplayPoints  []string `json:"replay_points,omitempty"`
	Supplementary bool     `json:"supplementary,omitempty"`
}

type ecrecStateFileDoc struct {
	Schema   string      `json:"schema"`
	Note     string      `json:"note"`
	Contract string      `json:"precompile"`
	Cells    []ecrecCell `json:"cells"`
}

func ecrecSeedKey(t *testing.T, i int) []byte {
	t.Helper()
	return crypto.Keccak256([]byte("n42-ecrecover-state-1/" + string(rune('0'+i))))
}

func buildEcrecStateVectors(t *testing.T) []byte {
	t.Helper()
	delegate := types.BytesToAddress(crypto.Keccak256([]byte("n42-ecrecover-state-1/delegate"))[12:])
	states := []struct{ name, code string }{
		{"empty", ""},
		{"delegation", "ef0100" + hex.EncodeToString(delegate[:])},
		{"contract", "600160005260206000f3"},
	}
	doc := ecrecStateFileDoc{
		Schema:   ecrecStateSchema,
		Contract: "0x0000000000000000000000000000000000000001",
		Note: "ecrecover is state-independent: output depends only on input. account is the signer and carries pre_state_code; " +
			"the call comes from a test contract. corrupted = s forced out of range (s >= N), bad_v = v byte 29 (v-27 = 2); both give empty output. " +
			"replayed = same input as the valid cell, used in the same block and in a later block.",
	}
	for i, st := range states {
		key, err := crypto.ToECDSA(ecrecSeedKey(t, i+1))
		if err != nil {
			t.Fatal(err)
		}
		signer := crypto.PubkeyToAddress(key.PublicKey)
		hash := crypto.Keccak256([]byte("n42-ecrecover-state-1/msg/" + string(rune('0'+i+1))))
		sig, err := crypto.Sign(hash, key)
		if err != nil {
			t.Fatal(err)
		}
		mk := func(v byte, mutate func(s []byte)) []byte {
			in := make([]byte, 128)
			copy(in[0:32], hash)
			in[63] = v
			copy(in[64:96], sig[0:32])
			copy(in[96:128], sig[32:64])
			if mutate != nil {
				mutate(in[96:128])
			}
			return in
		}
		valid := mk(sig[64]+27, nil)
		corrupt := mk(sig[64]+27, func(s []byte) {
			for j := 0; j < 17; j++ {
				s[j] = 0xff
			}
		})
		expect := hex.EncodeToString(types.LeftPadBytes(signer[:], 32))
		base := ecrecCell{
			CodeState: st.name, Account: signer.Hex(), PreStateCode: st.code,
			Signer: signer.Hex(), Gas: params.EcrecoverGas,
		}
		add := func(kind string, in []byte, out string, f func(c *ecrecCell)) {
			c := base
			c.ID = st.name + "/" + kind
			c.InputKind = kind
			c.Input = hex.EncodeToString(in)
			c.Output = out
			if f != nil {
				f(&c)
			}
			doc.Cells = append(doc.Cells, c)
		}
		add("valid", valid, expect, nil)
		add("corrupted", corrupt, "", nil)
		add("replayed", valid, expect, func(c *ecrecCell) {
			c.ReplayOf = st.name + "/valid"
			c.ReplayPoints = []string{"same_block", "later_block"}
		})
	}
	// Supplementary bad-v cells (kept after the nine matrix cells).
	for i, st := range states {
		key, _ := crypto.ToECDSA(ecrecSeedKey(t, i+1))
		signer := crypto.PubkeyToAddress(key.PublicKey)
		hash := crypto.Keccak256([]byte("n42-ecrecover-state-1/msg/" + string(rune('0'+i+1))))
		sig, _ := crypto.Sign(hash, key)
		in := make([]byte, 128)
		copy(in[0:32], hash)
		in[63] = 29
		copy(in[64:128], sig[0:64])
		doc.Cells = append(doc.Cells, ecrecCell{
			ID: st.name + "/bad_v", CodeState: st.name, InputKind: "bad_v",
			Account: signer.Hex(), PreStateCode: st.code, Signer: signer.Hex(),
			Input: hex.EncodeToString(in), Output: "", Gas: params.EcrecoverGas, Supplementary: true,
		})
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(out, '\n')
}

func TestEcrecoverStateVectors(t *testing.T) {
	got := buildEcrecStateVectors(t)
	if os.Getenv("N42_UPDATE_ECREC_VECTORS") == "1" {
		if err := os.MkdirAll(filepath.Dir(ecrecStateFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ecrecStateFile, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(ecrecStateFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("regenerated vectors differ from committed file; rerun with N42_UPDATE_ECREC_VECTORS=1")
	}

	var doc ecrecStateFileDoc
	if err := json.Unmarshal(want, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Schema != ecrecStateSchema || len(doc.Cells) != 12 {
		t.Fatalf("unexpected schema/cell count: %s %d", doc.Schema, len(doc.Cells))
	}
	p := PrecompiledContractsHomestead[types.BytesToAddress([]byte{1})]
	for _, c := range doc.Cells {
		in, _ := hex.DecodeString(c.Input)
		if len(in) != 128 || c.Gas != 3000 {
			t.Fatalf("%s: bad input length or gas", c.ID)
		}
		if g := p.RequiredGas(in); g != c.Gas {
			t.Fatalf("%s: gas %d != %d", c.ID, g, c.Gas)
		}
		out, err := p.Run(in)
		if err != nil {
			t.Fatalf("%s: %v", c.ID, err)
		}
		if hex.EncodeToString(out) != c.Output {
			t.Fatalf("%s: output %x want %s", c.ID, out, c.Output)
		}
	}
}
